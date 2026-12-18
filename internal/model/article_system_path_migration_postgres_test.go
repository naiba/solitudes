//go:build postgres_test

package model

import (
	"errors"
	"github.com/naiba/solitudes/pkg/siteurl"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func TestPostgresArticlesOnSystemPathsMoveToFreeSlugs(t *testing.T) {
	db := databasePolicyTestDB(t)
	if err := db.AutoMigrate(&RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	// Only the address matters here: a bare table keeps the fixture short.
	policySQL(t, db, `DROP TABLE articles CASCADE`)
	policySQL(t, db, `CREATE TABLE articles (id text PRIMARY KEY, slug text NOT NULL UNIQUE)`)
	policySQL(t, db, `CREATE TABLE move_announcements (id text NOT NULL, slug text NOT NULL)`)
	for id, slug := range map[string]string{"following": "following", "taken": "article-following", "mine": "@me", "plain": "hello", "locked": "@locked"} {
		policySQL(t, db, `INSERT INTO articles(id, slug) VALUES (?, ?)`, id, slug)
	}
	if slug, err := freeArticleSlug(db, "article-@"+strings.Repeat("x", 2045)); err != nil || siteurl.ValidateArticleSlug(slug) != nil {
		t.Errorf("invalid candidate %d %v", len(slug), err)
	}
	// A slug change that fails, as under a lock timeout.
	policySQL(t, db, `CREATE FUNCTION refuse_locked_move() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF OLD.id = 'locked' THEN RAISE EXCEPTION 'lock timeout'; END IF;
			RETURN NEW;
		END $$`)
	policySQL(t, db, `CREATE TRIGGER refuse_locked_move BEFORE UPDATE ON articles FOR EACH ROW EXECUTE FUNCTION refuse_locked_move()`)
	// Each move is prepared while the article still has its old address,
	// and saved with its announcement: announced after, a stop in between
	// lost the announcement; announced before, on its own, a move that
	// failed left other sites with an address the article never took. A
	// move whose announcement or slug change failed waits for the next
	// start.
	announced := map[string]ArticleMove{}
	announce := func(move ArticleMove) (func(tx *gorm.DB) error, error) {
		var current string
		if err := db.Raw(`SELECT slug FROM articles WHERE id = ?`, move.ID).Scan(&current).Error; err != nil || current != move.From {
			t.Errorf("announcing %s: the article is at %q already (%v)", move.ID, current, err)
		}
		if move.ID == "mine" {
			return nil, errors.New("the queue could not be read")
		}
		announced[move.ID] = move
		return func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO move_announcements(id, slug) VALUES (?, ?)`, move.ID, move.To).Error
		}, nil
	}
	moved, err := MoveArticlesOffSystemPaths(db, announce)
	if err == nil {
		t.Fatal("a failed announcement was not reported")
	}
	want := map[string]string{"following": "article-following-2", "taken": "article-following", "mine": "@me", "plain": "hello", "locked": "@locked"}
	for id, slug := range want {
		var got string
		if err := db.Raw(`SELECT slug FROM articles WHERE id = ?`, id).Scan(&got).Error; err != nil || got != slug {
			t.Errorf("article %s: slug %q, want %q (%v)", id, got, slug, err)
		}
	}
	if len(moved) != 1 || announced["following"].To != "article-following-2" {
		t.Fatalf("moved %v, announced %v", moved, announced)
	}
	var stored []string
	if err := db.Raw(`SELECT id || ' ' || slug FROM move_announcements ORDER BY id`).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0] != "following article-following-2" {
		t.Fatalf("announcements stored: %v, want only the move made", stored)
	}
	policySQL(t, db, `DROP TRIGGER refuse_locked_move ON articles`)
	again, err := MoveArticlesOffSystemPaths(db, func(move ArticleMove) (func(tx *gorm.DB) error, error) {
		announced[move.ID] = move
		return func(*gorm.DB) error { return nil }, nil
	})
	if err != nil || len(again) != 2 || announced["mine"].To != "article-@me" || announced["locked"].To != "article-@locked" {
		t.Fatalf("the next start moved %v: %v", again, err)
	}
	if last, err := MoveArticlesOffSystemPaths(db, announce); err != nil || len(last) != 0 {
		t.Fatalf("a third run moved %v: %v", last, err)
	}
}

// A move whose article changed after it was prepared is prepared again at
// once: it waited for the next start, the article under the system page
// until then.
func TestPostgresAMoveThatMeetsAChangeIsPreparedAgainAtOnce(t *testing.T) {
	db := databasePolicyTestDB(t)
	if err := db.AutoMigrate(&RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	policySQL(t, db, `DROP TABLE articles CASCADE`)
	policySQL(t, db, `CREATE TABLE articles (id text PRIMARY KEY, slug text NOT NULL UNIQUE)`)
	policySQL(t, db, `INSERT INTO articles(id, slug) VALUES ('following', 'following')`)
	prepared := 0
	moved, err := MoveArticlesOffSystemPaths(db, func(move ArticleMove) (func(tx *gorm.DB) error, error) {
		prepared++
		first := prepared == 1
		return func(*gorm.DB) error {
			if first {
				return ErrMoveChangedMeanwhile
			}
			return nil
		}, nil
	})
	var slug string
	if err := db.Raw(`SELECT slug FROM articles WHERE id = 'following'`).Scan(&slug).Error; err != nil {
		t.Fatal(err)
	}
	if err != nil || len(moved) != 1 || prepared != 2 || slug != "article-following" {
		t.Fatalf("moved %v (%v), prepared %d times, slug %q", moved, err, prepared, slug)
	}
}

// With nothing on a system path nothing is prepared or moved; a move
// still meeting a change at its last attempt is reported and left for the
// next start, the article where it was.
func TestPostgresMovesOffSystemPathsStopWhenNothingIsLeftOrTheyKeepMeetingChanges(t *testing.T) {
	db := databasePolicyTestDB(t)
	if err := db.AutoMigrate(&RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	policySQL(t, db, `DROP TABLE articles CASCADE`)
	policySQL(t, db, `CREATE TABLE articles (id text PRIMARY KEY, slug text NOT NULL UNIQUE)`)
	policySQL(t, db, `INSERT INTO articles(id, slug) VALUES ('plain', 'hello')`)
	prepared := 0
	prepare := func(ArticleMove) (func(tx *gorm.DB) error, error) {
		prepared++
		return func(*gorm.DB) error { return ErrMoveChangedMeanwhile }, nil
	}
	if moved, err := MoveArticlesOffSystemPaths(db, prepare); err != nil || len(moved) != 0 || prepared != 0 {
		t.Fatalf("with nothing to move: moved %v (%v), prepared %d times", moved, err, prepared)
	}
	policySQL(t, db, `INSERT INTO articles(id, slug) VALUES ('following', 'following')`)
	moved, err := MoveArticlesOffSystemPaths(db, prepare)
	if !errors.Is(err, ErrMoveChangedMeanwhile) || len(moved) != 0 || prepared != 3 {
		t.Fatalf("a move meeting changes: moved %v (%v), prepared %d times", moved, err, prepared)
	}
	var slug string
	if err := db.Raw(`SELECT slug FROM articles WHERE id = 'following'`).Scan(&slug).Error; err != nil || slug != "following" {
		t.Fatalf("the article is at %q (%v), want where it was", slug, err)
	}
}
