package mailbox

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/textproto"
	"github.com/knadh/go-pop3"
	"github.com/knadh/listmonk/models"
)

// POP represents a POP mailbox.
type POP struct {
	opt    Opt
	client *pop3.Client
	lo     *log.Logger
}

type bounceHeaders struct {
	Header string
	Regexp *regexp.Regexp
}

type bounceMeta struct {
	From           string   `json:"from"`
	Subject        string   `json:"subject"`
	MessageID      string   `json:"message_id"`
	DeliveredTo    string   `json:"delivered_to"`
	Received       []string `json:"received"`
	ClassifyReason string   `json:"classify_reason"`
	DiagnosticCode string   `json:"diagnostic_code,omitempty"`
}

// RecipientParseError describes one recipient block that could not be parsed.
// Other recipients in the same report are still returned so a single malformed
// status cannot discard the legal parts of a multi-recipient report.
type RecipientParseError struct {
	Index     int    `json:"index"`
	Recipient string `json:"recipient,omitempty"`
	Reason    string `json:"reason"`
}

// ReportParse is the isolated result of parsing one mail report.
type ReportParse struct {
	Bounces  []models.Bounce
	Errors   []RecipientParseError
	ReportID string
}

var (
	// List of header to look for in the e-mail body, regexp to fall back to if the header is empty.
	headerLookups = []bounceHeaders{
		{models.EmailHeaderCampaignUUID, regexp.MustCompile(`(?mi)(?:^` + models.EmailHeaderCampaignUUID + `:\s+?)([a-z0-9\-]{36})`)},
		{models.EmailHeaderSubscriberUUID, regexp.MustCompile(`(?mi)(?:^` + models.EmailHeaderSubscriberUUID + `:\s+?)([a-z0-9\-]{36})`)},
		{models.EmailHeaderDate, regexp.MustCompile(`(?mi)(?:^` + models.EmailHeaderDate + `:\s+?)([\w,\,\ ,:,+,-]*(?:\(?:\w*\))?)`)},
		{models.EmailHeaderFrom, regexp.MustCompile(`(?mi)(?:^` + models.EmailHeaderFrom + `:\s+?)(.*)`)},
		{models.EmailHeaderSubject, regexp.MustCompile(`(?mi)(?:^` + models.EmailHeaderSubject + `:\s+?)(.*)`)},
		{models.EmailHeaderMessageId, regexp.MustCompile(`(?mi)(?:^` + models.EmailHeaderMessageId + `:\s+?)(.*)`)},
		{models.EmailHeaderDeliveredTo, regexp.MustCompile(`(?mi)(?:^` + models.EmailHeaderDeliveredTo + `:\s+?)(.*)`)},
	}

	reHdrReceived = regexp.MustCompile(`(?mi)(?:^` + models.EmailHeaderReceived + `:[ \t]*)([^\r\n]*(?:\r?\n[ \t]+[^\r\n]*)*)`)

	// SMTP status code (5.x.x or 4.x.x) to classify hard/soft bounces.
	reSMTPStatus = regexp.MustCompile(`(?m)(?i)^(?:Status(?:\s+code)?:\s*)?(?:\d{3}\s+)?([45]\.\d+\.\d+)`)

	// List of (conventional) strings to guess hard bounces.
	reHardBounce = regexp.MustCompile(`(?i)(NXDOMAIN|user unknown|address not found|mailbox not found|address.*reject|does not exist|` +
		`invalid recipient|no such user|recipient.*invalid|undeliverable|permanent.*failure|permanent.*error|` +
		`bad.*address|unknown.*user|account.*disabled|address.*disabled)`)
)

// NewPOP returns a new instance of the POP mailbox client.
func NewPOP(opt Opt, lo *log.Logger) *POP {
	return &POP{
		opt: opt,
		client: pop3.New(pop3.Opt{
			Host:          opt.Host,
			Port:          opt.Port,
			TLSEnabled:    opt.TLSEnabled,
			TLSSkipVerify: opt.TLSSkipVerify,
		}),
		lo: lo,
	}
}

