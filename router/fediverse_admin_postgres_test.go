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
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/translator"
)

// adminFediverseRoutes mounts the federation management endpoints with a
// real admin translator, as the admin pages are served.
func adminFediverseRoutes(t *testing.T, site *fediverseTestSite) {
	t.Helper()
	t.Chdir("..")
	previous, previousAdmin := translator.Trans, translator.AdminTrans
	t.Cleanup(func() { translator.Trans, translator.AdminTrans = previous, previousAdmin })
	translator.Reload("indie", "default")
	tr, _ := translator.AdminTrans.GetTranslator("en")
	site.app.Use(func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxTranslator, &translator.Translator{Translator: tr, Trans: tr})
		return nil
	})
	site.app.Post("/admin/fediverse/followers/remove", removeFediverseFollower)
	site.app.Post("/admin/fediverse/deliveries/failed/retry", retryDeliveries)
	site.app.Delete("/admin/fediverse/deliveries/failed", discardDeliveries)
	site.app.Post("/admin/fediverse/deliveries/{id}/retry", retryDeliveries)
	site.app.Delete("/admin/fediverse/deliveries/{id}", discardDeliveries)
	site.app.Post("/admin/fediverse/blocks", createFediverseBlock)
	site.app.Delete("/admin/fediverse/blocks/{id}", deleteFediverseBlock)
	site.app.Post("/admin/webmentions/outgoing/{id}/resend", resendOutgoingWebmention)
}

func adminForm(method, path string, fields url.Values) *http.Request {
	request := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(fields.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return request
}

// Removing a follower deletes it here and sends its server a Reject naming
// the original Follow, so the remote side stops showing it as following.
func TestPostgresAdminRemovesAFollowerWithAReject(t *testing.T) {
	site := newFediverseTestSite(t)
	adminFediverseRoutes(t, site)
	remote := newFakeFediverseServer(t)
	follow := map[string]any{"id": remote.actorID() + "#follow/7", "type": "Follow", "actor": remote.actorID(), "object": actorID(site.author.ID)}
	if status, body := site.do(t, remote.signedActivity(t, "/ap/users/"+site.author.ID+"/inbox", follow)); status != http.StatusAccepted {
		t.Fatalf("follow: %d %s", status, body)
	}
	var follower model.FediverseFollower
	if err := site.db.Take(&follower, "actor_id = ?", remote.actorID()).Error; err != nil || follower.FollowID != follow["id"] {
		t.Fatalf("the follow id is not recorded: %+v %v", follower, err)
	}
	deliverDueActivities() // the Accept

	if status, _ := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/followers/remove", url.Values{"account_id": {site.author.ID}, "actor_id": {"https://nowhere.example/users/x"}})); status != http.StatusNotFound {
		t.Fatalf("removing an unknown follower: status %d, want 404", status)
	}
	if status, body := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/followers/remove", url.Values{"account_id": {site.author.ID}, "actor_id": {remote.actorID()}})); status != http.StatusNoContent {
		t.Fatalf("remove follower: %d %s", status, body)
	}
	var count int64
	if err := site.db.Model(&model.FediverseFollower{}).Count(&count).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if count != 0 {
		t.Fatal("the follower is still stored")
	}
	deliverDueActivities()
	deliveries := remote.deliveries()
	reject := deliveries[len(deliveries)-1]
	object := reject.Embedded("object")
	if reject.Type() != "Reject" || activitypub.ID(reject["actor"]) != actorID(site.author.ID) || object == nil ||
		object.Type() != "Follow" || object.String("id") != follow["id"] || activitypub.ID(object["actor"]) != remote.actorID() ||
		activitypub.ID(object["object"]) != actorID(site.author.ID) {
		t.Fatalf("reject: %+v", reject)
	}
	if path := remote.received[len(remote.received)-1].URL.Path; path != "/users/alice/inbox" {
		t.Fatalf("the Reject went to %s, want the follower's own inbox", path)
	}
	for i := range 2 {
		if i == 1 {
			follow["id"] = remote.actorID() + "#follow/8"
		}
		if status, body := site.do(t, remote.signedActivity(t, "/ap/users/"+site.author.ID+"/inbox", follow)); status != 202 {
			t.Fatal(status, body)
		}
		if err := site.db.Model(&model.FediverseFollower{}).Count(&count).Error; err != nil || count != int64(i) {
			t.Errorf("follow replay %d: %d %v", i, count, err)
		}
	}
}

