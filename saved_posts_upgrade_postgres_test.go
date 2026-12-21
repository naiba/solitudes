//go:build postgres_test

package solitudes

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresSavedRemotePostUpgrade(t *testing.T) {
	db := administratorTestDB(t)
	start := func() {
		t.Helper()
		if err := initializeDatabase(db); err != nil {
			t.Fatal(err)
		}
	}
	start()
	run := func(sql string, args ...any) {
		t.Helper()
		if err := db.Exec(sql, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	run("DROP TABLE IF EXISTS saved_remote_posts")
	run("ALTER TABLE accounts ADD COLUMN IF NOT EXISTS saved_posts text[]")
	one, two, removed := uuid.NewString(), uuid.NewString(), uuid.NewString()
	run(`INSERT INTO remote_posts(id,kind,object_id,published_at,deleted_at) VALUES
		(?,'feed','older',now(),NULL),(?,'feed','newer',now(),NULL),(?,'feed','gone',now(),now())`, one, two, removed)
	owner, other := uuid.NewString(), uuid.NewString()
	run(`INSERT INTO accounts(id,email,nickname,saved_posts) VALUES
		(?,'owner@example.test','Owner',?), (?,'other@example.test','Other',?), (gen_random_uuid(),'empty@example.test','Empty',NULL)`,
		owner, pq.Array([]string{two, uuid.NewString(), removed, one, strings.ToUpper(two)}), other, pq.Array([]string{one}))
	// A later constraint failure must roll back both the copy and the
	// removal of the original column so startup can safely be retried.
	run("ALTER TABLE articles DROP CONSTRAINT articles_poll_valid")
	run("INSERT INTO articles(slug,object_type,template_id) VALUES ('missing-poll','Question',1)")
	var pg *pgconn.PgError
	if err := initializeDatabase(db); !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != "articles_poll_valid" {
		t.Fatalf("expected rejection of a missing poll, got %v", err)
	}
	var copied int64
	if err := db.Table("saved_remote_posts").Count(&copied).Error; err != nil || copied != 0 || !db.Migrator().HasColumn(&model.Account{}, "saved_posts") {
		t.Fatalf("partial conversion after failed migration: %d saves, %v", copied, err)
	}
	// Imported totals can predate individual ballots. Validating a poll
	// must not rebuild its totals from the votes recorded locally.
	const imported = `{"Choices":["tea","coffee"],"Counts":[7,3],"Voters":10}`
	run("UPDATE articles SET note_poll=?::jsonb WHERE slug='missing-poll'", imported)
	start()
	var preserved bool
	if err := db.Raw("SELECT note_poll=?::jsonb FROM articles WHERE slug='missing-poll'", imported).Scan(&preserved).Error; err != nil || !preserved {
		t.Fatalf("upgrade changed imported poll totals: %v", err)
	}
	if db.Migrator().HasColumn(&model.Account{}, "saved_posts") {
		t.Fatal("account arrays still own remote saves after upgrade")
	}
	check := func(account string, want ...string) {
		t.Helper()
		var ids []string
		if err := db.Table("saved_remote_posts").Where("account_id=?", account).Order("saved_at DESC").Pluck("post_id", &ids).Error; err != nil || !slices.Equal(ids, want) {
			t.Fatalf("saved ids %v, want %v: %v", ids, want, err)
		}
	}
	check(owner, two, one)
	check(other, one)
	expectConstraintViolation(t, db, "23505", "INSERT INTO saved_remote_posts(account_id,post_id,saved_at) VALUES (?,?,now())", owner, one)
	expectConstraintViolation(t, db, "23503", "INSERT INTO saved_remote_posts(account_id,post_id,saved_at) VALUES (?,?,now())", owner, uuid.NewString())
	run("DELETE FROM saved_remote_posts WHERE account_id=? AND post_id=?", owner, two)
	start()
	check(owner, one)
	run("DELETE FROM accounts WHERE id=?", owner)
	check(owner)
	check(other, one)
	run("DELETE FROM remote_posts WHERE id=?", one)
	check(other)
}
