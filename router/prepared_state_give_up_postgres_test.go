//go:build postgres_test

package router

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// changeBeforeEveryLock runs change, on another connection, before every
// statement that locks a row of table: another request changing it each
// time a save is about to be made.
func changeBeforeEveryLock(t *testing.T, db *gorm.DB, table string, change func(db *gorm.DB)) {
	t.Helper()
	other := otherTestConnection(t, db)
	name := "test:change-before-every-lock-" + table
	if err := db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if _, locking := tx.Statement.Clauses["FOR"]; locking && tx.Statement.Table == table {
			change(other)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(name) })
}

// A save prepared again three times, its state changed each time, gives up
// with 409 and saves nothing: a fourth attempt, and every one after, could
// meet another change.
func TestPostgresASaveChangedThreeTimesGivesUp(t *testing.T) {
	touch := func(site *followingTestSite) func(db *gorm.DB) {
		return func(db *gorm.DB) {
			db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("updated_at", time.Now())
		}
	}
	t.Run("deleting an article", func(t *testing.T) {
		site, _ := editorSite(t)
		changeBeforeEveryLock(t, site.db, "articles", touch(site))
		var refused *httpError
		if err := deleteArticleByID(&site.author, site.post.ID, nil); !errors.As(err, &refused) || refused.Code != http.StatusConflict {
			t.Fatalf("a deletion changed three times: %v, want 409", err)
		}
		if err := site.db.Take(&model.Article{}, "id = ?", site.post.ID).Error; err != nil {
			t.Fatalf("the article was deleted: %v", err)
		}
		var queued int64
		if err := site.db.Model(&model.FediverseDelivery{}).Count(&queued).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if queued != 0 {
			t.Fatalf("activities queued for a deletion not made: %d", queued)
		}
	})
	t.Run("writing a comment", func(t *testing.T) {
		site, _ := editorSite(t)
		changeBeforeEveryLock(t, site.db, "articles", touch(site))
		if status, id := postComment(t, site, "Written while it keeps changing"); status != http.StatusConflict || id != "" {
			t.Fatalf("a comment whose article changed three times: %d %q, want 409", status, id)
		}
		var comments int64
		if err := site.db.Model(&model.Comment{}).Where("article_id = ?", site.post.ID).Count(&comments).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if comments != 0 {
			t.Fatalf("comments saved: %d", comments)
		}
	})
}
