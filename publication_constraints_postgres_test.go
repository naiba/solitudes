//go:build postgres_test

package solitudes

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Write directly, without the editor or the subscription handler. An unrelated
// SQL error must not count as proof that PostgreSQL enforces the business rule.
func expectConstraintViolation(t *testing.T, db *gorm.DB, state, statement string, args ...any) {
	t.Helper()
	err := db.Exec(statement, args...).Error
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != state {
		t.Errorf("%s: expected SQLSTATE %s, got %v", statement, state, err)
	}
}

func TestPostgresPublicationAndCommentTargets(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	run := func(sql string) {
		t.Helper()
		if err := db.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	const poll = `'{"Choices":["tea","coffee"],"Counts":[0,0]}'`
	run(`INSERT INTO articles(slug,object_type,template_id,is_book,note_poll) VALUES
		('book','Article',1,true,NULL), ('page','Article',2,false,NULL),
		('note','Note',1,false,NULL), ('poll','Question',1,false,` + poll + `)`)
	// Nested sections and private polls are valid.
	run(`INSERT INTO articles(slug,template_id,is_book,book_refer)
		SELECT 'section',1,true,id FROM articles WHERE slug='book'`)
	run("UPDATE articles SET visibility='private' WHERE slug='poll'")
	for _, assignment := range []string{
		"object_type='Unknown'", "is_book=true", "template_id=2", "template_id=NULL",
		"book_refer=(SELECT id FROM articles WHERE slug='book')", "note_poll=" + poll, "note_poll='null'",
	} {
		expectConstraintViolation(t, db, "23514", "UPDATE articles SET "+assignment+" WHERE slug='note'")
	}
	for _, value := range []string{"NULL", "'null'", "'{}'", "'[]'", `'{"Choices":["tea","coffee"],"Counts":[0]}'`, `'{"Choices":["tea"],"Counts":[0]}'`} {
		expectConstraintViolation(t, db, "23514", "UPDATE articles SET note_poll="+value+" WHERE slug='poll'")
	}
	expectConstraintViolation(t, db, "23514", "UPDATE articles SET note_poll="+poll+" WHERE slug='page'")
	expectConstraintViolation(t, db, "23514", "UPDATE articles SET is_book=true WHERE slug='poll'")
	run("INSERT INTO remote_posts(object_id,kind,published_at) VALUES ('https://example.test/post','fediverse',now())")
	run("INSERT INTO comments(content,article_id) SELECT 'local',id FROM articles WHERE slug='note'")
	run("INSERT INTO comments(content,remote_post_id) SELECT 'remote',id FROM remote_posts")
	run("INSERT INTO comments(content,private,direct_to) VALUES ('message',true,'https://example.test/actor')")
	expectConstraintViolation(t, db, "23514", "UPDATE comments SET remote_post_id=(SELECT id FROM remote_posts) WHERE content='local'")
	expectConstraintViolation(t, db, "23514", "UPDATE comments SET article_id=(SELECT id FROM articles WHERE slug='note') WHERE content='remote'")
}

func TestPostgresStartupRequiresQuestionPoll(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("ALTER TABLE articles DROP CONSTRAINT articles_question_poll").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO articles(slug,object_type,template_id) VALUES ('missing-poll','Question',1)").Error; err != nil {
		t.Fatal(err)
	}
	var pg *pgconn.PgError
	if err := initializeDatabase(db); !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != "articles_question_poll" {
		t.Fatalf("expected rejection of a missing poll, got %v", err)
	}
	const poll = `{"Choices":["tea","coffee"],"Counts":[0,0],"Voters":0}`
	if err := db.Exec("UPDATE articles SET note_poll=?::jsonb WHERE slug='missing-poll'", poll).Error; err != nil {
		t.Fatal(err)
	}
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	expectConstraintViolation(t, db, "23514", "UPDATE articles SET note_poll=NULL WHERE slug='missing-poll'")
}

func TestPostgresSubscriptionGroupOwner(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"INSERT INTO accounts(email,nickname) VALUES ('reader@example.test','Reader'),('owner@example.test','Owner')",
		"INSERT INTO source_groups(account_id,name,position) SELECT id,'News',1 FROM accounts",
		"INSERT INTO followed_sources(account_id,group_id,kind,target) SELECT account_id,id,'feed','https://news.test/feed' FROM source_groups",
	} {
		if err := db.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	var grouped int64
	if err := db.Raw("SELECT count(*) FROM followed_sources f JOIN source_groups g ON f.group_id=g.id AND f.account_id=g.account_id").Scan(&grouped).Error; err != nil || grouped != 2 {
		t.Fatalf("lost a subscription group on restart: %d, %v", grouped, err)
	}
	expectConstraintViolation(t, db, "23503", `UPDATE followed_sources f SET group_id=(SELECT id FROM source_groups WHERE account_id<>f.account_id)`)
	expectConstraintViolation(t, db, "23503", `INSERT INTO followed_sources(account_id,group_id,kind,target)
		SELECT a.id,g.id,'feed','https://other.test/feed' FROM accounts a JOIN source_groups g ON a.id<>g.account_id`)
	if err := db.Exec("DELETE FROM source_groups WHERE account_id=(SELECT id FROM accounts WHERE nickname='Reader')").Error; err != nil {
		t.Fatal(err)
	}
	var kept int64
	if err := db.Raw(`SELECT count(*) FROM followed_sources f JOIN accounts a ON a.id=f.account_id
		WHERE (a.nickname='Reader' AND f.group_id IS NULL) OR (a.nickname='Owner' AND f.group_id IS NOT NULL)`).Scan(&kept).Error; err != nil || kept != 2 {
		t.Fatalf("deleting one group changed ownership, deleted a source or disturbed the other account: %d, %v", kept, err)
	}
}
