package model

import "time"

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
