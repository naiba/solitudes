//go:build postgres_test

package solitudes

import (
	"slices"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresNoteTagUpgrade(t *testing.T) {
	db := administratorTestDB(t)
	run := func() {
		t.Helper()
		if err := initializeDatabase(db); err != nil {
			t.Fatal(err)
		}
	}
	run()
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := db.Exec(sql, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	a := model.Article{RawTags: "Diary,Topic,Note", Slug: "poll", TemplateID: ArticleTemplateID, Version: 7, FederationGeneration: 3}
	ordinary := model.Article{RawTags: "Note,Notebook", Slug: "essay", TemplateID: ArticleTemplateID}
	short := model.Article{RawTags: "Topic", Slug: "short", TemplateID: ArticleTemplateID}
	reader := model.Account{Email: "reader@example.test", FollowedTags: []string{"Diary", "Topic", "Note"}}
	for _, row := range []any{&a, &ordinary, &reader, &short} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	exec("ALTER TABLE articles DROP COLUMN object_type")
	exec("ALTER TABLE articles RENAME COLUMN note_poll TO topic_poll")
	exec("ALTER TABLE note_votes RENAME TO topic_votes")
	exec(`UPDATE articles SET topic_poll='{"Choices":["a","b"],"Voters":1,"Counts":[0,1]}' WHERE id=?`, a.ID)
	exec("INSERT INTO topic_votes(article_id,voter,choice) VALUES(?,?,1)", a.ID, "local:"+reader.ID)
	run()
	if !db.Migrator().HasTable("note_votes") || db.Migrator().HasTable("topic_votes") || !db.Migrator().HasColumn("articles", "note_poll") || db.Migrator().HasColumn("articles", "topic_poll") {
		t.Fatal("old poll storage was not moved to notes")
	}
	exec("UPDATE articles SET tags=array_append(tags,'Topic') WHERE id=?", ordinary.ID)
	run()
	var n int64
	if err := db.Table("note_votes").Where("article_id=? AND voter=? AND choice=1", a.ID, "local:"+reader.ID).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("ballot lost %d %v", n, err)
	}
	for _, row := range []any{&a, &ordinary, &reader, &short} {
		if err := db.First(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if short.ObjectType != "Note" || len(short.Tags) != 0 || !reader.FollowNotes || a.ObjectType != "Question" || !slices.Equal(a.Tags, []string{"Diary", "Note"}) || a.Version != 7 || a.FederationGeneration != 3 || !slices.Equal(reader.FollowedTags, []string{"Diary", "Note"}) {
		t.Fatalf("publication or subscription changed %v %v", a.Tags, reader.FollowedTags)
	}
	if ordinary.ObjectType != "Article" || !slices.Equal(ordinary.Tags, []string{"Note", "Notebook", "Topic"}) {
		t.Errorf("reclassified an existing article or migrated twice: %v", ordinary.Tags)
	}
	if err := db.Table("articles").Where("id=? AND note_poll->>'Voters'='1'", a.ID).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("poll lost %d %v", n, err)
	}
}