// Failed deliveries stay for the administrator: retrying one starts again
// from the first attempt, discarding removes it, and the bulk actions only
// touch failed ones.
func TestPostgresAdminRetriesAndDiscardsDeliveries(t *testing.T) {
	site := newFediverseTestSite(t)
	adminFediverseRoutes(t, site)
	later := time.Now().Add(time.Hour)
	rows := []model.FediverseDelivery{
		{AccountID: site.author.ID, Inbox: "https://a.example/inbox", Payload: "{}", Attempts: 8, NextAttemptAt: later, Failed: true, LastStatus: 410, LastError: "Gone"},
		{AccountID: site.author.ID, Inbox: "https://b.example/inbox", Payload: "{}", Attempts: 3, NextAttemptAt: later, Failed: true},
		{AccountID: site.author.ID, Inbox: "https://c.example/inbox", Payload: "{}", Attempts: 1, NextAttemptAt: later},
	}
	if err := site.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if status, _ := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/deliveries/"+rows[0].ID+"/retry", nil)); status != http.StatusNoContent {
		t.Fatalf("retry: %d", status)
	}
	var retried model.FediverseDelivery
	if err := site.db.Take(&retried, "id = ?", rows[0].ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if retried.Failed || retried.Attempts != 0 || retried.NextAttemptAt.After(time.Now()) {
		t.Fatalf("retried delivery: %+v", retried)
	}
	if status, _ := site.do(t, adminForm(http.MethodDelete, "/admin/fediverse/deliveries/failed", nil)); status != http.StatusNoContent {
		t.Fatalf("discard failed: %d", status)
	}
	var left []model.FediverseDelivery
	site.db.Order("inbox").Find(&left)
	if len(left) != 2 || left[0].ID != rows[0].ID || left[1].ID != rows[2].ID {
		t.Fatalf("discarding failed deliveries left %+v", left)
	}
	if status, _ := site.do(t, adminForm(http.MethodDelete, "/admin/fediverse/deliveries/"+rows[2].ID, nil)); status != http.StatusNoContent {
		t.Fatalf("discard one: %d", status)
	}
	if status, _ := site.do(t, adminForm(http.MethodDelete, "/admin/fediverse/deliveries/"+rows[2].ID, nil)); status != http.StatusNotFound {
		t.Fatalf("discarding a missing delivery: %d, want 404", status)
	}
	if status, _ := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/deliveries/not-an-id/retry", nil)); status != http.StatusNotFound {
		t.Fatalf("retrying a malformed id: %d, want 404", status)
	}
}

// A block removes what the blocked server already has here and refuses what
// it sends next; unblocking lets it in again.
func TestPostgresAdminBlockRemovesFollowsAndRefusesTheServer(t *testing.T) {
	site := newFediverseTestSite(t)
	adminFediverseRoutes(t, site)
	site.app.Post("/webmention", receiveWebmention)
	remote := newFakeFediverseServer(t)
	follow := map[string]any{"id": remote.actorID() + "#follow/1", "type": "Follow", "actor": remote.actorID(), "object": actorID(site.author.ID)}
	if status, _ := site.do(t, remote.signedActivity(t, "/inbox", follow)); status != http.StatusAccepted {
		t.Fatalf("follow: %d", status)
	}
	host := strings.TrimPrefix(remote.server.URL, "http://")
	host = host[:strings.Index(host, ":")]

	if status, body := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/blocks", url.Values{"target": {"@alice@" + host}})); status != http.StatusBadRequest || !strings.Contains(string(body), "example.social") {
		t.Fatalf("a handle must be refused with guidance: %d %s", status, body)
	}
	if status, body := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/blocks", url.Values{"target": {host}, "reason": {"spam"}})); status != http.StatusNoContent {
		t.Fatalf("block: %d %s", status, body)
	}
	if status, _ := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/blocks", url.Values{"target": {host}})); status != http.StatusConflict {
		t.Fatalf("blocking twice: %d, want 409", status)
	}
	var block model.FediverseBlock
	if err := site.db.Take(&block, "target = ?", host).Error; err != nil || block.Kind != model.FediverseBlockDomain || block.Reason != "spam" {
		t.Fatalf("block row: %+v %v", block, err)
	}
	var followers, queued int64
	if err := site.db.Model(&model.FediverseFollower{}).Count(&followers).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := site.db.Model(&model.FediverseDelivery{}).Count(&queued).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if followers != 0 || queued != 0 {
		t.Fatalf("after the block: %d followers and %d queued deliveries, want none", followers, queued)
	}
	if status, _ := site.do(t, remote.signedActivity(t, "/inbox", follow)); status != http.StatusForbidden {
		t.Fatalf("a blocked server's activity: %d, want 403", status)
	}
	if status, _ := postWebmention(t, site.app, remote.server.URL+"/post", "https://example.test/hello-fediverse"); status != http.StatusForbidden {
		t.Fatalf("a blocked server's Webmention: %d, want 403", status)
	}

	if status, _ := site.do(t, adminForm(http.MethodDelete, "/admin/fediverse/blocks/"+block.ID, nil)); status != http.StatusNoContent {
		t.Fatalf("unblock: %d", status)
	}
	if status, _ := site.do(t, remote.signedActivity(t, "/inbox", follow)); status != http.StatusAccepted {
		t.Fatalf("after unblocking the follow: %d, want 202", status)
	}
}