// Scan scans the mailbox and pushes the downloaded messages into the given channel.
// Messages are deleted one at a time only after they have been retrieved, parsed,
// and their valid recipient events have been accepted into the processing channel.
// A failed retrieval or an unparseable recipient leaves that POP message on the
// server so the next scan can recover it.
func (p *POP) Scan(limit int, ch chan models.Bounce) error {
	c, err := p.client.NewConn()
	if err != nil {
		return err
	}
	defer c.Quit()

	// Authenticate.
	if p.opt.AuthProtocol != "none" {
		if err := c.Auth(p.opt.Username, p.opt.Password); err != nil {
			return err
		}
	}

	// Get the total number of messages on the server.
	count, _, err := c.Stat()
	if err != nil {
		return err
	}

	// No messages.
	if count == 0 {
		return nil
	}

	if limit > 0 && count > limit {
		count = limit
	}

	var problems []error
	identity := p.reportIdentity()

	// Download and process messages. IDs are POP sequence numbers for this
	// connection. Deleting a message only after its own processing succeeds
	// prevents a later failed retrieval from causing an earlier/later message
	// to be deleted in a bulk cleanup.
	for id := 1; id <= count; id++ {
		// Retrieve the raw bytes of the message.
		msg, err := c.RetrRaw(id)
		if err != nil {
			p.lo.Printf("error retrieving bounce message %d: %v; leaving it on the server", id, err)
			problems = append(problems, fmt.Errorf("retrieve message %d: %w", id, err))
			continue
		}
		raw := msg.Bytes()

		report, err := ParseBounceReport(raw)
		if err != nil && len(report.Bounces) == 0 {
			p.lo.Printf("error parsing bounce message %d: %v; leaving it on the server", id, err)
			problems = append(problems, fmt.Errorf("parse message %d: %w", id, err))
			continue
		}

		if len(report.Errors) > 0 {
			// Legal recipients are emitted below. The bad recipient blocks are
			// retained with the raw report on the server (and are logged with
			// stable indexes) so a repaired report/rescan can add only missing
			// recipient events. Idempotent event keys suppress the valid parts.
			for _, recErr := range report.Errors {
				p.lo.Printf("quarantined invalid recipient in bounce message %d index %d (%s): %s",
					id, recErr.Index, recErr.Recipient, recErr.Reason)
			}
			problems = append(problems, fmt.Errorf("message %d has %d invalid recipient(s)", id, len(report.Errors)))
		}

		reportID := report.ReportID
		if reportID == "" {
			reportID = reportFingerprint(raw)
		}

		for i := range report.Bounces {
			b := report.Bounces[i]
			b.Source = p.opt.Host
			b.ReportIdentity = identity
			if b.ReportID == "" {
				b.ReportID = reportID
			}
			if b.RecipientKey == "" {
				if b.SubscriberUUID != "" {
					b.RecipientKey = "subscriber-uuid:" + strings.ToLower(b.SubscriberUUID)
				} else if b.Email != "" {
					b.RecipientKey = "email:" + strings.ToLower(b.Email)
				} else {
					b.RecipientKey = fmt.Sprintf("recipient-index:%d", i)
				}
			}

			// The channel is the Manager's bounded queue in production. A blocked
			// send provides backpressure instead of dropping the report.
			ch <- b
		}

		// Do not delete a report that still has an unresolved bad recipient.
		// Valid events have already been enqueued and are deduplicated on rescan.
		if len(report.Errors) > 0 {
			continue
		}

		if err := c.Dele(id); err != nil {
			// Returning the deletion error stops this scan. The message remains
			// on the server and the next scan retries; event idempotency prevents
			// duplicates for events already stored.
			return err
		}
	}

	return errors.Join(problems...)
}

func (p *POP) reportIdentity() string {
	return fmt.Sprintf("pop3://%s/%s", p.opt.Host, p.opt.Username)
}

