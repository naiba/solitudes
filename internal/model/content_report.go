package model

import (
	"time"

	"gorm.io/gorm"
)

// A decision survives removal of the target. Keep identifiers, not a copy
// of the post, profile or comment that might later become private.
type ContentReport struct {
	ID         string     `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	Kind       string     `gorm:"not null;uniqueIndex:idx_pending_report,where:resolved_at IS NULL;check:kind IN ('article','note','comment','user')"`
	TargetID   string     `gorm:"type:uuid;not null;uniqueIndex:idx_pending_report"`
	ReporterID string     `gorm:"type:uuid;not null;uniqueIndex:idx_pending_report"`
	Reason     string     `gorm:"not null"`
	CreatedAt  time.Time  `gorm:"not null;index:idx_report_queue,where:resolved_at IS NULL"`
	ResolvedAt *time.Time `gorm:"index;check:(resolved_at IS NULL AND resolved_by IS NULL AND result='') OR (resolved_at IS NOT NULL AND resolved_by IS NOT NULL AND result IN ('handled','dismissed'))"`
	ResolvedBy *string    `gorm:"type:uuid"`
	Result     string     `gorm:"not null;default:''"`
	Note       string
}

// MigrateArticleReports moves the original private reports once. A conflict
// rolls back the whole transfer, including removal of the obsolete column.
func MigrateArticleReports(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		schema, err := currentDatabaseSchema(tx)
		if err != nil {
			return err
		}
		if err := tx.Exec("SET LOCAL search_path TO " + schema).Error; err != nil {
			return err
		}
		if exists, err := articleReportColumnExists(tx); err != nil || !exists {
			return err
		}
		if err := tx.Exec("LOCK TABLE article_actions IN ACCESS EXCLUSIVE MODE").Error; err != nil {
			return err
		}
		if exists, err := articleReportColumnExists(tx); err != nil || !exists {
			return err
		}
		if err := tx.Exec(`WITH reports AS (
      DELETE FROM article_actions WHERE kind='report' RETURNING id,article_id,account_id,reason,created_at
    ) INSERT INTO content_reports (id,kind,target_id,reporter_id,reason,created_at)
    SELECT r.id,CASE WHEN a.object_type IN ('Note','Question') THEN 'note' ELSE 'article' END,
           r.article_id,r.account_id,r.reason,r.created_at
    FROM reports r LEFT JOIN articles a ON a.id=r.article_id`).Error; err != nil {
			return err
		}
		return tx.Exec("ALTER TABLE article_actions DROP COLUMN reason").Error
	})
}

// A failed schema probe must not silently skip a pending migration.
func articleReportColumnExists(tx *gorm.DB) (bool, error) {
	var exists bool
	err := tx.Raw(`SELECT EXISTS (
        SELECT 1 FROM pg_attribute WHERE attrelid='article_actions'::regclass
        AND attname='reason' AND NOT attisdropped
    )`).Row().Scan(&exists)
	return exists, err
}
