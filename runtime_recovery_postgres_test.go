//go:build postgres_test

package solitudes

import (
	"context"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresStartupRecoversPublicationData(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	public := model.Article{Title: "Visible", Slug: "missing", RawTags: "recoveredtopic", Content: "recoverytoken\n\n```access:private\nhiddenword\n```", TemplateID: ArticleTemplateID, CommentNum: 9}
	private := model.Article{Title: "Draft", Slug: "restrictedpath", RawTags: "privatetopic", Content: "privateword", Visibility: model.VisibilityPrivate, TemplateID: ArticleTemplateID, CommentNum: 2}
	for _, p := range []*model.Article{&public, &private} {
		if err := db.Create(p).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Take(p, "id=?", p.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	root := model.Comment{ArticleID: &public.ID, Content: "parent"}
	if err := db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	for _, c := range []model.Comment{{ArticleID: &public.ID, ReplyTo: &root.ID}, {ArticleID: &public.ID, IsSpam: true}, {ArticleID: &public.ID, HeldWhileClosed: true}, {ArticleID: &public.ID, Source: "activitypub"}} {
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, article := range []model.Article{public, private} {
		if err := db.Create(&model.Webmention{ArticleID: article.ID, Source: "https://reader.example/answer", Target: "https://site.example/" + article.Slug, Type: "reply", Status: model.WebmentionVerified}).Error; err != nil {
			t.Fatal(err)
		}
	}
	idx, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	old := System
	System = &SysVariable{DB: db, Search: idx}
	defer func() { System = old }()
	// Simulate an existing option-only index with the correct document count.
	for _, p := range []model.Article{public, private} {
		if err := idx.Index(p.GetIndexID(), map[string]any{"IsPrivate": !p.Public(), "Content": p.ContentFor(nil, nil), "Slug": p.Slug}); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.SetInternal([]byte("public-question-options"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrate(); err != nil {
			t.Fatal(err)
		}
		for _, p := range []model.Article{public, private} {
			var got model.Article
			if err := db.Take(&got, "id=?", p.ID).Error; err != nil {
				t.Fatal(err)
			}
			expected := uint(4)
			if p.ID == private.ID {
				expected = 0
			}
			if got.CommentNum != expected || got.Content != p.Content || got.Version != p.Version || !got.UpdatedAt.Equal(p.UpdatedAt) {
				t.Errorf("startup %s count=%d want=%d, changed revision=%v", p.Slug, got.CommentNum, expected, !got.UpdatedAt.Equal(p.UpdatedAt))
			}
		}
		for word, want := range map[string]uint64{"recoveredtopic": 1, "privatetopic": 0, "restrictedpath": 0, "recoverytoken": 1, "privateword": 0, "hiddenword": 0} {
			r, err := idx.Search(bleve.NewSearchRequest(bleve.NewMatchQuery(word)))
			if err != nil {
				t.Fatal(err)
			}
			if r.Total != want {
				t.Errorf("%s matches=%d want %d", word, r.Total, want)
			}
		}
	}
}

// Simulate a PostgreSQL server that starts accepting connections before
// recovery completes, then rejects the supplied credentials.
func TestDatabaseColdStart(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var attempts atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			backend := pgproto3.NewBackend(conn, conn)
			if _, err := backend.ReceiveStartupMessage(); err == nil {
				code := "28P01"
				if attempts.Add(1) == 1 {
					code = "57P03"
				}
				backend.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: code, Message: "not ready or invalid password"})
				backend.Flush()
			}
			conn.Close()
		}
	}()
	_, err = newDatabase(&model.Config{Database: "postgres://user@" + listener.Addr().String() + "/postgres?sslmode=disable"})
	if err == nil || !strings.Contains(err.Error(), "28P01") || attempts.Load() != 2 {
		t.Fatalf("want startup recovery then immediate auth failure, attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestPostgresStartupDoesNotInferIdentityOrRewriteContent(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	if db.Migrator().HasTable("database_migrations") {
		t.Error("startup still installs historical data import machinery")
	}
	a := model.Account{Nickname: "Author", Email: "author@example.test", Bio: "first\r\nsecond", Role: model.RoleEditor}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE INDEX idx_email ON comments(email)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("ALTER TABLE article_histories ADD COLUMN \"desc\" text").Error; err != nil {
		t.Fatal(err)
	}
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	var got model.Account
	if err := db.Take(&got, "id=?", a.ID).Error; err != nil || got.Bio != a.Bio {
		t.Errorf("profile rewritten: %q, %v", got.Bio, err)
	}
	if !db.Migrator().HasIndex("comments", "idx_email") || !db.Migrator().HasColumn("article_histories", "desc") {
		t.Error("startup removed unrelated schema objects")
	}
}

// A healthy restart must not wait behind an unrelated comment writer.
func TestPostgresStartupHealthyCountsDoNotBlockWriters(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Article{Title: "Working", Slug: "working", TemplateID: ArticleTemplateID}).Error; err != nil {
		t.Fatal(err)
	}
	// administratorTestDB pins its schema to a single connection. Hold the
	// competing lock on a separate connection so we test SQL contention.
	var schema string
	if err := db.Raw("SELECT current_schema()").Row().Scan(&schema); err != nil {
		t.Fatal(err)
	}
	writer, err := pgx.Connect(t.Context(), os.Getenv("SOLITUDES_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close(t.Context())
	held, err := writer.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback(t.Context())
	if _, err := held.Exec(t.Context(), "LOCK TABLE "+pgx.Identifier{schema, "comments"}.Sanitize()+" IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := reconcileArticleComments(db.WithContext(ctx)); err != nil {
		t.Fatalf("healthy counters required an exclusive lock: %v", err)
	}
}