func reportFingerprint(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// parseBounce uses MIME headers and delivery status fields to extract bounce messages.
// When standard headers aren't available, regex heuristics are used to try and extract info.
func parseBounce(raw []byte) ([]models.Bounce, error) {
	report, err := ParseBounceReport(raw)
	return report.Bounces, err
}

// ParseBounceReport parses one mail report and isolates valid recipient events
// from recipient blocks that cannot be classified.
func ParseBounceReport(raw []byte) (ReportParse, error) {
	report := ReportParse{}

	m, err := message.Read(bytes.NewReader(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})))
	if err != nil && !message.IsUnknownCharset(err) {
		// Even if the message has an unknown charset, headers can still be parsed.
		return report, err
	}

	h := m.Header
	var (
		original   bool
		dsn        bool
		feedback   *textproto.Header
		recipients []textproto.Header
	)

	// Walk through nested multipart messages.
	if err := m.Walk(func(_ []int, part *message.Entity, err error) error {
		if err != nil && !message.IsUnknownCharset(err) {
			return err
		}

		if !original {
			h = part.Header
		}

		ct, _, _ := part.Header.ContentType()
		switch ct {
		case "message/feedback-report":
			hdr, err := textproto.ReadHeader(bufio.NewReader(part.Body))
			if err != nil && err != io.EOF {
				return err
			}

			feedback = &hdr
		case "message/rfc822", "message/global", "text/rfc822-headers":
			hdr, err := textproto.ReadHeader(bufio.NewReader(part.Body))
			if err != nil && err != io.EOF {
				return err
			}

			h = message.Header{Header: hdr}
			original = true
		case "message/delivery-status", "message/global-delivery-status":
			dsn = true
			r := bufio.NewReader(part.Body)

			// Skip the first block that describes the reporting server and not the subscriber / email recipient.
			if _, err := textproto.ReadHeader(r); err != nil {
				return err
			}

			for {
				hdr, err := textproto.ReadHeader(r)
				if err != nil && err != io.EOF {
					return err
				}

				if hdr.Len() == 0 {
					break
				}

				// Found recipients.
				recipients = append(recipients, hdr)
				if err == io.EOF {
					break
				}
			}
		}

		return nil
	}); err != nil {
		return report, err
	}

	// Try regex heuristics.
	hdr := make(map[string]string, len(headerLookups))
	for _, l := range headerLookups {
		v := h.Get(l.Header)
		if v == "" {
			if matches := l.Regexp.FindAllSubmatch(raw, -1); len(matches) > 0 {
				v = string(matches[len(matches)-1][1])
			}
		}

		hdr[l.Header] = strings.TrimSpace(v)
	}

	var received []string
	for fields := h.FieldsByKey(models.EmailHeaderReceived); fields.Next(); {
		received = append(received, fields.Value())
	}

	if len(received) == 0 {
		for _, match := range reHdrReceived.FindAllSubmatch(raw, -1) {
			received = append(received, strings.Join(strings.Fields(string(match[1])), " "))
		}
	}

	date, _ := mail.ParseDate(hdr[models.EmailHeaderDate])
	if date.IsZero() {
		date = time.Now()
	}

	bounceType, reason := classifyBounce(raw)
	reportID := strings.TrimSpace(hdr[models.EmailHeaderMessageId])
	if reportID == "" {
		reportID = reportFingerprint(raw)
	}
	report.ReportID = reportID

	base := models.Bounce{
		Type:           bounceType,
		CampaignUUID:   hdr[models.EmailHeaderCampaignUUID],
		SubscriberUUID: hdr[models.EmailHeaderSubscriberUUID],
		CreatedAt:      date,
		ReportID:       reportID,
	}

	meta := bounceMeta{
		From:           hdr[models.EmailHeaderFrom],
		Subject:        hdr[models.EmailHeaderSubject],
		MessageID:      hdr[models.EmailHeaderMessageId],
		DeliveredTo:    hdr[models.EmailHeaderDeliveredTo],
		Received:       received,
		ClassifyReason: reason,
	}

	addRecipientError := func(index int, recipient, reason string) {
		report.Errors = append(report.Errors, RecipientParseError{
			Index:     index,
			Recipient: recipient,
			Reason:    reason,
		})
	}

	// There are ARF/feedback headers.
	if feedback != nil {
		if !strings.EqualFold(strings.TrimSpace(feedback.Get("Feedback-Type")), "abuse") {
			return report, nil
		}

		base.Type = models.BounceTypeComplaint
		meta.ClassifyReason = "feedback_type=abuse"
		base.Meta, _ = json.Marshal(meta)
		if base.SubscriberUUID != "" {
			report.Bounces = []models.Bounce{base}
			return report, joinRecipientErrors(report.Errors)
		}

		index := 0
		for fields := feedback.FieldsByKey("Original-Rcpt-To"); fields.Next(); index++ {
			recipient := strings.TrimSpace(fields.Value())
			a, err := mail.ParseAddress(recipient)
			if err != nil {
				addRecipientError(index, recipient, "invalid original recipient: "+err.Error())
				continue
			}

			b := base
			b.Email = strings.ToLower(a.Address)
			b.RecipientKey = "arf-recipient:" + strings.ToLower(a.Address)
			report.Bounces = append(report.Bounces, b)
		}
		if len(report.Bounces) == 0 && len(report.Errors) == 0 {
			return report, fmt.Errorf("missing subscriber UUID or original recipient")
		}

		return report, joinRecipientErrors(report.Errors)
	}

	if !dsn {
		base.Meta, _ = json.Marshal(meta)
		if base.SubscriberUUID == "" {
			return report, fmt.Errorf("missing subscriber UUID")
		}

		base.RecipientKey = "subscriber-uuid:" + strings.ToLower(base.SubscriberUUID)
		report.Bounces = []models.Bounce{base}
		return report, nil
	}

	for i, recipient := range recipients {
		b := base
		finalRecipient := strings.TrimSpace(recipient.Get("Final-Recipient"))
		status := strings.TrimSpace(recipient.Get("Status"))
		// Some servers append an explanatory comment after the status code.
		if fields := strings.Fields(status); len(fields) > 0 {
			status = fields[0]
		}
		action := strings.ToLower(strings.TrimSpace(recipient.Get("Action")))

		switch {
		case strings.HasPrefix(status, "2."), action == "delivered", action == "relayed", action == "expanded":
			continue
		// 5.6.x indicates content/media failures, not an invalid recipient.
		case strings.HasPrefix(status, "4."), strings.HasPrefix(status, "5.6."):
			b.Type = models.BounceTypeSoft
		case strings.HasPrefix(status, "5."):
			b.Type = models.BounceTypeHard
		default:
			addRecipientError(i, finalRecipient, fmt.Sprintf("invalid delivery status %q", status))
			continue
		}

		if len(recipients) > 1 {
			b.SubscriberUUID = ""
		}

		// No sub UUID, try to extract the email address from the final recipient header.
		if b.SubscriberUUID == "" {
			kind, address, _ := strings.Cut(finalRecipient, ";")
			if !strings.EqualFold(strings.TrimSpace(kind), "rfc822") && !strings.EqualFold(strings.TrimSpace(kind), "utf-8") {
				addRecipientError(i, finalRecipient, "invalid final recipient")
				continue
			}

			a, err := mail.ParseAddress(strings.TrimSpace(address))
			if err != nil {
				addRecipientError(i, finalRecipient, "invalid final recipient: "+err.Error())
				continue
			}

			b.Email = strings.ToLower(a.Address)
		}

		b.RecipientKey = fmt.Sprintf("dsn-recipient-%d:", i)
		if b.SubscriberUUID != "" {
			b.RecipientKey += "subscriber-uuid:" + strings.ToLower(b.SubscriberUUID)
		} else if b.Email != "" {
			b.RecipientKey += "email:" + b.Email
		}

		metaForRecipient := meta
		metaForRecipient.ClassifyReason = "smtp_status=" + status
		metaForRecipient.DiagnosticCode = recipient.Get("Diagnostic-Code")
		b.Meta, _ = json.Marshal(metaForRecipient)

		report.Bounces = append(report.Bounces, b)
	}

	return report, joinRecipientErrors(report.Errors)
}

