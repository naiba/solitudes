//go:build postgres_test

package model

import (
	"testing"

	"gorm.io/gorm"
)

// Text that is not valid UTF-8 or holds NUL is stored made valid, however
// it is written or compared, in transactions too (see KeepTextValid).
// Sent as it was, PostgreSQL refused it (SQLSTATE 22021), and the writes
// of other sites' text that forgot to clean it failed at every try.
func TestPostgresTextIsKeptValidUTF8(t *testing.T) {
	db := databasePolicyTestDB(t)
	const broken, kept = "A\xff\xfeB\x00C", "A\uFFFDBC"
	account := Account{Email: "text@example.test", Nickname: broken}
	if err := db.Create(&account).Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&account).Updates(map[string]any{"bio": broken}).Error; err != nil {
			return err
		}
		return tx.Transaction(func(nested *gorm.DB) error {
			if err := nested.Model(&account).Update("links", broken).Error; err != nil {
				return err
			}
			return nested.Exec("UPDATE accounts SET pending_email = ? WHERE id = ?", broken, account.ID).Error
		})
	}); err != nil {
		t.Fatalf("updates in a transaction: %v", err)
	}
	var stored Account
	if err := db.Where("nickname = ?", broken).Take(&stored).Error; err != nil {
		t.Fatalf("looked up by the text as received: %v", err)
	}
	for name, value := range map[string]string{"nickname": stored.Nickname, "bio": stored.Bio, "links": stored.Links, "pending_email": stored.PendingEmail} {
		if value != kept {
			t.Errorf("%s stored as %q, want %q", name, value, kept)
		}
	}
	if sqlDB, err := db.DB(); err != nil || sqlDB.Ping() != nil {
		t.Fatalf("the connections underneath: %v", err)
	}
	// Arrays go as text too (pq.StringArray).
	// Saving parses the tags out of RawTags (see Article.BeforeSave).
	article := Article{Title: "Tagged", Slug: "tagged", Content: "x", TemplateID: 1, RawTags: "ok," + broken}
	if err := db.Create(&article).Error; err != nil {
		t.Fatalf("an article with a broken tag: %v", err)
	}
	var tags []string
	if err := db.Raw("SELECT unnest(tags) FROM articles WHERE id = ?", article.ID).Scan(&tags).Error; err != nil || len(tags) != 2 || tags[1] != kept {
		t.Fatalf("tags stored as %q: %v", tags, err)
	}
}
