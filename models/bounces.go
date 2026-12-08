package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

const (
	BounceTypeHard      = "hard"
	BounceTypeSoft      = "soft"
	BounceTypeComplaint = "complaint"
)

// Bounce represents a single bounce event.
type Bounce struct {
	ID        int             `db:"id" json:"id"`
	Type      string          `db:"type" json:"type"`
	Source    string          `db:"source" json:"source"`
	Meta      json.RawMessage `db:"meta" json:"meta"`
	CreatedAt time.Time       `db:"created_at" json:"created_at"`

	// EventKey is the stable idempotency key for one recipient/event inside
	// one report. It is derived when a caller does not supply one. The key
	// includes report identity so equal-looking bounces from different reports
	// remain distinct.
	EventKey string `db:"event_key" json:"event_key,omitempty"`

	// ReportID and ReportIdentity identify the source report (POP message,
	// webhook delivery, etc.) independently of the recipient event.
	ReportID       string `db:"report_id" json:"report_id,omitempty"`
	ReportIdentity string `db:"report_identity" json:"report_identity,omitempty"`
	RecipientKey   string `db:"recipient_key" json:"recipient_key,omitempty"`

	// Ack, when set, receives the terminal processing result for a scanned
	// report event. It is never persisted or serialized.
	Ack chan error `db:"-" json:"-"`

	// One of these should be provided.
	Email            string `db:"email" json:"email,omitempty"`
	SubscriberUUID   string `db:"subscriber_uuid" json:"subscriber_uuid,omitempty"`
	SubscriberID     int    `db:"subscriber_id" json:"subscriber_id,omitempty"`
	SubscriberName   string `db:"subscriber_name" json:"-"`
	SubscriberStatus string `db:"subscriber_status" json:"subscriber_status"`

	CampaignUUID string           `db:"campaign_uuid" json:"campaign_uuid,omitempty"`
	Campaign     *json.RawMessage `db:"campaign" json:"campaign"`

	// Pseudofield for getting the total number of bounces
	// in searches and queries.
	Total int `db:"total" json:"-"`
}

// BounceCampaign is parsed from the bounce's raw campaign JSON for rendering in HTML views.
type BounceCampaign struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// EventIdentityKey returns a stable idempotency key for the bounce event.
//
// The key is scoped by source report and recipient, not merely by subscriber
// and bounce type. Consequently, two different reports containing the same
// recipient and type produce two keys and are both retained. A redelivery of
// the same report/recipient produces the same key and can be deduplicated.
func (b Bounce) EventIdentityKey() string {
	if k := strings.TrimSpace(b.EventKey); k != "" {
		return k
	}

	var metaFingerprint string
	if len(b.Meta) > 0 {
		sum := sha256.Sum256(b.Meta)
		metaFingerprint = hex.EncodeToString(sum[:])
	}

	parts := []string{
		"listmonk-bounce-event-v1",
		strings.ToLower(strings.TrimSpace(b.Source)),
		strings.TrimSpace(b.ReportIdentity),
		strings.TrimSpace(b.ReportID),
		strings.TrimSpace(b.SubscriberUUID),
		strings.ToLower(strings.TrimSpace(b.Email)),
		strings.TrimSpace(b.RecipientKey),
		b.Type,
		b.CreatedAt.UTC().Format(time.RFC3339Nano),
		metaFingerprint,
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// WithEventKey returns a copy with the stable event key populated.
func (b Bounce) WithEventKey() Bounce {
	b.EventKey = b.EventIdentityKey()
	return b
}

// Campaigns unmarshals the bounce's raw campaign JSON, or returns nil if the
// bounce isn't associated with a campaign.
func (b Bounce) Campaigns() *BounceCampaign {
	if b.Campaign == nil || len(*b.Campaign) == 0 {
		return nil
	}

	var out BounceCampaign
	if err := json.Unmarshal(*b.Campaign, &out); err != nil {
		return nil
	}

	return &out
}
