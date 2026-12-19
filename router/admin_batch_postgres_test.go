//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/blevesearch/bleve/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func batchTestApp(account *model.Account) *testHTTPRouter {
	app := newTestRouter()
	app.Use(auditMiddleware, func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxAccount, account)
		return nil
	})
	app.Post("/admin/batch/{kind}", batchHandler)
	app.Post("/admin/settings/egress-test", requireAdmin, testEgressProxy)
	app.Get(imageProxyPath, serveProxiedImage)
	return app
}

// sendAdminRequest returns the status, the body and the audit events the
// request left.
func sendAdminRequest(t *testing.T, db *gorm.DB, app *testHTTPRouter, method, path, contentType string, body []byte) (int, []byte, []model.AuditEvent) {
	t.Helper()
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := testRequest(app, request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var raw bytes.Buffer
	raw.ReadFrom(response.Body)
	var events []model.AuditEvent
	if err := db.Where("request_id = ?", response.Header.Get("X-Request-ID")).Order("created_at, target_id").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, raw.Bytes(), events
}

func postBatch(t *testing.T, db *gorm.DB, app *testHTTPRouter, kind, action string, ids ...string) (int, batchResult, []model.AuditEvent) {
	t.Helper()
	body, _ := json.Marshal(batchRequest{Action: action, IDs: ids})
	status, raw, events := sendAdminRequest(t, db, app, http.MethodPost, "/admin/batch/"+kind, "application/json", body)
	var result batchResult
	if status == http.StatusOK {
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatalf("batch answer %s: %v", raw, err)
		}
	}
	return status, result, events
}

func batchFixture(t *testing.T) (*gorm.DB, model.Account, model.Account, model.Article) {
	t.Helper()
	db := newWebmentionTestSite(t)
	// Article withdrawal expires quote grants and queues their revocations
	// in the same transaction as the moderation record.
	if err := db.AutoMigrate(&model.FediverseDelivery{}, &model.DiscardedCreate{}, &model.FediverseFollower{},
		&model.QuoteGrant{}, &model.RemoteActor{}, &model.DeliveredNote{}); err != nil {
		t.Fatal(err)
	}
	admin := model.Account{Email: "batch-admin@example.test", Nickname: "Batch Admin", Role: model.RoleAdmin}
	editor := model.Account{Email: "batch-editor@example.test", Nickname: "Batch Editor", Role: model.RoleEditor}
	for _, account := range []*model.Account{&admin, &editor} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	article := createWebmentionArticle(t, db, "batch-story", model.VisibilityPublic, false)
	if err := db.Model(&article).Updates(map[string]any{"author_id": admin.ID, "comment_num": 3, "tags": gorm.Expr("ARRAY['keep','drop']")}).Error; err != nil {
		t.Fatal(err)
	}
	return db, admin, editor, article
}

func assertAuditTargets(t *testing.T, events []model.AuditEvent, action, actor string, targets ...string) {
	t.Helper()
	// Refused items have records of their own (see assertRefusalRecorded).
	var done []model.AuditEvent
	for _, event := range events {
		if event.Outcome == "success" {
			done = append(done, event)
		}
	}
	events = done
	if len(events) != len(targets) {
		t.Fatalf("%s: want %d audit events, got %+v", action, len(targets), events)
	}
	want := map[string]bool{}
	for _, target := range targets {
		want[target] = true
	}
	for _, event := range events {
		if event.Action != action || event.Outcome != "success" || event.ActorID != actor || !want[event.TargetID] || event.Route != "/admin/batch/{kind}" {
			t.Errorf("%s: unexpected audit event %+v", action, event)
		}
	}
}