func joinRecipientErrors(errs []RecipientParseError) error {
	if len(errs) == 0 {
		return nil
	}
	parts := make([]string, 0, len(errs))
	for _, e := range errs {
		parts = append(parts, fmt.Sprintf("recipient %d (%s): %s", e.Index, e.Recipient, e.Reason))
	}
	return errors.New(strings.Join(parts, "; "))
}

// classifyBounce analyzes the bounce message content and determines if it's a hard or soft bounce.
// It checks SMTP status codes, diagnostic headers, and bounce keywords (using string heuristics).
// soft is the default preference.
// Returns the bounce type and a classification reason containing context about what matched.
func classifyBounce(b []byte) (string, string) {
	if matches := reSMTPStatus.FindAllSubmatch(b, -1); matches != nil {
		for _, m := range matches {
			if len(m) >= 2 && len(m[0]) > 1 {
				// Full status code (e.g., "5.1.1").
				status := m[1]

				// 5.x.x is hard, except content/media failures (5.6.x).
				if status[0] == '5' && !bytes.HasPrefix(status, []byte("5.6.")) {
					return models.BounceTypeHard, fmt.Sprintf("smtp_status=%s", status)
				}

				return models.BounceTypeSoft, fmt.Sprintf("smtp_status=%s", status)
			}
		}
	}

	// Check for explicit hard bounce keywords.
	if match := reHardBounce.FindSubmatch(b); match != nil {
		return models.BounceTypeHard, fmt.Sprintf("body_match=%s", match[1])
	}

	return models.BounceTypeSoft, "default"
}
