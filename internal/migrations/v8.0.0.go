package migrations

import (
	"log"

	"github.com/jmoiron/sqlx"
	"github.com/knadh/koanf/v2"
	"github.com/knadh/stuffbin"
)

// V8_0_0 adds stable report/event identity and idempotency keys to bounces.
// The columns allow the same report/recipient delivery to be retried safely while
// keeping distinct reports for the same subscriber and bounce type separate.
func V8_0_0(db *sqlx.DB, fs stuffbin.FileSystem, ko *koanf.Koanf, lo *log.Logger) error {
	if _, err := db.Exec(`
		ALTER TABLE bounces
			ADD COLUMN IF NOT EXISTS event_key TEXT NULL,
			ADD COLUMN IF NOT EXISTS report_id TEXT NULL,
			ADD COLUMN IF NOT EXISTS report_identity TEXT NULL,
			ADD COLUMN IF NOT EXISTS recipient_key TEXT NULL;

		CREATE UNIQUE INDEX IF NOT EXISTS idx_bounces_event_key
			ON bounces(event_key)
			WHERE event_key IS NOT NULL AND event_key <> '';

		CREATE INDEX IF NOT EXISTS idx_bounces_report_id
			ON bounces(report_id);

		CREATE INDEX IF NOT EXISTS idx_bounces_report_identity
			ON bounces(report_identity);

		CREATE INDEX IF NOT EXISTS idx_bounces_sub_type_created
			ON bounces(subscriber_id, type, created_at);
	`); err != nil {
		return err
	}

	return nil
}