// assertRefusalRecorded checks a refused batch item has one failure
// record, and no record of a change.
func assertRefusalRecorded(t *testing.T, events []model.AuditEvent, action, actor, target string, status int) {
	t.Helper()
	var refusals []model.AuditEvent
	for _, event := range events {
		if event.Action != action || event.TargetID != target {
			continue
		}
		if event.Outcome == "success" {
			t.Fatalf("%s: a refused item was recorded as done: %+v", action, event)
		}
		refusals = append(refusals, event)
	}
	if len(refusals) != 1 || refusals[0].Outcome != "failure" || refusals[0].Status != status || refusals[0].ActorID != actor ||
		refusals[0].Route != "/admin/batch/{kind}" {
		t.Fatalf("%s: records of the refused item %s: %+v, want one failure with status %d", action, target, refusals, status)
	}
}

// Comments are hidden, restored and deleted in one request; each changed
// comment gets its own audit record. Missing items record a refusal and unchanged items are skipped.
func TestPostgresAdminBatchModeratesCommentsAndAuditsEachOne(t *testing.T) {
	db, admin, editor, article := batchFixture(t)
	var comments []model.Comment
	for i := 0; i < 3; i++ {
		comment := model.Comment{Nickname: fmt.Sprintf("Reader %d", i), Content: "hello", Version: 1, ArticleID: &article.ID}
		if err := db.Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
		comments = append(comments, comment)
	}
	app := batchTestApp(&admin)
	missing := uuid.NewString()
	commentNum := func() uint {
		var current model.Article
		if err := db.Take(&current, "id = ?", article.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return current.CommentNum
	}

	status, result, events := postBatch(t, db, app, "comments", "spam", comments[0].ID, comments[1].ID, missing)
	if status != http.StatusOK || result.Done != 2 || len(result.Failed) != 1 || result.Failed[0] != missing {
		t.Fatalf("spam: %d %+v", status, result)
	}
	assertAuditTargets(t, events, "comment.spam", admin.ID, comments[0].ID, comments[1].ID)
	assertRefusalRecorded(t, events, "comment.spam", admin.ID, missing, http.StatusNotFound)
	if commentNum() != 1 {
		t.Fatalf("comment count after hiding two of three: %d", commentNum())
	}

	// Already spam: nothing changes and nothing is recorded.
	status, result, events = postBatch(t, db, app, "comments", "spam", comments[0].ID)
	if status != http.StatusOK || result.Done != 0 || result.Unchanged != 1 || len(events) != 0 {
		t.Fatalf("repeated spam: %d %+v %+v", status, result, events)
	}

	status, result, events = postBatch(t, db, app, "comments", "restore", comments[0].ID, comments[1].ID)
	if status != http.StatusOK || result.Done != 2 || commentNum() != 3 {
		t.Fatalf("restore: %d %+v count %d", status, result, commentNum())
	}
	assertAuditTargets(t, events, "comment.restore", admin.ID, comments[0].ID, comments[1].ID)

	status, result, events = postBatch(t, db, app, "comments", "delete", comments[2].ID)
	if status != http.StatusOK || result.Done != 1 {
		t.Fatalf("delete: %d %+v", status, result)
	}
	assertAuditTargets(t, events, "comment.delete", admin.ID, comments[2].ID)
	if err := db.Take(&model.Comment{}, "id = ?", comments[2].ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("deleted comment still there: %v", err)
	}

	// Only administrators moderate comments.
	if status, _, _ := postBatch(t, db, batchTestApp(&editor), "comments", "delete", comments[0].ID); status != http.StatusForbidden {
		t.Fatalf("editor batch on comments: %d, want 403", status)
	}
	if err := db.Take(&model.Comment{}, "id = ?", comments[0].ID).Error; err != nil {
		t.Fatal("a refused batch deleted a comment")
	}

	// Malformed requests change nothing.
	tooMany := make([]string, maxBatchItems+1)
	for i := range tooMany {
		tooMany[i] = uuid.NewString()
	}
	for name, request := range map[string]func() int{
		"too many": func() int { s, _, _ := postBatch(t, db, app, "comments", "delete", tooMany...); return s },
		"none":     func() int { s, _, _ := postBatch(t, db, app, "comments", "delete"); return s },
		"duplicate": func() int {
			s, _, _ := postBatch(t, db, app, "comments", "delete", comments[0].ID, comments[0].ID)
			return s
		},
		"unknown action": func() int { s, _, _ := postBatch(t, db, app, "comments", "publish", comments[0].ID); return s },
	} {
		if status := request(); status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, status)
		}
	}
	if status, _, _ := postBatch(t, db, app, "accounts", "delete", admin.ID); status != http.StatusNotFound {
		t.Errorf("unknown list: %d, want 404", status)
	}
	if err := db.Take(&model.Comment{}, "id = ?", comments[0].ID).Error; err != nil {
		t.Fatal("a malformed batch deleted a comment")
	}
}