// Resending a failed outgoing Webmention queues it again from scratch.
func TestPostgresAdminResendsAnOutgoingWebmention(t *testing.T) {
	site := newFediverseTestSite(t)
	adminFediverseRoutes(t, site)
	row := model.OutgoingWebmention{ArticleID: &site.post.ID, Source: "https://example.test/hello-fediverse", Target: "https://other.example/post",
		Status: model.OutgoingWebmentionFailed, Attempts: 6, Error: "endpoint answered 500", NextAttemptAt: time.Now().Add(time.Hour)}
	if err := site.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if status, _ := site.do(t, adminForm(http.MethodPost, "/admin/webmentions/outgoing/"+row.ID+"/resend", nil)); status != http.StatusNoContent {
		t.Fatalf("resend: %d", status)
	}
	if err := site.db.Take(&row, "id = ?", row.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if row.Status != model.OutgoingWebmentionPending || row.Attempts != 0 || row.Error != "" || row.NextAttemptAt.After(time.Now()) {
		t.Fatalf("resent row: %+v", row)
	}
}

// Finished records are pruned after their retention; pending work never is.
func TestPostgresFederationRecordsArePrunedAfterRetention(t *testing.T) {
	site := newFediverseTestSite(t)
	now := time.Now()
	old, recent := now.AddDate(0, 0, -100), now.AddDate(0, 0, -1)
	deliveries := []model.FediverseDelivery{
		{AccountID: site.author.ID, Inbox: "https://old-failed.example/inbox", Payload: "{}", NextAttemptAt: old, Failed: true},
		{AccountID: site.author.ID, Inbox: "https://recent-failed.example/inbox", Payload: "{}", NextAttemptAt: recent, Failed: true},
		{AccountID: site.author.ID, Inbox: "https://old-pending.example/inbox", Payload: "{}", NextAttemptAt: old},
	}
	mentions := []model.OutgoingWebmention{
		{Source: "s", Target: "https://old-orphan.example/", Status: model.OutgoingWebmentionSent, NextAttemptAt: old},
		{ArticleID: &site.post.ID, Source: "s", Target: "https://old-sent.example/", Status: model.OutgoingWebmentionSent, NextAttemptAt: old},
		{ArticleID: &site.post.ID, Source: "s", Target: "https://recent-sent.example/", Status: model.OutgoingWebmentionSent, NextAttemptAt: recent},
		{ArticleID: &site.post.ID, Source: "s", Target: "https://old-pending.example/", Status: model.OutgoingWebmentionPending, NextAttemptAt: old},
	}
	if err := site.db.Create(&deliveries).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&mentions).Error; err != nil {
		t.Fatal(err)
	}
	// UpdatedAt is set on create; move the old rows back in time.
	if err := site.db.Exec("UPDATE fediverse_deliveries SET updated_at = ? WHERE inbox LIKE 'https://old-%'", old).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Exec("UPDATE outgoing_webmentions SET updated_at = ? WHERE target LIKE 'https://old-%'", old).Error; err != nil {
		t.Fatal(err)
	}
	pruned, err := model.PruneFederationRecords(t.Context(), site.db, now)
	if err != nil || pruned != 2 {
		t.Fatalf("pruned %d: %v, want the old failed delivery and the orphaned Webmention", pruned, err)
	}
	var inboxes, targets []string
	if err := site.db.Model(&model.FediverseDelivery{}).Order("inbox").Pluck("inbox", &inboxes).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&model.OutgoingWebmention{}).Order("target").Pluck("target", &targets).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Join(inboxes, " ") != "https://old-pending.example/inbox https://recent-failed.example/inbox" ||
		strings.Join(targets, " ") != "https://old-pending.example/ https://old-sent.example/ https://recent-sent.example/" {
		t.Fatalf("kept deliveries %v and Webmentions %v", inboxes, targets)
	}
}

