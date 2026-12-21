//go:build postgres_test

package model

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresMigrateArticleReports(t *testing.T) {
	db := databasePolicyTestDB(t)
	if err := db.AutoMigrate(&ArticleAction{}, &ContentReport{}); err != nil {
		t.Fatal(err)
	}
	if err := MigrateArticleReports(db); err != nil {
		t.Fatal(err)
	}
	policySQL(t, db, "ALTER TABLE article_actions ADD COLUMN reason text")
	a := Account{Nickname: "Member", Email: "reader@example.test", Role: RoleUser}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	date := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	for _, kind := range []string{ObjectArticle, ObjectNote, ObjectQuestion} {
		post := Article{Title: kind, Slug: kind, ObjectType: kind, AuthorID: &a.ID, Visibility: VisibilityPublic, TemplateID: 1, Version: 1}
		if err := db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		policySQL(t, db, "INSERT INTO article_actions (article_id,account_id,kind,reason,created_at) VALUES (?,?,'report',?,?),(?,?,'mute',NULL,?)", post.ID, a.ID, kind, date, post.ID, a.ID, date)
	}
	var original ArticleAction
	if err := db.Take(&original, "kind='report'").Error; err != nil {
		t.Fatal(err)
	}
	conflict := ContentReport{ID: original.ID, ReporterID: a.ID, TargetID: uuid.NewString(), Kind: "user", Reason: "existing"}
	if err := db.Create(&conflict).Error; err != nil {
		t.Fatal(err)
	}
	if err := MigrateArticleReports(db); err == nil {
		t.Fatal("expected conflicting migration to fail")
	}
	if err := db.Delete(&conflict).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := MigrateArticleReports(db); err != nil {
			t.Fatal(err)
		}
	}
	var items []ContentReport
	if err := db.Find(&items).Error; err != nil || len(items) != 3 || db.Migrator().HasColumn("article_actions", "reason") {
		t.Fatalf("migration incomplete: %v %v", items, err)
	}
	found := false
	for _, item := range items {
		if item.ID == original.ID && item.TargetID == original.ArticleID {
			found = true
		}
		if item.ReporterID != a.ID || item.Reason == "" || !item.CreatedAt.Equal(date) || item.ResolvedAt != nil || (item.Reason == ObjectArticle) != (item.Kind == "article") {
			t.Fatalf("report changed: %+v", item)
		}
	}
	var actions []ArticleAction
	if err := db.Find(&actions).Error; err != nil || !found || len(actions) != 3 {
		t.Fatalf("missing report or private actions %v %v", actions, err)
	}
	for _, act := range actions {
		if act.Kind != "mute" {
			t.Fatal(act.Kind)
		}
	}
}