// Editors may batch-delete only their own articles; another author's fails
// for that item and is neither deleted nor recorded as deleted. The
// refusal is recorded: a batch of refused items, used to find out which
// articles exist, left no record at all, and was even marked routine.
func TestPostgresAdminBatchArticlesRespectAuthorship(t *testing.T) {
	db, _, editor, article := batchFixture(t)
	status, result, events := postBatch(t, db, batchTestApp(&editor), "articles", "delete", article.ID)
	if status != http.StatusOK || result.Done != 0 || len(result.Failed) != 1 {
		t.Fatalf("editor deleting the admin's article: %d %+v", status, result)
	}
	assertRefusalRecorded(t, events, "article.delete", editor.ID, article.ID, http.StatusNotFound)
	if err := db.Take(&model.Article{}, "id = ?", article.ID).Error; err != nil {
		t.Fatal("the article was deleted")
	}
}

// Queue upkeep and editorial labels change no one's content or access: they
// are done but not written to the security audit.
func TestPostgresAdminBatchUpkeepIsNotAudited(t *testing.T) {
	db, admin, _, article := batchFixture(t)
	app := batchTestApp(&admin)
	missing := uuid.NewString()
	if status, failed, events := postBatch(t, db, app, "outgoing-webmentions", "resend", missing); status != 200 || len(failed.Failed) != 1 || len(events) != 1 || events[0].TargetID != missing || events[0].Action != "admin.operation" || events[0].Details != "outgoing-webmentions.resend" || events[0].Outcome != "failure" || events[0].Status != http.StatusNotFound {
		t.Errorf("missing row: %d %+v %+v", status, failed, events)
	}
	var outgoing []model.OutgoingWebmention
	for i := 0; i < 2; i++ {
		row := model.OutgoingWebmention{ArticleID: &article.ID, Source: "https://example.test/batch-story", Target: fmt.Sprintf("https://other.example/%d", i),
			Status: model.OutgoingWebmentionFailed, Attempts: 3, Error: "endpoint answered 500", NextAttemptAt: time.Now().Add(time.Hour)}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		outgoing = append(outgoing, row)
	}
	status, result, events := postBatch(t, db, app, "outgoing-webmentions", "resend", outgoing[0].ID, outgoing[1].ID)
	if status != http.StatusOK || result.Done != 2 || len(events) != 0 {
		t.Fatalf("resend: %d %+v audit %+v", status, result, events)
	}
	var pending int64
	if err := db.Model(&model.OutgoingWebmention{}).Where("status = ? AND attempts = 0", model.OutgoingWebmentionPending).Count(&pending).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if pending != 2 {
		t.Fatalf("resent notifications pending: %d", pending)
	}
	status, result, events = postBatch(t, db, app, "tags", "delete", "drop")
	if status != http.StatusOK || result.Done != 1 || len(events) != 0 {
		t.Fatalf("tag delete: %d %+v audit %+v", status, result, events)
	}
	var tags string
	db.Raw("SELECT array_to_string(tags, ',') FROM articles WHERE id = ?", article.ID).Scan(&tags)
	if tags != "keep" {
		t.Fatalf("tags after deleting one: %q", tags)
	}
}

