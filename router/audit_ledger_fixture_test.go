package router

import (
	"path/filepath"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// useAuditLedger gives a handler test the one table that moderation and
// management actions write to, so an action that is audited can succeed.
// Call it after the test has set solitudes.System.
func useAuditLedger(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "audit-ledger.sqlite")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.AuditEvent{}); err != nil {
		t.Fatal(err)
	}
	solitudes.System.DB = db
	return db
}

// auditedActions lists the actions recorded for a target, oldest first.
func auditedActions(t *testing.T, db *gorm.DB, targetID string) []string {
	t.Helper()
	var actions []string
	if err := db.Model(&model.AuditEvent{}).Where("target_id = ?", targetID).Order("created_at ASC").Pluck("action", &actions).Error; err != nil {
		t.Fatal(err)
	}
	return actions
}
