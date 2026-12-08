package migrations

import (
	"log"

	"github.com/jmoiron/sqlx"
	"github.com/knadh/koanf/v2"
	"github.com/knadh/stuffbin"
)

// V8_0_0 makes media filenames unique per provider and adds a persistent
// retry record for media object reclamation that failed because storage was
// temporarily occupied or unavailable.
func V8_0_0(db *sqlx.DB, fs stuffbin.FileSystem, ko *koanf.Koanf, lo *log.Logger) error {
	lo.Println("running media uniqueness and deletion retry migration v8.0.0")

	if _, err := db.Exec(`
		DROP INDEX IF EXISTS idx_media_filename;
		CREATE UNIQUE INDEX IF NOT EXISTS idx_media_filename ON media(provider, filename);

		CREATE TABLE IF NOT EXISTS media_deletion_jobs (
			id               BIGSERIAL PRIMARY KEY,
			media_id         INTEGER NOT NULL UNIQUE REFERENCES media(id) ON DELETE CASCADE ON UPDATE CASCADE,
			provider         TEXT NOT NULL DEFAULT '',
			filename         TEXT NOT NULL,
			thumb_filename   TEXT NOT NULL DEFAULT '',
			status           TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'retrying', 'completed', 'failed')),
			attempts         INTEGER NOT NULL DEFAULT 0,
			last_error       TEXT NOT NULL DEFAULT '',
			created_at       TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
			updated_at       TIMESTAMP WITH TIME ZONE DEFAULT NOW()
		);

		CREATE INDEX IF NOT EXISTS idx_media_deletion_jobs_status
			ON media_deletion_jobs(status);
	`); err != nil {
		return err
	}

	return nil
}