// Every view of a broken remote image (the other site refusing it, or no
// proxy set) used to add a request.error to the security audit, for
// anonymous visitors too. Testing the proxy added one entry per click.
func TestPostgresAuditIgnoresUnavailableImagesAndProxyTests(t *testing.T) {
	db, admin, editor, _ := batchFixture(t)
	previousDir := imageCacheDir
	imageCacheDir = t.TempDir()
	t.Cleanup(func() { imageCacheDir = previousDir })
	app := batchTestApp(&admin)

	egress.Configure("")
	t.Cleanup(func() { egress.Configure("") })
	host := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(host.Close)
	path := proxiedImageURL(host.URL + "/gone.png")
	if status, _, events := sendAdminRequest(t, db, app, http.MethodGet, path, "", nil); status != http.StatusServiceUnavailable || len(events) != 0 {
		t.Fatalf("image without a proxy: %d audit %+v", status, events)
	}
	previousClient := imageFetchClient
	imageFetchClient = func() *http.Client { return egress.Client(5*time.Second, false) }
	t.Cleanup(func() { imageFetchClient = previousClient })
	egresstest.Use(t, nil, nil)
	// An image deleted at its site answers 404 here too; one its site fails
	// to serve answers 502. Neither is recorded.
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	t.Cleanup(failing.Close)
	for _, view := range []struct {
		path   string
		status int
	}{{path, http.StatusNotFound}, {path, http.StatusNotFound}, {proxiedImageURL(failing.URL + "/broken.png"), http.StatusBadGateway}, {proxiedImageURL(failing.URL + "/broken.png"), http.StatusBadGateway}} {
		if status, _, events := sendAdminRequest(t, db, app, http.MethodGet, view.path, "", nil); status != view.status || len(events) != 0 {
			t.Fatalf("image the other site refuses (%s): %d audit %+v", view.path, status, events)
		}
	}

	form := []byte(url.Values{"egress_proxy": {"ftp://proxy.example:21"}}.Encode())
	status, body, events := sendAdminRequest(t, db, app, http.MethodPost, "/admin/settings/egress-test", "application/x-www-form-urlencoded", form)
	if status != http.StatusOK || !strings.Contains(string(body), "\"ok\":false") || len(events) != 0 {
		t.Fatalf("proxy test: %d %s audit %+v", status, body, events)
	}
	// Someone without the right to test is still recorded.
	if status, _, events := sendAdminRequest(t, db, batchTestApp(&editor), http.MethodPost, "/admin/settings/egress-test", "application/x-www-form-urlencoded", form); status != http.StatusForbidden || len(events) != 1 || events[0].Outcome == "success" {
		t.Fatalf("proxy test by an editor: %d audit %+v", status, events)
	}
}

func TestPostgresRapidRoleChangeDuringBatch(t *testing.T) {
	db, admin, _, a := batchFixture(t)
	app := batchTestApp(&admin)
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	solitudes.System.Search = index
	if err := db.Model(&model.Account{}).Where("id=?", admin.ID).UpdateColumn("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	status, result, _ := postBatch(t, db, app, "articles", "delete", a.ID)
	if status != 403 && (status != 200 || result.Done != 0 || len(result.Failed) != 1) {
		t.Error(status, result)
	}
	if err := db.Take(&model.Article{}, "id=?", a.ID).Error; err != nil {
		t.Fatal(err)
	}
}
func TestPostgresLongFollowerBatchKey(t *testing.T) {
	db, admin, _, _ := batchFixture(t)
	app := batchTestApp(&admin)
	long := "https://actor.example/" + strings.Repeat("a", 2000)
	status, result, _ := postBatch(t, db, app, "fediverse-followers", "remove", admin.ID+" "+long)
	if status != 200 || len(result.Failed) != 1 {
		t.Fatal(status, result)
	}
}
