//go:build postgres_test

package router

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/hashicorp/go-uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/lib/pq"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/notify"
)

func newPostgresIdentityTestDB(t testing.TB) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("SOLITUDES_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SOLITUDES_TEST_POSTGRES_DSN to a dedicated PostgreSQL test database")
	}
	random, err := uuid.GenerateUUID()
	if err != nil {
		t.Fatal(err)
	}
	schema := "solitudes_test_" + strings.ReplaceAll(random, "-", "")
	// Cancelling an in-flight suggestion can retire the pgx connection.
	// Every replacement must still use this fixture's schema, never public.
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.RuntimeParams["search_path"] = schema
	sqlDB := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	model.KeepTextValid(db)
	quoted := pq.QuoteIdentifier(schema)
	if err := db.Exec("CREATE SCHEMA " + quoted).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Exec("DROP SCHEMA " + quoted + " CASCADE").Error; err != nil {
			t.Errorf("remove temporary test schema %s: %v", schema, err)
		}
	})
	// uuid-ossp is database-wide and may already belong to another test's
	// temporary schema. Keep this fixture self-contained instead.
	if err := db.Exec(`CREATE FUNCTION uuid_generate_v4() RETURNS uuid LANGUAGE SQL AS 'SELECT gen_random_uuid()'`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Account{}, &model.LoginSession{}, &model.EmailAction{}, &model.AuditEvent{}, &model.LoginSummary{}, &model.RedirectRule{}, &model.ArticleLike{}, &model.ArticleAction{}, &model.ContentReport{}, &model.CommentReaction{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestPostgresIdentityFixtureIsIsolated(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxIdleConns(0)
	var isolated bool
	if err := db.Raw(`SELECT cardinality(current_schemas(false)) = 1
 AND current_schema() LIKE 'solitudes_test_%'`).Scan(&isolated).Error; err != nil {
		t.Fatal(err)
	}
	if !isolated {
		t.Fatal("test queries must only resolve tables in their temporary schema")
	}
}

// startMailCatcher implements enough of SMTP to exercise gomail's real TCP
// delivery. It never relays mail or logs the one-time verification URL.
func startMailCatcher(t *testing.T) (int, <-chan string) {
	t.Helper()
	return startMailCatcherBeforeAck(t, nil)
}

// A mailbox may serve a message before acknowledging DATA to the sender.
func startMailCatcherBeforeAck(t *testing.T, receive func(string)) (int, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// The catcher is local: dial it directly instead of through the
	// outgoing proxy the site uses for real mail servers.
	previousDial := notify.DialSMTP
	notify.DialSMTP = (&net.Dialer{}).DialContext
	t.Cleanup(func() { notify.DialSMTP = previousDial })
	messages := make(chan string, 32)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				reader := bufio.NewReader(conn)
				_, _ = io.WriteString(conn, "220 localhost SMTP catcher\r\n")
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					switch {
					case strings.HasPrefix(line, "EHLO"):
						_, _ = io.WriteString(conn, "250-localhost\r\n250 8BITMIME\r\n")
					case strings.HasPrefix(line, "HELO"), strings.HasPrefix(line, "MAIL FROM:"), strings.HasPrefix(line, "RCPT TO:"):
						_, _ = io.WriteString(conn, "250 OK\r\n")
					case strings.HasPrefix(line, "DATA"):
						_, _ = io.WriteString(conn, "354 End data with <CR><LF>.<CR><LF>\r\n")
						var body strings.Builder
						for {
							part, err := reader.ReadString('\n')
							if err != nil {
								return
							}
							if part == ".\r\n" {
								break
							}
							body.WriteString(part)
						}
						if receive != nil {
							receive(body.String())
						}
						messages <- body.String()
						_, _ = io.WriteString(conn, "250 Queued\r\n")
					case strings.HasPrefix(line, "QUIT"):
						_, _ = io.WriteString(conn, "221 Bye\r\n")
						return
					default:
						_, _ = io.WriteString(conn, "500 Unsupported\r\n")
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		workers.Wait()
	})
	return listener.Addr().(*net.TCPAddr).Port, messages
}

func TestPostgresRegistrationSMTPAndVerifiedLogin(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	port, messages := startMailCatcher(t)
	solitudes.System.Config().Email.Host = "127.0.0.1"
	solitudes.System.Config().Email.Port = port
	solitudes.System.Config().Email.User = "test@localhost"
	t.Setenv("SOLITUDES_E2E", "1")
	app := newTestRouter()
	app.Use(auth, csrfGuard)
	app.Post("/register", guestRequired, registerHandler)
	app.Post("/login", guestRequired, loginHandler)
	app.Get("/verify-email", verifyEmailHandler)
	post := func(path string, fields url.Values) *http.Response {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fields.Encode()))
		req.Host = "localhost:8080"
		req.Header.Set("Host", "localhost:8080")
		req.Header.Set("Origin", "http://localhost:8080")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	fields := url.Values{"email": {"reader@example.com"}, "nickname": {"Reader"},
		"password": {"some-long-password"}, "captcha": {"test"}, "captchaId": {"test"}}
	blocked := post("/register", fields)
	blocked.Body.Close()
	var total int64
	if err := db.Model(&model.Account{}).Count(&total).Error; err != nil || total != 0 || blocked.StatusCode != 503 || emailSendingConfigured() {
		t.Fatalf("no proxy %d, %d accounts %v", blocked.StatusCode, total, err)
	}
	invalidAccountTestProxy(t)
	blocked = post("/register", fields)
	blocked.Body.Close()
	if err := db.Raw("SELECT (SELECT count(*) FROM accounts)+(SELECT count(*) FROM email_actions)").Row().Scan(&total); err != nil || total != 0 || blocked.StatusCode != 503 {
		t.Fatal(total, blocked.StatusCode, err)
	}
	configureAccountTestProxy(t, config, "http://proxy.example:8080")
	resp := post("/register", fields)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("registration status: %d", resp.StatusCode)
	}
	var pending model.Account
	if err := db.Take(&pending, "email = ?", "reader@example.com").Error; err != nil || pending.DirectoryHidden || pending.EmailVerifiedAt != nil {
		t.Fatalf("unverified new account directory preference: %+v err=%v", pending, err)
	}
	login := url.Values{"email": {"reader@example.com"}, "password": {"some-long-password"},
		"captcha": {"test"}, "captchaId": {"test"}}
	resp = post("/login", login)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unverified account logged in: %d", resp.StatusCode)
	}
	var message string
	select {
	case message = <-messages:
	case <-time.After(3 * time.Second):
		t.Fatal("SMTP catcher did not receive verification message")
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(message)))
	if err != nil {
		t.Fatal(err)
	}
	linkPattern := regexp.MustCompile(`http://localhost:8080/verify-email\?token=[a-f0-9]{64}`)
	link := linkPattern.FindString(string(decoded))
	if link == "" || !strings.Contains(message, "To: reader@example.com") {
		t.Fatal("SMTP message has no verification link or unexpected recipient")
	}
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	var action model.EmailAction
	if err := db.Take(&action, "purpose = ?", "verify_email").Error; err != nil || action.TokenHash == parsed.Query().Get("token") {
		t.Fatalf("verification token persisted in plaintext: %v", err)
	}
	failInserts(t, db, "audit_events")
	failed, err := testRequest(app, httptest.NewRequest(http.MethodGet, parsed.RequestURI(), nil))
	if err != nil {
		t.Fatal(err)
	}
	failed.Body.Close()
	if failed.StatusCode != 500 {
		t.Errorf("audit failure: status %d", failed.StatusCode)
	}
	var rolledBack model.Account
	if err := db.Take(&rolledBack, "id=?", action.AccountID).Error; err != nil || rolledBack.EmailVerifiedAt != nil {
		t.Fatalf("verification leaked: %v %v", rolledBack.EmailVerifiedAt, err)
	}
	if err := db.Take(&action).Error; err != nil || action.UsedAt != nil {
		t.Fatalf("token spent: %v %v", action.UsedAt, err)
	}
	if err := db.Callback().Create().Remove("test:fail-inserts-audit_events"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, parsed.RequestURI(), nil)
	resp, err = testRequest(app, req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("verification status: %d", resp.StatusCode)
	}
	resp, err = testRequest(app, req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("reused verification link: %d", resp.StatusCode)
	}
	resp = post("/login", login)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || len(resp.Cookies()) == 0 {
		t.Fatalf("verified login: %d (cookies: %d)", resp.StatusCode, len(resp.Cookies()))
	}
	var account model.Account
	if err := db.Take(&account, "email = ?", "reader@example.com").Error; err != nil || account.EmailVerifiedAt == nil || account.Role != model.RoleUser || account.DirectoryHidden {
		t.Fatalf("registered account: %+v %v", account, err)
	}

	// An address another account waits to confirm is taken: registered
	// by someone who knew it, the other account's confirmation was refused
	// for good. And it does not sign that account in before it is
	// confirmed.
	hash, err := bcrypt.GenerateFromPassword([]byte("another-long-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	verified := time.Now()
	waiting := model.Account{Email: "waiting@example.com", PendingEmail: "pending@example.com", Nickname: "Waiting", PasswordHash: string(hash),
		Role: model.RoleUser, EmailVerifiedAt: &verified}
	if err := db.Create(&waiting).Error; err != nil {
		t.Fatal(err)
	}
	taken := url.Values{"email": {"pending@example.com"}, "nickname": {"Squatter"}, "password": {"some-long-password"}, "captcha": {"test"}, "captchaId": {"test"}}
	resp = post("/register", taken)
	resp.Body.Close()
	var squatters int64
	if err := db.Model(&model.Account{}).Where("email = ?", "pending@example.com").Count(&squatters).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if resp.StatusCode != http.StatusConflict || squatters != 0 {
		t.Fatalf("registering an address another account waits to confirm: %d, %d accounts", resp.StatusCode, squatters)
	}
	resp = post("/login", url.Values{"email": {"pending@example.com"}, "password": {"another-long-password"}, "captcha": {"test"}, "captchaId": {"test"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || len(resp.Cookies()) != 0 {
		t.Fatalf("signed in with an address not confirmed yet: %d", resp.StatusCode)
	}
	resp = post("/login", url.Values{"email": {"waiting@example.com"}, "password": {"another-long-password"}, "captcha": {"test"}, "captchaId": {"test"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("signing in with the confirmed address while another waits: %d", resp.StatusCode)
	}
}

func TestPostgresEditorCannotAlterAnotherAuthorsArticle(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.Webmention{}, &model.SentWebmention{}, &model.OutgoingWebmention{}); err != nil {
		t.Fatal(err)
	}
	search, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = search.Close() })
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db, Search: search}).WithConfig(config)
	now := time.Now()
	accounts := []model.Account{
		{Email: "admin@example.com", Nickname: "Admin", Role: model.RoleAdmin, EmailVerifiedAt: &now},
		{Email: "editor@example.com", Nickname: "Editor", Role: model.RoleEditor, EmailVerifiedAt: &now},
		{Email: "reader@example.com", Nickname: "Reader", Role: model.RoleUser, EmailVerifiedAt: &now},
	}
	for i := range accounts {
		if err := db.Create(&accounts[i]).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.LoginSession{AccountID: accounts[i].ID,
			TokenHash: secretHash(string(accounts[i].Role)), ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	article := model.Article{AuthorID: &accounts[0].ID, Slug: "admin-article", Title: "Old article",
		Content: "original content", TemplateID: solitudes.ArticleTemplateID, Version: 1}
	if err := db.Create(&article).Error; err != nil {
		t.Fatal(err)
	}
	app := newTestRouter()
	app.Use(auth, csrfGuard)
	app.Get("/account/publish", requireAccount, requirePublishRole, publish)
	app.Post("/account/publish", requireAccount, requirePublishRole, publishHandler)
	app.Get("/account/articles", requireAccount, requirePublishRole, manageArticle)
	app.Delete("/account/articles", requireAccount, requirePublishRole, deleteArticle)
	app.Post("/account/upload", requireAccount, requirePublishRole, upload)
	call := func(role model.Role, method, path string, fields url.Values) int {
		t.Helper()
		var requestBody io.Reader
		if fields != nil {
			requestBody = strings.NewReader(fields.Encode())
		}
		req := httptest.NewRequest(method, path, requestBody)
		req.Host = "localhost:8080"
		req.Header.Set("Host", "localhost:8080")
		req.Header.Set("Origin", "http://localhost:8080")
		if fields != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: string(role)})
		resp, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	form := url.Values{"id": {article.ID}, "title": {"Changed title"}, "slug": {article.Slug},
		"content": {"changed content"}, "object_type": {model.ObjectArticle}, "visibility": {"public"}, "template": {"1"}}
	if status := call(model.RoleEditor, http.MethodPost, "/account/publish", form); status != http.StatusForbidden {
		t.Fatalf("editor edited another author's article: %d", status)
	}
	if status := call(model.RoleEditor, http.MethodDelete, "/account/articles?id="+article.ID, nil); status != http.StatusNotFound {
		t.Fatalf("editor deleted another author's article: %d", status)
	}
	if status := call(model.RoleUser, http.MethodPost, "/account/publish", form); status != http.StatusForbidden {
		t.Fatalf("ordinary user published: %d", status)
	}
	// A member is denied even if the article belongs to them, and cannot
	// impersonate an editor by submitting an author_id in the form.
	memberArticle := model.Article{AuthorID: &accounts[2].ID, Slug: "member-owned", Title: "Old member post",
		Content: "member content", TemplateID: solitudes.ArticleTemplateID, Version: 1}
	if err := db.Create(&memberArticle).Error; err != nil {
		t.Fatal(err)
	}
	for _, target := range []model.Article{article, memberArticle} {
		form.Set("id", target.ID)
		form.Set("slug", target.Slug)
		form.Set("author_id", accounts[1].ID)
		if status := call(model.RoleUser, http.MethodPost, "/account/publish", form); status != http.StatusForbidden {
			t.Fatalf("ordinary user edited article %s: %d", target.ID, status)
		}
		if status := call(model.RoleUser, http.MethodDelete, "/account/articles?id="+target.ID, nil); status != http.StatusForbidden {
			t.Fatalf("ordinary user deleted article %s: %d", target.ID, status)
		}
		if status := call(model.RoleUser, http.MethodGet, "/account/publish?id="+target.ID, nil); status != http.StatusForbidden {
			t.Fatalf("ordinary user opened editor for article %s: %d", target.ID, status)
		}
	}
	form.Set("id", "")
	form.Set("slug", "member-new-post")
	if status := call(model.RoleUser, http.MethodPost, "/account/publish", form); status != http.StatusForbidden {
		t.Fatalf("ordinary user created article: %d", status)
	}
	if status := call(model.RoleUser, http.MethodGet, "/account/publish", nil); status != http.StatusForbidden {
		t.Fatalf("ordinary user opened new article editor: %d", status)
	}
	if status := call(model.RoleUser, http.MethodGet, "/account/articles", nil); status != http.StatusForbidden {
		t.Fatalf("ordinary user viewed article management: %d", status)
	}
	if status := call(model.RoleUser, http.MethodPost, "/account/upload", nil); status != http.StatusForbidden {
		t.Fatalf("ordinary user reached uploads: %d", status)
	}
	var memberStored model.Article
	if err := db.Take(&memberStored, "id = ?", memberArticle.ID).Error; err != nil || memberStored.Content != "member content" {
		t.Fatalf("member changed their article: %+v %v", memberStored, err)
	}
	var memberNewCount int64
	if err := db.Model(&model.Article{}).Where("slug = ?", "member-new-post").Count(&memberNewCount).Error; err != nil || memberNewCount != 0 {
		t.Fatalf("member created article: count=%d, err=%v", memberNewCount, err)
	}
	form.Del("author_id")
	form.Set("id", article.ID)
	form.Set("slug", article.Slug)
	var stored model.Article
	if err := db.Take(&stored, "id = ?", article.ID).Error; err != nil || stored.Content != "original content" {
		t.Fatalf("unauthorized write changed article: %+v %v", stored, err)
	}
	if status := call(model.RoleAdmin, http.MethodPost, "/account/publish", form); status != http.StatusOK {
		t.Fatalf("administrator unable to edit article: %d", status)
	}
	if err := db.Take(&stored, "id = ?", article.ID).Error; err != nil || stored.AuthorID == nil || *stored.AuthorID != accounts[0].ID || stored.Content != "changed content" {
		t.Fatalf("administrator edit changed ownership or failed: %+v %v", stored, err)
	}
	owned := model.Article{AuthorID: &accounts[1].ID, Slug: "editor-article", Title: "Editor's article",
		Content: "editor's draft", TemplateID: solitudes.ArticleTemplateID, Version: 1}
	if err := db.Create(&owned).Error; err != nil {
		t.Fatal(err)
	}
	form.Set("id", owned.ID)
	form.Set("slug", owned.Slug)
	if status := call(model.RoleEditor, http.MethodPost, "/account/publish", form); status != http.StatusOK {
		t.Fatalf("editor cannot directly publish their article: %d", status)
	}
	stored = model.Article{}
	if err := db.Take(&stored, "id = ?", owned.ID).Error; err != nil || stored.AuthorID == nil || *stored.AuthorID != accounts[1].ID || stored.Content != "changed content" {
		t.Fatalf("editor edit changed ownership or failed: %+v %v", stored, err)
	}
	form.Set("content", `<script>alert(1)</script>`)
	if status := call(model.RoleEditor, http.MethodPost, "/account/publish", form); status != http.StatusForbidden {
		t.Fatalf("editor added a script: %d", status)
	}
	if err := db.Take(&stored, "id = ?", owned.ID).Error; err != nil || stored.Content != "changed content" {
		t.Fatalf("rejected script modified article: %+v %v", stored, err)
	}
	form.Set("content", "admin content\n<script>console.log('admin')</script>")
	if status := call(model.RoleAdmin, http.MethodPost, "/account/publish", form); status != http.StatusOK {
		t.Fatalf("administrator unable to add script to editor's article: %d", status)
	}
	form.Set("content", "editor prose\n<script>console.log('admin')</script>")
	if status := call(model.RoleEditor, http.MethodPost, "/account/publish", form); status != http.StatusOK {
		t.Fatalf("editor cannot update prose while preserving admin script: %d", status)
	}
	form.Set("content", "editor prose\n<script>console.log('changed')</script>")
	if status := call(model.RoleEditor, http.MethodPost, "/account/publish", form); status != http.StatusForbidden {
		t.Fatalf("editor changed administrator's script: %d", status)
	}
	const inlineScript = "admin note <script>alert(1)</script> tail"
	form.Set("content", inlineScript)
	if status := call(model.RoleAdmin, http.MethodPost, "/account/publish", form); status != http.StatusOK {
		t.Fatalf("administrator unable to save inline script: %d", status)
	}
	form.Set("content", "editor note <script>alert(2)</script> tail")
	if status := call(model.RoleEditor, http.MethodPost, "/account/publish", form); status != http.StatusForbidden {
		t.Fatalf("editor changed inline script body: %d", status)
	}
	if err := db.Take(&stored, "id = ?", owned.ID).Error; err != nil || stored.Content != inlineScript {
		t.Fatalf("rejected inline script edit changed article: %+v %v", stored, err)
	}
}

func TestPostgresOIDCClientOwnersCannotDisableOtherApplications(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.OIDCClient{}, &model.OIDCAuthRequest{}, &model.OIDCAccessToken{}, &model.OIDCRefreshToken{}, &model.OIDCConsent{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	now := time.Now()
	accounts := []model.Account{
		{Email: "app-owner@example.com", Nickname: "Owner", Role: model.RoleUser, EmailVerifiedAt: &now},
		{Email: "another-owner@example.com", Nickname: "Other", Role: model.RoleUser, EmailVerifiedAt: &now},
		{Email: "app-admin@example.com", Nickname: "Admin", Role: model.RoleAdmin, EmailVerifiedAt: &now},
	}
	for i := range accounts {
		if err := db.Create(&accounts[i]).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.LoginSession{AccountID: accounts[i].ID,
			TokenHash: secretHash(accounts[i].Email), ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	clients := []model.OIDCClient{
		{ID: "owned-app", OwnerID: &accounts[0].ID, Name: "Own", Public: true, RedirectURIsJSON: `["https://own.example.com/callback"]`},
		{ID: "another-app", OwnerID: &accounts[1].ID, Name: "Other", Public: true, RedirectURIsJSON: `["https://other.example.com/callback"]`},
		{ID: "admin-owned-app", OwnerID: &accounts[2].ID, Name: "Admin app", Public: true, RedirectURIsJSON: `["https://admin.example.com/callback"]`},
	}
	for i := range clients {
		if err := db.Create(&clients[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{clients[0].ID, clients[1].ID} {
		if err := db.Create(&model.OIDCAccessToken{ClientID: id, AccountID: accounts[0].ID,
			ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	app := newTestRouter()
	app.Use(auth, csrfGuard)
	app.Post("/account/oidc/clients/:id/disable", requireAccount, disableOIDCClient)
	call := func(email, id string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/account/oidc/clients/"+id+"/disable", nil)
		req.Host = "localhost:8080"
		req.Header.Set("Host", "localhost:8080")
		req.Header.Set("Origin", "http://localhost:8080")
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: email})
		resp, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	for _, id := range []string{clients[1].ID, clients[2].ID} {
		if status := call(accounts[0].Email, id); status != http.StatusNotFound {
			t.Fatalf("non-owner disabled %s: %d", id, status)
		}
	}
	var other model.OIDCClient
	if err := db.Take(&other, "id = ?", clients[1].ID).Error; err != nil || other.DisabledAt != nil {
		t.Fatalf("unauthorized change to another client: %+v %v", other, err)
	}
	if status := call(accounts[0].Email, clients[0].ID); status != http.StatusSeeOther {
		t.Fatalf("owner could not disable own client: %d", status)
	}
	var ownTokens, otherTokens int64
	if err := db.Model(&model.OIDCAccessToken{}).Where("client_id = ?", clients[0].ID).Count(&ownTokens).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.OIDCAccessToken{}).Where("client_id = ?", clients[1].ID).Count(&otherTokens).Error; err != nil {
		t.Fatal(err)
	}
	if ownTokens != 0 || otherTokens != 1 {
		t.Fatalf("revocation crossed ownership boundary: own=%d other=%d", ownTokens, otherTokens)
	}
	if status := call(accounts[2].Email, clients[2].ID); status != http.StatusSeeOther {
		t.Fatalf("administrator cannot disable own client: %d", status)
	}
}

func TestPostgresOIDCProviderAuthorizationAndTokenRotation(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	assertLoginCount := func(want int64) {
		t.Helper()
		var count int64
		if err := db.Model(&model.AuditEvent{}).Where("action = ?", "oidc.login").Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("application logins: got %d, want %d", count, want)
		}
	}
	if err := db.AutoMigrate(&model.OIDCClient{}, &model.OIDCAuthRequest{}, &model.OIDCAccessToken{},
		&model.OIDCRefreshToken{}, &model.OIDCConsent{}, &model.OIDCSigningKey{}, &model.OIDCCryptoKey{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	now := time.Now()
	account := model.Account{Email: "oidc-user@example.com", Nickname: "OIDC user", Role: model.RoleUser, EmailVerifiedAt: &now}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	client := model.OIDCClient{ID: "downstream-app", OwnerID: &account.ID, Name: "App", HomepageURL: "http://localhost:9999/", Public: true,
		RedirectURIsJSON:   `["http://localhost:9999/callback"]`,
		PostLogoutURIsJSON: `["http://localhost:9999/signed-out"]`}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	provider, err := newOIDCProvider()
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req := httptest.NewRequest(method, path, body)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp := httptest.NewRecorder()
		provider.ServeHTTP(resp, req)
		return resp
	}
	if resp := request(http.MethodGet, "/.well-known/openid-configuration", nil); resp.Code != http.StatusOK ||
		!strings.Contains(resp.Body.String(), `"issuer":"http://localhost:8080"`) {
		t.Fatalf("discovery failed: %d %s", resp.Code, resp.Body.String())
	}
	metadataApp := newTestRouter()
	metadataApp.Use("/.well-known", oidcHTTPHandler(provider))
	for _, path := range []string{"/.well-known/openid-configuration", "/.well-known/oauth-authorization-server"} {
		metadataRequest := httptest.NewRequest(http.MethodGet, path, nil)
		metadataRequest.Host = "localhost:8080"
		metadataRequest.Header.Set("Host", "localhost:8080")
		response, err := testRequest(metadataApp, metadataRequest)
		if err != nil {
			t.Fatal(err)
		}
		var metadata struct {
			Issuer               string   `json:"issuer"`
			Responses            []string `json:"response_types_supported"`
			Grants               []string `json:"grant_types_supported"`
			Methods              []string `json:"token_endpoint_auth_methods_supported"`
			PKCE                 []string `json:"code_challenge_methods_supported"`
			RevocationMethods    []string `json:"revocation_endpoint_auth_methods_supported"`
			IntrospectionMethods []string `json:"introspection_endpoint_auth_methods_supported"`
			RequestParameter     bool     `json:"request_parameter_supported"`
		}
		err = json.NewDecoder(response.Body).Decode(&metadata)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || metadata.Issuer != "http://localhost:8080" ||
			len(metadata.Responses) != 1 || metadata.Responses[0] != "code" || len(metadata.Grants) != 2 ||
			len(metadata.Methods) != 2 || len(metadata.PKCE) != 1 || metadata.PKCE[0] != "S256" ||
			len(metadata.RevocationMethods) != 2 || len(metadata.IntrospectionMethods) != 1 ||
			metadata.IntrospectionMethods[0] != "client_secret_basic" || metadata.RequestParameter {
			t.Fatalf("unsafe metadata at %s: status=%d payload=%+v err=%v", path, response.StatusCode, metadata, err)
		}
	}
	verifier := strings.Repeat("v", 64)
	digest := sha256.Sum256([]byte(verifier))
	query := url.Values{"client_id": {client.ID}, "redirect_uri": {"http://localhost:9999/callback"},
		"response_type": {"code"}, "scope": {"openid email offline_access"}, "state": {"request-state"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}, "code_challenge_method": {"S256"}}
	badRedirect := url.Values{}
	for key, values := range query {
		badRedirect[key] = append([]string(nil), values...)
	}
	badRedirect.Set("redirect_uri", "http://localhost:9998/attacker")
	if resp := request(http.MethodGet, "/authorize?"+badRedirect.Encode(), nil); resp.Code == http.StatusFound {
		t.Fatal("unregistered OIDC redirect accepted")
	}
	for _, field := range []string{"code_challenge", "code_challenge_method"} {
		invalid := url.Values{}
		for key, values := range query {
			invalid[key] = append([]string(nil), values...)
		}
		invalid.Del(field)
		if resp := request(http.MethodGet, "/authorize?"+invalid.Encode(), nil); resp.Code == http.StatusFound {
			if destination, err := url.Parse(resp.Header().Get("Location")); err == nil && destination.Path == "/oidc/consent" {
				t.Fatalf("authorization without %s accepted", field)
			}
		}
	}
	implicit := url.Values{}
	for key, values := range query {
		implicit[key] = append([]string(nil), values...)
	}
	implicit.Set("response_type", "token")
	if resp := request(http.MethodGet, "/authorize?"+implicit.Encode(), nil); resp.Code == http.StatusFound {
		if destination, err := url.Parse(resp.Header().Get("Location")); err == nil && destination.Path == "/oidc/consent" {
			t.Fatal("implicit response accepted")
		}
	}
	start := request(http.MethodGet, "/authorize?"+query.Encode(), nil)
	redirect, err := url.Parse(start.Header().Get("Location"))
	if err != nil || start.Code != http.StatusFound || redirect.Path != "/oidc/consent" {
		t.Fatalf("authorization: %d %v %v", start.Code, redirect, err)
	}
	authID := redirect.Query().Get("authRequestID")
	if authID == "" {
		t.Fatal("authorization request not persisted")
	}
	if err := db.Model(&model.OIDCAuthRequest{}).Where("id = ?", authID).
		Updates(map[string]interface{}{"approved": true, "account_id": account.ID, "auth_time": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	callback := request(http.MethodGet, "/authorize/callback?id="+url.QueryEscape(authID), nil)
	redirect, err = url.Parse(callback.Header().Get("Location"))
	if err != nil || callback.Code != http.StatusFound || redirect.Query().Get("state") != "request-state" {
		t.Fatalf("callback: %d %v %v", callback.Code, redirect, err)
	}
	code := redirect.Query().Get("code")
	assertLoginCount(0) // Opening/approving consent is not a login.
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID},
		"redirect_uri": {"http://localhost:9999/callback"}, "code_verifier": {verifier}, "code": {code}}
	result := request(http.MethodPost, "/oauth/token", form)
	if result.Code != http.StatusOK {
		t.Fatalf("authorization code exchange: %d %s", result.Code, result.Body.String())
	}
	var tokens struct {
		Access  string `json:"access_token"`
		ID      string `json:"id_token"`
		Refresh string `json:"refresh_token"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &tokens); err != nil || tokens.Access == "" || tokens.ID == "" || tokens.Refresh == "" {
		t.Fatalf("OIDC tokens missing: %v %s", err, result.Body.String())
	}
	if replay := request(http.MethodPost, "/oauth/token", form); replay.Code == http.StatusOK {
		t.Fatal("authorization code replay accepted")
	}
	assertLoginCount(1)
	userReq := httptest.NewRequest(http.MethodGet, "/userinfo", nil)
	userReq.Header.Set("Authorization", "Bearer "+tokens.Access)
	userResp := httptest.NewRecorder()
	provider.ServeHTTP(userResp, userReq)
	if userResp.Code != http.StatusOK || !strings.Contains(userResp.Body.String(), account.Email) {
		t.Fatalf("userinfo: %d %s", userResp.Code, userResp.Body.String())
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {client.ID}, "refresh_token": {tokens.Refresh}}
	rotated := request(http.MethodPost, "/oauth/token", refresh)
	if rotated.Code != http.StatusOK || !strings.Contains(rotated.Body.String(), `"refresh_token"`) {
		t.Fatalf("refresh rotation: %d %s", rotated.Code, rotated.Body.String())
	}
	if replay := request(http.MethodPost, "/oauth/token", refresh); replay.Code == http.StatusOK {
		t.Fatal("old refresh token accepted after rotation")
	}
	assertLoginCount(1) // Neither token rotation nor failed replay increments it.
	// A new authorization code with the wrong verifier must never count.
	badStart := request(http.MethodGet, "/authorize?"+query.Encode(), nil)
	badLocation, err := url.Parse(badStart.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	badID := badLocation.Query().Get("authRequestID")
	if err := db.Model(&model.OIDCAuthRequest{}).Where("id = ?", badID).Updates(map[string]interface{}{"approved": true, "account_id": account.ID, "auth_time": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	badCallback := request(http.MethodGet, "/authorize/callback?id="+url.QueryEscape(badID), nil)
	badLocation, err = url.Parse(badCallback.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	badForm := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID}, "redirect_uri": {"http://localhost:9999/callback"}, "code_verifier": {strings.Repeat("x", 64)}, "code": {badLocation.Query().Get("code")}}
	if response := request(http.MethodPost, "/oauth/token", badForm); response.Code == http.StatusOK {
		t.Fatal("invalid PKCE accepted")
	}
	assertLoginCount(1)
	// Pure OAuth 2.1 clients need an access token even without the openid scope.
	oauthOnly := url.Values{}
	for key, values := range query {
		oauthOnly[key] = append([]string(nil), values...)
	}
	oauthOnly.Set("scope", "email profile")
	start = request(http.MethodGet, "/authorize?"+oauthOnly.Encode(), nil)
	redirect, err = url.Parse(start.Header().Get("Location"))
	if err != nil || start.Code != http.StatusFound || redirect.Path != "/oidc/consent" {
		t.Fatalf("OAuth-only authorization: %d %v %v %s", start.Code, redirect, err, start.Body.String())
	}
	authID = redirect.Query().Get("authRequestID")
	if err := db.Model(&model.OIDCAuthRequest{}).Where("id = ?", authID).
		Updates(map[string]interface{}{"approved": true, "account_id": account.ID, "auth_time": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	callback = request(http.MethodGet, "/authorize/callback?id="+url.QueryEscape(authID), nil)
	redirect, err = url.Parse(callback.Header().Get("Location"))
	if err != nil || callback.Code != http.StatusFound || redirect.Query().Get("code") == "" {
		t.Fatalf("OAuth-only code: %d %v %v", callback.Code, redirect, err)
	}
	form.Set("code", redirect.Query().Get("code"))
	result = request(http.MethodPost, "/oauth/token", form)
	if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), `"access_token"`) {
		t.Fatalf("OAuth-only token exchange: %d %s", result.Code, result.Body.String())
	}
	secretHashBytes, err := bcrypt.GenerateFromPassword([]byte("test-client-secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	confidential := model.OIDCClient{ID: "confidential-app", OwnerID: &account.ID, Name: "Private app", HomepageURL: "http://localhost:9999/", SecretHash: string(secretHashBytes),
		RedirectURIsJSON: `["http://localhost:9999/callback"]`}
	if err := db.Create(&confidential).Error; err != nil {
		t.Fatal(err)
	}
	query.Set("client_id", confidential.ID)
	start = request(http.MethodGet, "/authorize?"+query.Encode(), nil)
	redirect, err = url.Parse(start.Header().Get("Location"))
	if err != nil || start.Code != http.StatusFound || redirect.Path != "/oidc/consent" {
		t.Fatalf("confidential authorization: %d %v %v", start.Code, redirect, err)
	}
	authID = redirect.Query().Get("authRequestID")
	if err := db.Model(&model.OIDCAuthRequest{}).Where("id = ?", authID).
		Updates(map[string]interface{}{"approved": true, "account_id": account.ID, "auth_time": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	callback = request(http.MethodGet, "/authorize/callback?id="+url.QueryEscape(authID), nil)
	redirect, err = url.Parse(callback.Header().Get("Location"))
	if err != nil || callback.Code != http.StatusFound || redirect.Query().Get("code") == "" {
		t.Fatalf("confidential code: %d %v %v", callback.Code, redirect, err)
	}
	privateForm := url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {"http://localhost:9999/callback"},
		"code_verifier": {verifier}, "code": {redirect.Query().Get("code")}}
	privateRequest := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(privateForm.Encode()))
	privateRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	privateRequest.SetBasicAuth(confidential.ID, "test-client-secret")
	privateResult := httptest.NewRecorder()
	provider.ServeHTTP(privateResult, privateRequest)
	if privateResult.Code != http.StatusOK || !strings.Contains(privateResult.Body.String(), `"access_token"`) {
		t.Fatalf("client_secret_basic exchange: %d %s", privateResult.Code, privateResult.Body.String())
	}
	var privateTokens struct {
		Access string `json:"access_token"`
	}
	if err := json.Unmarshal(privateResult.Body.Bytes(), &privateTokens); err != nil || privateTokens.Access == "" {
		t.Fatalf("confidential token response: %v", err)
	}
	clientRequest := func(path string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(confidential.ID, "test-client-secret")
		resp := httptest.NewRecorder()
		provider.ServeHTTP(resp, req)
		return resp
	}
	introspect := url.Values{"token": {privateTokens.Access}}
	if resp := clientRequest("/oauth/introspect", introspect); resp.Code != http.StatusOK ||
		!strings.Contains(resp.Body.String(), `"active":true`) {
		t.Fatalf("introspection rejected live token: %d %s", resp.Code, resp.Body.String())
	}
	if resp := clientRequest("/revoke", introspect); resp.Code != http.StatusOK {
		t.Fatalf("revocation failed: %d %s", resp.Code, resp.Body.String())
	}
	if resp := clientRequest("/oauth/introspect", introspect); resp.Code != http.StatusOK ||
		!strings.Contains(resp.Body.String(), `"active":false`) {
		t.Fatalf("revoked token still active: %d %s", resp.Code, resp.Body.String())
	}
	badLogout := request(http.MethodGet, "/end_session?"+url.Values{
		"id_token_hint": {tokens.ID}, "post_logout_redirect_uri": {"https://attacker.example.test/"},
	}.Encode(), nil)
	if badLogout.Code != http.StatusBadRequest || badLogout.Header().Get("Location") != "" {
		t.Fatalf("unregistered logout URL: got %d, want 400 without redirect", badLogout.Code)
	}
	var rotatedTokens struct {
		Access string `json:"access_token"`
	}
	if err := json.Unmarshal(rotated.Body.Bytes(), &rotatedTokens); err != nil || rotatedTokens.Access == "" {
		t.Fatalf("refresh response missing access token: %v", err)
	}
	checkRotatedToken := func(want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/userinfo", nil)
		req.Header.Set("Authorization", "Bearer "+rotatedTokens.Access)
		resp := httptest.NewRecorder()
		provider.ServeHTTP(resp, req)
		if resp.Code != want {
			t.Fatalf("userinfo for rotated access token: got %d, want %d", resp.Code, want)
		}
	}
	checkRotatedToken(http.StatusOK)
	logout := request(http.MethodGet, "/end_session?"+url.Values{
		"id_token_hint": {tokens.ID}, "post_logout_redirect_uri": {"http://localhost:9999/signed-out"},
		"state": {"logout-state"},
	}.Encode(), nil)
	location, err := url.Parse(logout.Header().Get("Location"))
	if err != nil || logout.Code != http.StatusFound || location.String() != "http://localhost:9999/signed-out?state=logout-state" {
		t.Fatalf("RP-initiated logout: %d %v %v %s", logout.Code, location, err, logout.Body.String())
	}
	checkRotatedToken(http.StatusForbidden)
	assertLoginCount(3) // OAuth-only grants count too; logout/revocation retain history.
}

func TestPostgresSiblingArticleQueriesDoNotShareConditions(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.Webmention{}, &model.SentWebmention{}, &model.OutgoingWebmention{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(&model.Config{})
	base := time.Now().Add(-time.Hour)
	var posts [3]model.Article
	for i := range posts {
		posts[i] = model.Article{Slug: fmt.Sprintf("neighbor-%d", i), Title: "Neighbor", Content: "body",
			TemplateID: solitudes.ArticleTemplateID, Version: 1, CreatedAt: base.Add(time.Duration(i) * time.Minute)}
		if err := db.Create(&posts[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	relatedSiblingArticle(&posts[1], nil)
	if posts[1].SibilingArticle == nil || posts[1].SibilingArticle.Prev.ID != posts[0].ID || posts[1].SibilingArticle.Next.ID != posts[2].ID {
		t.Fatalf("previous/next queries leaked conditions into each other: %+v", posts[1].SibilingArticle)
	}
}

func TestPostgresSiblingArticlesStayWithinTheirKind(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.Webmention{}, &model.SentWebmention{}, &model.OutgoingWebmention{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(&model.Config{})
	base := time.Now().Add(-time.Hour)
	// In order of publication: an article, a note, an article, a note. Notes
	// ("Note") stay separate whether the title was generated or handwritten.
	// Tags are given as RawTags: saving an article rebuilds Tags from it.
	entries := []model.Article{
		{Slug: "first-article", Title: "First article"},
		{Slug: "20260101000000", Title: "20260101000000", ObjectType: "Note", GeneratedNoteTitle: true},
		{Slug: "second-article", Title: "Second article", RawTags: "Notes"},
		{Slug: "20260102000000", Title: "20260102000000", ObjectType: "Note", RawTags: "Daily"},
	}
	for i := range entries {
		entries[i].Content, entries[i].TemplateID, entries[i].Version = "body", solitudes.ArticleTemplateID, 1
		entries[i].CreatedAt = base.Add(time.Duration(i) * time.Minute)
		if err := db.Create(&entries[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	neighbors := func(index int) (string, string) {
		var loaded model.Article
		if err := db.First(&loaded, "id = ?", entries[index].ID).Error; err != nil {
			t.Fatal(err)
		}
		relatedSiblingArticle(&loaded, nil)
		if loaded.SibilingArticle.Prev.GeneratedNoteTitle != (index == 3) || loaded.SibilingArticle.Next.GeneratedNoteTitle {
			t.Errorf("incorrect title origin on neighbors of %q", loaded.Slug)
		}
		return loaded.SibilingArticle.Prev.ID, loaded.SibilingArticle.Next.ID
	}
	for _, tc := range []struct {
		name       string
		index      int
		prev, next string
	}{
		{"an article skips the note after it", 0, "", entries[2].ID},
		{"an article skips the note before it and has no note as its next", 2, entries[0].ID, ""},
		{"a note leads to the next note", 1, "", entries[3].ID},
		{"a note leads back to the previous note", 3, entries[1].ID, ""},
	} {
		if prev, next := neighbors(tc.index); prev != tc.prev || next != tc.next {
			t.Errorf("%s: previous=%q next=%q, want previous=%q next=%q", tc.name, prev, next, tc.prev, tc.next)
		}
	}
}
