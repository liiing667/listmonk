package mailbox_test

import (
	"strings"
	"testing"
	"time"

	"github.com/knadh/listmonk/internal/bounce/mailbox"
	"github.com/knadh/listmonk/models"
)

const uid75631MultiRecipientReport = `Date: Wed, 09 Dec 2026 10:00:00 +0000
From: MAILER-DAEMON@example.com
To: bounces@example.com
Message-ID: <multi-recipient-report-001@example.com>
Subject: Delivery Status Notification
MIME-Version: 1.0
Content-Type: multipart/report; boundary="REPORT-BOUNDARY"; report-type=delivery-status

--REPORT-BOUNDARY
Content-Type: text/plain; charset=utf-8

Delivery status report.

--REPORT-BOUNDARY
Content-Type: message/delivery-status

Reporting-MTA: dns; mx.example.com

Final-Recipient: rfc822; valid@example.com
Action: failed
Status: 5.1.1
Diagnostic-Code: smtp; 550 5.1.1 user unknown

Final-Recipient: rfc822; broken@example.com
Action: failed
Status: 9.9.9
Diagnostic-Code: smtp; malformed status

--REPORT-BOUNDARY--
`

func TestUID75631ParseBounceReportIsolatesInvalidRecipient(t *testing.T) {
	report, err := mailbox.ParseBounceReport([]byte(uid75631MultiRecipientReport))
	if err == nil {
		t.Fatal("expected aggregate recipient error, got nil")
	}
	if len(report.Bounces) != 1 {
		t.Fatalf("got %d valid bounces: %+v; want only the legal recipient", len(report.Bounces), report.Bounces)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("got %d recipient errors: %+v; want one", len(report.Errors), report.Errors)
	}

	b := report.Bounces[0]
	if b.Email != "valid@example.com" {
		t.Fatalf("valid email = %q", b.Email)
	}
	if b.Type != models.BounceTypeHard {
		t.Fatalf("type = %q, want hard", b.Type)
	}
	if b.ReportID != "<multi-recipient-report-001@example.com>" {
		t.Fatalf("report ID = %q", b.ReportID)
	}
	if got := b.CreatedAt; !got.Equal(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("created at = %v, want original report date", got)
	}
	if !strings.Contains(string(b.Meta), "smtp_status=5.1.1") {
		t.Fatalf("meta does not preserve classification/diagnostic: %s", b.Meta)
	}
	if !strings.Contains(string(b.Meta), "550 5.1.1 user unknown") {
		t.Fatalf("original diagnostic was changed/lost: %s", b.Meta)
	}
	if report.Errors[0].Recipient != "rfc822; broken@example.com" {
		t.Fatalf("bad recipient = %q", report.Errors[0].Recipient)
	}
}

func TestUID75631DifferentReportsSameRecipientRemainDistinct(t *testing.T) {
	raw1 := strings.Replace(uid75631MultiRecipientReport, "multi-recipient-report-001", "same-person-report-1", 1)
	raw2 := strings.Replace(uid75631MultiRecipientReport, "multi-recipient-report-001", "same-person-report-2", 1)
	// Make the second report's legal recipient a soft bounce with a different
	// diagnostic while retaining the same email address and bounce category.
	raw2 = strings.Replace(raw2, "Status: 5.1.1", "Status: 4.2.2", 1)
	raw2 = strings.Replace(raw2, "550 5.1.1 user unknown", "451 4.2.2 mailbox full", 1)

	r1, err := mailbox.ParseBounceReport([]byte(raw1))
	if err == nil || len(r1.Bounces) != 1 {
		t.Fatalf("report1 parse: %+v err=%v", r1.Bounces, err)
	}
	r2, err := mailbox.ParseBounceReport([]byte(raw2))
	if err == nil || len(r2.Bounces) != 1 {
		t.Fatalf("report2 parse: %+v err=%v", r2.Bounces, err)
	}

	b1 := r1.Bounces[0]
	b2 := r2.Bounces[0]
	b1.Source = "pop.example.com"
	b2.Source = "pop.example.com"
	b1.ReportIdentity = "pop3://pop.example.com/bounces"
	b2.ReportIdentity = b1.ReportIdentity

	k1 := b1.EventIdentityKey()
	k2 := b2.EventIdentityKey()
	if k1 == k2 {
		t.Fatalf("different reports produced same event key: %s", k1)
	}
	if b1.Email != b2.Email || b1.Type != models.BounceTypeHard {
		t.Fatalf("unexpected identity fields: %+v %+v", b1, b2)
	}
	if !strings.Contains(string(b2.Meta), "451 4.2.2 mailbox full") {
		t.Fatalf("second diagnostic not preserved: %s", b2.Meta)
	}
}