func TestPostgresBlockOnlyRootActor(t *testing.T) {
	s := newFediverseTestSite(t)
	adminFediverseRoutes(t, s)
	actor := "https://multi.example/?author=bob"
	if code, body := s.do(t, adminForm(http.MethodPost, "/admin/fediverse/blocks", url.Values{"kind": {"actor"}, "target": {actor}})); code != 204 {
		t.Fatal(code, body)
	}
	var b model.FediverseBlock
	if err := s.db.Take(&b).Error; err != nil || b.Kind != model.FediverseBlockActor || b.Target != actor {
		t.Fatal(b, err)
	}
}

func TestPostgresHiddenParentDeliveryControls(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	const path = "/admin/fediverse/deliveries"
	s.pages.Get(path, requireAdmin, fediverseDeliveriesPage)
	s.pages.Post(path+"/{id}/retry", requireAdmin, retryDeliveries)
	s.pages.Post(path+"/failed/retry", requireAdmin, retryDeliveries)
	var rows []model.FediverseDelivery
	for i, name := range []string{"held", "paused", "waiting", "failed"} {
		rows = append(rows, model.FediverseDelivery{Activity: "Create Note", AccountID: s.reader.ID, Inbox: "https://" + name + ".example/inbox", Payload: `{"type":"Create","object":{"type":"Note"}}`, HeldForParent: i < 2, Failed: i%2 == 1, Attempts: 2, NextAttemptAt: time.Now().Add(time.Hour)})
	}
	if err := s.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for filter, want := range map[string]int{"all": 4, "held": 2, "pending": 1, "failed": 1} {
		code, body, _ := s.page(t, "GET", path+"?status="+filter, "author-session", nil)
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if code != 200 || err != nil {
			t.Fatal(code, err)
		}
		list := doc.Find("[data-testid=admin-fediverse-delivery]")
		if list.Length() != want || strings.TrimSpace(doc.Find(`a[href="?status=held"] span`).Text()) != "2" {
			t.Errorf("%s: rows %d filter %s", filter, list.Length(), doc.Find(".comment-filter-bar").Text())
		}
		list.Each(func(_ int, row *goquery.Selection) {
			held := strings.Contains(row.Text(), "held.example") || strings.Contains(row.Text(), "paused.example")
			if held && (row.Find("input,[data-testid=admin-retry-delivery]").Length() != 0 || strings.Contains(row.Text(), "Next try") || !strings.Contains(row.Text(), "parent message") || row.Find("[data-testid=admin-discard-delivery]").Length() != 1) {
				t.Errorf("held controls %s", row.Text())
			}
			if !held && row.Find("[data-testid=admin-retry-delivery]").Length() != 1 {
				t.Errorf("lost retry %s", row.Text())
			}
		})
	}
	if code, _, _ := s.page(t, "POST", path+"/"+rows[0].ID+"/retry", "author-session", nil); code != 409 {
		t.Error("retry held", code)
	}
	if err := batchOperations["fediverse-deliveries"]["retry"].run(&s.author, rows[1].ID, nil); err == nil {
		t.Error("batch restarted held delivery")
	}
	if code, _, _ := s.page(t, "POST", path+"/failed/retry", "author-session", nil); code != 204 {
		t.Error(code)
	}
	for i, initial := range rows {
		var d model.FediverseDelivery
		if err := s.db.Take(&d, "id=?", initial.ID).Error; err != nil || d.HeldForParent != (i < 2) || d.Failed != (i == 1) || (d.Attempts == 0) != (i == 3) {
			t.Error(i, d, err)
		}
	}
}
