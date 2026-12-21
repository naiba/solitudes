//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/google/uuid"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
)

func TestPostgresContentReports(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	themes, err := theme.LoadThemes("resource/themes")
	if err != nil {
		t.Fatal(err)
	}
	model.SyncThemeConfig(solitudes.System.Config(), themes)
	if err := s.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}); err != nil {
		t.Fatal(err)
	}
	old := activeOIDCProvider
	t.Cleanup(func() { activeOIDCProvider = old })
	app := newApp()
	const reader, admin, endpoint, inbox = "reader-session", "author-session", "/api/reports", "/admin/reports"
	request := func(token, path string, form url.Values) *httptest.ResponseRecorder {
		method := "GET"
		if form != nil {
			method = "POST"
		}
		r := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(form.Encode()))
		r.Header.Set("Origin", "https://example.test")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Accept", "text/html")
		if token != "" {
			r.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w
	}
	check := func(token, path string, form url.Values, status int) string {
		t.Helper()
		w := request(token, path, form)
		if w.Code != status {
			t.Fatalf("%s: got %d want %d", path, w.Code, status)
		}
		return w.Body.String()
	}
	note := model.Article{AuthorID: &s.author.ID, Slug: "discussion-poll", Content: "Choose", Version: 1, ObjectType: "Question", Visibility: model.VisibilityPublic, TemplateID: solitudes.ArticleTemplateID}
	parent := model.Comment{AccountID: &s.author.ID, ArticleID: &s.post.ID, Content: "Discussion", Version: 1, IsSpam: true}
	for _, obj := range []any{&note, &parent} {
		if err := s.db.Create(obj).Error; err != nil {
			t.Fatal(err)
		}
	}
	child := model.Comment{ArticleID: &s.post.ID, ReplyTo: &parent.ID, Content: "Reply", Version: 1}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	form := func(kind, id, reason string) url.Values {
		return url.Values{"kind": {kind}, "id": {id}, "generation": {"0"}, "reason": {reason}}
	}
	report := form("article", s.post.ID, "First reason <script>")
	check("", endpoint, report, 302)
	check(reader, inbox, nil, 403)
	check(reader, endpoint, url.Values{}, 400)
	for _, bad := range []url.Values{form("unknown", s.post.ID, "text"), form("article", "bad", "text"), form("user", s.author.ID, "  "), form("comment", child.ID, strings.Repeat("字", 1001)), form("note", note.ID, "a\x00b")} {
		check(reader, endpoint, bad, 400)
	}
	for _, bad := range []url.Values{form("note", s.post.ID, "text"), form("article", note.ID, "text"), form("comment", child.ID, "text"), form("user", uuid.NewString(), "text"), form("article", uuid.NewString(), "text")} {
		check(reader, endpoint, bad, 404)
	}
	check(reader, endpoint, form("user", s.reader.ID, "self"), 403)
	check(admin, endpoint, report, 403)
	report.Set("generation", "1")
	check(reader, endpoint, report, 404)
	report.Set("generation", "0")
	if err := s.db.Model(&parent).Update("is_spam", false).Error; err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"private", "held_while_closed", "is_spam"} {
		if err := s.db.Model(&child).Update(field, true).Error; err != nil {
			t.Fatal(err)
		}
		check(reader, endpoint, form("comment", child.ID, "text"), 404)
		if err := s.db.Model(&child).Update(field, false).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.Model(&s.post).Update("disable_comment", true).Error; err != nil {
		t.Fatal(err)
	}
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- request(reader, endpoint, report).Code }()
	}
	a, b := <-results, <-results
	if (a != 201 || b != 200) && (a != 200 || b != 201) {
		t.Fatalf("concurrent submissions returned %d %d", a, b)
	}
	check(reader, endpoint, form("article", s.post.ID, "replacement"), 200)
	check(reader, endpoint, form("note", note.ID, strings.Repeat("字", 1000)), 201)
	check(reader, endpoint, form("comment", child.ID, "Comment reason\r\nwith details"), 201)
	check(reader, endpoint, form("user", s.author.ID, "User reason"), 201)
	for _, path := range []string{articlePathOf(&s.post), "/account", "/admin/comments", profilePath(&s.author)} {
		if strings.Contains(check(admin, path, nil, 200), "First reason") {
			t.Fatalf("reason leaked into %s", path)
		}
	}
	list := check(admin, inbox, nil, 200)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(list))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Find("[data-report-record]").Length() != 4 || !strings.Contains(doc.Text(), "First reason <script>") || strings.Contains(list, "First reason <script>") || strings.Contains(list, "replacement") || !strings.Contains(list, "#comment-"+child.ID) {
		t.Fatal("wrong pending targets or reason")
	}
	id := doc.Find("[data-report-record=article] input[name=id]").AttrOr("value", "")
	if uuid.Validate(id) != nil {
		t.Fatal("missing resolution target")
	}
	resolve := url.Values{"id": {id}, "result": {"handled"}, "note": {"Internal outcome"}}
	check(reader, inbox+"/resolve", resolve, 403)
	if err := s.db.Model(&s.reader).Update("role", model.RoleEditor).Error; err != nil {
		t.Fatal(err)
	}
	check(reader, inbox, nil, 403)
	check(reader, inbox+"/resolve", resolve, 403)
	check(admin, inbox+"/resolve", url.Values{"id": {id}, "result": {"delete"}}, 400)
	check(admin, inbox+"/resolve", url.Values{"id": {id}, "result": {"handled"}, "note": {strings.Repeat("字", 1001)}}, 400)
	check(admin, inbox+"?status=unknown", nil, 400)
	check(admin, inbox+"?page=-1", nil, 400)
	check(admin, inbox+"/resolve", resolve, 303)
	resolve.Set("result", "dismissed")
	resolve.Set("note", "overwritten")
	check(admin, inbox+"/resolve", resolve, 409)
	history := check(admin, inbox+"?status=resolved", nil, 200)
	if !strings.Contains(history, "Internal outcome") || !strings.Contains(history, "First reason") || strings.Contains(history, "overwritten") || strings.Contains(check(admin, inbox, nil, 200), "First reason") {
		t.Error("resolution lost, overwritten, or still pending")
	}
	check(reader, endpoint, report, 201)
	if err := s.db.Model(&parent).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if hidden := check(admin, inbox, nil, 200); strings.Contains(hidden, "#comment-"+child.ID) || !strings.Contains(hidden, "Comment reason") {
		t.Error("hidden thread exposed in report queue or report lost")
	}
	if err := s.db.Model(&parent).Update("is_spam", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.post).Update("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	check(reader, endpoint, report, 404)
	check(reader, endpoint, form("comment", child.ID, "Hidden"), 404)
	if err := s.db.Delete(&note).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.author).Update("directory_hidden", true).Error; err != nil {
		t.Fatal(err)
	}
	list = check(admin, inbox, nil, 200)
	if strings.Contains(list, "#comment-"+child.ID) || strings.Contains(list, articlePathOf(&s.post)) || strings.Contains(list, "discussion-poll") || !strings.Contains(list, "Comment reason") || !strings.Contains(list, strings.Repeat("字", 1000)) {
		t.Error("unavailable targets must lose links but keep records")
	}
	// A remote answer is readable through a public conversation on this site.
	// Detaching it from the member's reply must remove that path from the queue.
	post := model.RemotePost{Kind: model.FollowKindFediverse, ObjectID: "https://remote.example/story", Visibility: model.AudiencePublic, Content: "Story", PublishedAt: time.Now()}
	if err := s.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	root := model.Comment{AccountID: &s.author.ID, RemotePostID: &post.ID, Content: "My reply"}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	remoteID := "https://remote.example/answer"
	reply := model.Comment{Nickname: "Remote", RemotePostID: &post.ID, ReplyTo: &root.ID, Source: "activitypub", RemoteID: &remoteID, Content: "Their answer"}
	if err := s.db.Create(&reply).Error; err != nil {
		t.Fatal(err)
	}
	thread := check(reader, "/replies/"+root.ID, nil, 200)
	if !strings.Contains(thread, `data-report-id="`+reply.ID+`"`) || !strings.Contains(thread, `data-report-id="`+root.ID+`"`) {
		t.Fatal("public conversation missing report actions")
	}
	remoteReport := form("comment", reply.ID, "Remote reason")
	check(reader, endpoint, remoteReport, 201)
	if !strings.Contains(check(admin, inbox, nil, 200), "/replies/"+reply.ID) {
		t.Fatal("remote report lacks link")
	}
	if err := s.db.Model(&reply).Update("reply_to", nil).Error; err != nil {
		t.Fatal(err)
	}
	check(reader, endpoint, remoteReport, 404)
	if hidden := check(admin, inbox, nil, 200); strings.Contains(hidden, "/replies/"+reply.ID) || !strings.Contains(hidden, "Remote reason") {
		t.Error("queue exposes orphaned remote answer or lost report")
	}
	if err := s.db.Model(&s.reader).Update("disabled_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	check(admin, endpoint, form("user", s.reader.ID, "disabled"), 404)

}
