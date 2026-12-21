//go:build postgres_test

package solitudes

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresNoteTitleUpgrade(t *testing.T) {
	db := administratorTestDB(t)
	start := func() {
		t.Helper()
		if err := initializeDatabase(db); err != nil {
			t.Fatal(err)
		}
	}
	start()
	// The old title heuristic also had to ignore a page mislabelled as
	// a Note. Recreate that legacy state before the type check existed.
	if err := db.Exec("ALTER TABLE articles DROP CONSTRAINT articles_publication_type_valid").Error; err != nil {
		t.Fatal(err)
	}
	created := time.Date(2000, 2, 29, 12, 34, 56, 0, time.Local)
	articles := []model.Article{
		{Slug: "20000229123456", Title: "20000229123456", ObjectType: "Note", RawTags: "Diary"},
		{Slug: "200002291234", Title: "200002291234", ObjectType: "Note"},
		{Slug: "20000229123455", Title: "20000229123455", ObjectType: "Note"},
		{Slug: "diary", Title: "20000229123456", ObjectType: "Note"},
		{Slug: "20000229123556", Title: "20000229123556", TemplateID: PageTemplateID, ObjectType: "Note"},
		{Slug: "20000229123656", Title: "20000229123656"},
	}
	for i := range articles {
		a := &articles[i]
		a.CreatedAt = created
		if i >= 4 {
			a.CreatedAt = created.Add(time.Duration(i-3) * time.Minute)
		}
		if a.TemplateID == 0 {
			a.TemplateID = ArticleTemplateID
		}
		if err := db.Create(a).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("ALTER TABLE articles DROP COLUMN IF EXISTS generated_note_title").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateNoteTitles(db); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		var slugs []string
		if err := db.Model(&model.Article{}).Where("generated_note_title").Order("slug").Pluck("slug", &slugs).Error; err != nil {
			t.Fatal(err)
		}
		if len(slugs) != want || slugs[0] != "200002291234" || want == 2 && slugs[1] != "20000229123456" {
			t.Fatalf("wrong set of timestamp titles after upgrade: %v", slugs)
		}
	}
	check(2)
	var pg *pgconn.PgError
	if err := initializeDatabase(db); !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != "articles_publication_type_valid" {
		t.Fatalf("expected startup to reject a page marked as a Note, got %v", err)
	}
	if err := db.Exec("UPDATE articles SET object_type='Article' WHERE template_id=?", PageTemplateID).Error; err != nil {
		t.Fatal(err)
	}
	// A handwritten title can match the slug and publication time too.
	// Once the source is recorded, startup must leave it alone.
	if err := db.Model(&articles[0]).UpdateColumn("generated_note_title", false).Error; err != nil {
		t.Fatal(err)
	}
	start()
	check(1)
}
