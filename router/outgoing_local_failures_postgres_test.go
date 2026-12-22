//go:build postgres_test

package router

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

// useUnreachableProxy points the site's outgoing requests at a proxy that
// cannot be reached: every request fails on this site's side.
func useUnreachableProxy(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	listener.Close()
	if err := egress.Configure("http://" + closed); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { egress.Configure("") })
	previousClient := newFediverseClient
	newFediverseClient = publicFetchClient
	t.Cleanup(func() { newFediverseClient = previousClient })
}

// failReads makes reads of one table fail, as under a statement timeout.
func failReads(t *testing.T, db *gorm.DB, table string) {
	t.Helper()
	var mu sync.Mutex
	name := "test:fail-reads-" + table
	if err := db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		// Also a table read under an alias ("followed_sources AS f"), which
		// gorm keeps as the table expression.
		aliased := tx.Statement.TableExpr != nil && strings.HasPrefix(tx.Statement.TableExpr.SQL, table+" ")
		if tx.Statement.Table == table || aliased {
			tx.AddError(errors.New("simulated statement timeout"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(name) })
}

// Long past the grace, failures on this site's side count as the other
// side's: a proxy that never comes back no longer keeps work forever.
var longFailingLocally = time.Now().Add(-localFailureGrace - time.Hour)

// Responses to check wait while this site's proxy fails: counted as the
// source's failures, an outage of half an hour deleted every response not
// yet verified, and dropped the edits of the others.
func TestPostgresWebmentionChecksWaitOutThisSitesProxy(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	useUnreachableProxy(t)
	target := "https://example.test/" + site.post.Slug
	mention := func(source string, status string, since *time.Time) model.Webmention {
		t.Helper()
		row := model.Webmention{ArticleID: site.post.ID, Source: source, Target: target, Status: status, NeedsCheck: true,
			Attempts: maxWebmentionAttempts - 1, NextCheckAt: time.Now().Add(-time.Minute), LocalFailureSince: since}
		if err := site.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	pending := mention("https://93.184.215.20/pending", model.WebmentionPending, nil)
	verified := mention("https://93.184.215.20/verified", model.WebmentionVerified, nil)
	given := mention("https://93.184.215.20/given-up", model.WebmentionPending, &longFailingLocally)
	verifyDueWebmentions(publicFetchClient())
	for _, row := range []model.Webmention{pending, verified} {
		var stored model.Webmention
		if err := site.db.Take(&stored, "id = ?", row.ID).Error; err != nil {
			t.Fatalf("%s was removed while this site's proxy failed", row.Source)
		}
		if !stored.NeedsCheck || stored.Attempts != maxWebmentionAttempts-1 || !stored.NextCheckAt.After(time.Now()) || stored.LocalFailureSince == nil {
			t.Fatalf("%s after this site's proxy failed: %+v", row.Source, stored)
		}
	}
	var left int64
	if err := site.db.Model(&model.Webmention{}).Where("id = ?", given.ID).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatal("a response this site could not check for days was kept: the grace has no end")
	}
}

// Outgoing Webmentions wait while this site's proxy fails, up to the grace.
func TestPostgresOutgoingWebmentionsWaitOutThisSitesProxy(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	useUnreachableProxy(t)
	row := func(target string, since *time.Time) model.OutgoingWebmention {
		t.Helper()
		outgoing := model.OutgoingWebmention{Source: "https://example.test/" + site.post.Slug, Target: target, Status: model.OutgoingWebmentionPending,
			Attempts: maxOutgoingWebmentionAttempts - 1, NextAttemptAt: time.Now().Add(-time.Minute), LocalFailureSince: since}
		if err := site.db.Create(&outgoing).Error; err != nil {
			t.Fatal(err)
		}
		return outgoing
	}
	waiting := row("https://93.184.215.21/post", nil)
	given := row("https://93.184.215.21/other", &longFailingLocally)
	sendDueWebmentions(publicFetchClient())
	if err := site.db.Take(&waiting, "id = ?", waiting.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if waiting.Status != model.OutgoingWebmentionPending || waiting.Attempts != maxOutgoingWebmentionAttempts-1 || !waiting.NextAttemptAt.After(time.Now()) {
		t.Fatalf("after this site's proxy failed: %+v", waiting)
	}
	if err := site.db.Take(&given, "id = ?", given.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if given.Status != model.OutgoingWebmentionFailed {
		t.Fatalf("past the grace: %s, want failed", given.Status)
	}
}

// Deliveries past the grace count their failures again.
func TestPostgresDeliveriesFailingLocallyForDaysCountAgain(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	useUnreachableProxy(t)
	author := actorID(site.author.ID)
	if err := enqueueDelivery(site.author.ID, []string{"https://93.184.215.22/inbox"}, map[string]any{"id": author + "#create", "type": "Create",
		"actor": author, "object": map[string]any{"id": author + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&model.FediverseDelivery{}).Where("TRUE").Updates(map[string]any{"attempts": maxDeliveryAttempts - 1, "local_failure_since": longFailingLocally}).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	var row model.FediverseDelivery
	if err := site.db.Take(&row, "TRUE").Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !row.Failed || row.Attempts != maxDeliveryAttempts {
		t.Fatalf("past the grace: failed %v, attempts %d", row.Failed, row.Attempts)
	}
}

// Feeds this site cannot reach through its proxy are not counted as
// failing, and keep their pace: a proxy outage marked every followed feed
// failing and put its next read off by up to a day.
func TestPostgresFeedsWaitOutThisSitesProxy(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	useUnreachableProxy(t)
	source := func(address string, since *time.Time) model.FeedSource {
		t.Helper()
		row := model.FeedSource{URL: address, NextFetchAt: time.Now().Add(-time.Minute), Failures: 2, LocalFailureSince: since}
		if err := site.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFeed, Target: address, State: model.FollowStateActive}).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	waiting := source("https://93.184.215.23/feed", nil)
	given := source("https://93.184.215.23/other", &longFailingLocally)
	pollDueFeeds(time.Now())
	if err := site.db.Take(&waiting, "url = ?", waiting.URL).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if waiting.Failures != 2 || waiting.LocalFailureSince == nil || waiting.NextFetchAt.After(time.Now().Add(localFailureRetryDelay+time.Minute)) {
		t.Fatalf("after this site's proxy failed: failures %d, next %v", waiting.Failures, waiting.NextFetchAt)
	}
	if err := site.db.Take(&given, "url = ?", given.URL).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if given.Failures != 3 {
		t.Fatalf("past the grace: failures %d, want 3", given.Failures)
	}
}

// A discussion this site could not fetch stays asked for, until the grace.
func TestPostgresDiscussionFetchesWaitOutThisSitesProxy(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	useUnreachableProxy(t)
	post := func(object string, since *time.Time) model.RemotePost {
		t.Helper()
		row := model.RemotePost{ObjectID: object, Kind: model.FollowKindFediverse, AuthorID: "https://93.184.215.24/users/a",
			Visibility: model.AudiencePublic, PublishedAt: time.Now(), ThreadFetchPending: true, ThreadFetchLocalFailureSince: since}
		if err := site.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	waiting := post("https://93.184.215.24/notes/1", nil)
	given := post("https://93.184.215.24/notes/2", &longFailingLocally)
	// Last tried (updated) long enough ago to be tried again.
	if err := site.db.Model(&model.RemotePost{}).Where("id = ?", given.ID).UpdateColumn("updated_at", time.Now().Add(-2*localFailureRetryDelay)).Error; err != nil {
		t.Fatal(err)
	}
	fetchPendingThreads()
	if err := site.db.Take(&waiting, "id = ?", waiting.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !waiting.ThreadFetchPending || waiting.ThreadFetchedAt != nil || waiting.ThreadFetchLocalFailureSince == nil {
		t.Fatalf("after this site's proxy failed: %+v", waiting)
	}
	if err := site.db.Take(&given, "id = ?", given.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if given.ThreadFetchPending {
		t.Fatal("a discussion this site could not fetch for days is still asked for")
	}
}

// The inbox asks again (503) when this site cannot fetch the sender's key
// or a boosted post through its proxy: answered 401, or taken and dropped,
// the activity was lost.
func TestPostgresInboxAsksAgainWhenThisSiteCannotFetch(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	// Known: followed, with the key cached.
	if _, err := remoteActor(t.Context(), bob, true); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFediverse, Target: bob, State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	useUnreachableProxy(t)
	post := func(user string, activity map[string]any) *http.Response {
		t.Helper()
		response, err := testRequest(site.app, remote.signed(t, user, "/inbox", activity))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response
	}
	// A sender not known here, on a public address: its key has to be
	// fetched, through the proxy.
	stranger := "https://93.184.215.26/users/carol"
	body, _ := json.Marshal(map[string]any{"id": stranger + "#like-1", "type": "Like", "actor": stranger, "object": articleObjectID(site.post.ID)})
	request := httptest.NewRequest(http.MethodPost, "https://example.test/inbox", bytes.NewReader(body))
	request.Header.Set("Content-Type", activitypub.ContentType)
	if err := activitypub.Sign(request, body, stranger+"#main-key", remote.keys["carol"][1]); err != nil {
		t.Fatal(err)
	}
	response, err := testRequest(site.app, request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
		t.Fatalf("an activity whose sender's key this site could not fetch: %d", response.StatusCode)
	}
	boost := map[string]any{"id": bob + "#announce-1", "type": "Announce", "actor": bob, "object": "https://93.184.215.25/notes/1",
		"to": []string{"https://www.w3.org/ns/activitystreams#Public"}}
	if response := post("bob", boost); response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a boost whose post this site could not fetch: %d", response.StatusCode)
	}
}

// What fails before a delivery leaves (reading the author's key) is this
// site's: it was counted against the server, and given it up.
func TestPostgresAKeyThisSiteCannotReadIsNotTheServersFailure(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	inbox := newSwitchableInbox(t)
	author := actorID(site.author.ID)
	if err := enqueueDelivery(site.author.ID, []string{inbox.server.URL + "/inbox"}, map[string]any{"id": author + "#create", "type": "Create",
		"actor": author, "object": map[string]any{"id": author + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&model.FediverseDelivery{}).Where("TRUE").Update("attempts", maxDeliveryAttempts-1).Error; err != nil {
		t.Fatal(err)
	}
	failReads(t, site.db, "actor_keys")
	deliverDueActivities()
	var row model.FediverseDelivery
	if err := site.db.Take(&row, "TRUE").Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if row.Failed || row.Attempts != maxDeliveryAttempts-1 {
		t.Fatalf("after the key could not be read: failed %v, attempts %d", row.Failed, row.Attempts)
	}
}

// A delivery whose author cannot be looked up for a moment stays queued:
// any failed lookup was taken for an author gone, and the delivery was
// deleted without a trace.
func TestPostgresADeliveryStaysWhenItsAuthorCannotBeLookedUp(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	inbox := newSwitchableInbox(t)
	author := actorID(site.author.ID)
	if err := enqueueDelivery(site.author.ID, []string{inbox.server.URL + "/inbox"}, map[string]any{"id": author + "#create", "type": "Create",
		"actor": author, "object": map[string]any{"id": author + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
		t.Fatal(err)
	}
	failReads(t, site.db, "accounts")
	deliverDueActivities()
	var left int64
	if err := site.db.Model(&model.FediverseDelivery{}).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 1 || len(inbox.got()) != 0 {
		t.Fatalf("a delivery whose author could not be read: %d left, sent %v", left, inbox.got())
	}
}

// An Undo whose embedded Follow names no object removes the follow by its
// id: it removed nothing, and the follower got everything still.
func TestPostgresAnUndoOfAFollowWithoutObjectUnfollows(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: bob, Inbox: bob + "/inbox", FollowID: bob + "#follows/1"}).Error; err != nil {
		t.Fatal(err)
	}
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": bob + "#undo-1", "type": "Undo", "actor": bob,
		"object": map[string]any{"id": bob + "#follows/1", "type": "Follow", "actor": bob}})); status != http.StatusAccepted {
		t.Fatalf("undo: %d %s", status, body)
	}
	var left int64
	if err := site.db.Model(&model.FediverseFollower{}).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatal("the follower stayed")
	}
}

// The inbox asks again (503) when this site's database fails while it
// looks up the sender: reading the cached actor, reading this site's own
// key to fetch it, or keeping it. Answered 401, the sender took the
// activity for forged and never sent it again.
func TestPostgresInboxAsksAgainWhenThisSiteCannotLookUpTheSender(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	// Bob is known here; Carol has to be fetched.
	if _, err := remoteActor(t.Context(), bob, true); err != nil {
		t.Fatal(err)
	}
	likes := 0
	like := func(t *testing.T, user, actor string) {
		t.Helper()
		likes++
		response, err := testRequest(site.app, remote.signed(t, user, "/inbox", map[string]any{"id": fmt.Sprintf("%s#like-%d", actor, likes),
			"type": "Like", "actor": actor, "object": articleObjectID(site.post.ID)}))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
			t.Fatalf("status %d, Retry-After %q, want 503 with Retry-After", response.StatusCode, response.Header.Get("Retry-After"))
		}
	}
	t.Run("reading the cached sender", func(t *testing.T) {
		failReads(t, site.db, "remote_actors")
		like(t, "bob", bob)
	})
	t.Run("reading this site's key to fetch the sender", func(t *testing.T) {
		failReads(t, site.db, "actor_keys")
		like(t, "carol", carol)
	})
	t.Run("keeping the fetched sender", func(t *testing.T) {
		failWrites(t, site.db, "remote_actors")
		like(t, "carol", carol)
	})
}

// A discussion stays asked for when this site cannot read its own key to
// fetch it: taken for the server's failure, the request was answered and
// the discussion not read again until the cooldown.
func TestPostgresDiscussionFetchesWaitWhenThisSiteCannotReadItsKey(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	row := model.RemotePost{ObjectID: "https://93.184.215.24/notes/1", Kind: model.FollowKindFediverse, AuthorID: "https://93.184.215.24/users/a",
		Visibility: model.AudiencePublic, PublishedAt: time.Now(), ThreadFetchPending: true}
	if err := site.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	failReads(t, site.db, "actor_keys")
	fetchPendingThreads()
	if err := site.db.Take(&row, "id = ?", row.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !row.ThreadFetchPending || row.ThreadFetchedAt != nil || row.ThreadFetchLocalFailureSince == nil {
		t.Fatalf("after this site's key could not be read: pending %v, fetched %v, local failure since %v",
			row.ThreadFetchPending, row.ThreadFetchedAt, row.ThreadFetchLocalFailureSince)
	}
}

// Feed entries lose their NUL characters (allowed in JSON strings, refused
// in PostgreSQL text), read at a poll or when the feed is followed (see
// model.KeepTextValid). Kept, they made the database refuse the feed, and
// the failure, taken for this site's, had it read again every five minutes
// for three days; followed directly, the feed was never remembered and
// never read.
func TestPostgresFeedEntriesLoseTheirNULCharacters(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/feed+json")
		fmt.Fprintf(w, `{"version":"https://jsonfeed.org/version/1","title":"Blog\u0000","home_page_url":"%[1]s/","items":[
			{"id":"%[1]s/posts/1","url":"%[1]s/posts/1","title":"Hello\u0000 there","content_html":"<p>Body\u0000 text</p>","author":{"name":"Ann\u0000"}},
			{"id":"%[1]s/posts/2\u0000","title":"Second","content_html":"<p>More</p>"}]}`, server.URL)
	}))
	t.Cleanup(server.Close)
	source := model.FeedSource{URL: server.URL + "/feed.json", NextFetchAt: time.Now().Add(-time.Minute)}
	if err := site.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFeed, Target: source.URL, State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	pollDueFeeds(time.Now())
	if err := site.db.Take(&source, "url = ?", source.URL).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if source.Failures != 0 || source.LastError != "" || source.LocalFailureSince != nil {
		t.Fatalf("the feed failed: failures %d, error %q, local failure since %v", source.Failures, source.LastError, source.LocalFailureSince)
	}
	var entry model.RemotePost
	if err := site.db.Take(&entry, "url = ?", server.URL+"/posts/1").Error; err != nil {
		t.Fatal(err)
	}
	if entry.AuthorName != "Ann" || entry.Title != "Hello there" || strings.ContainsRune(entry.Content, 0) || !strings.Contains(entry.Content, "Body text") {
		t.Fatalf("entry kept as %q by %q: %q", entry.Title, entry.AuthorName, entry.Content)
	}
	// An entry known only by an id that is no address (it holds a NUL) is
	// left out, like any entry without an address; the others are kept.
	var second int64
	if err := site.db.Model(&model.RemotePost{}).Where("title = ?", "Second").Count(&second).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if second != 0 {
		t.Fatal("an entry without an address was kept")
	}
	// Followed directly, the feed is remembered with its entries.
	status, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {server.URL + "/direct.json"}})
	if status != http.StatusSeeOther || !strings.Contains(location, "notice=followed") {
		t.Fatalf("following the feed directly: %d %s", status, location)
	}
	var direct model.FeedSource
	if err := site.db.Take(&direct, "url = ?", server.URL+"/direct.json").Error; err != nil || direct.Title != "Blog" {
		t.Fatalf("the feed followed directly was not remembered: %+v %v", direct, err)
	}
}

// One author's key that cannot be used holds back that author's
// deliveries only: taken for the server's unreachability, it put off every
// other author's deliveries to the same server.
func TestPostgresOneAuthorsBrokenKeyHoldsBackNoOtherAuthor(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	inbox := newSwitchableInbox(t)
	if err := site.db.Create(&model.ActorKey{AccountID: site.author.ID, PublicKeyPEM: "broken", PrivateKeyPEM: "broken"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, account := range []*model.Account{&site.author, &site.reader} {
		actor := actorID(account.ID)
		if err := enqueueDelivery(account.ID, []string{inbox.server.URL + "/inbox"}, map[string]any{"id": actor + "#create", "type": "Create",
			"actor": actor, "object": map[string]any{"id": actor + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	deliverDueActivities()
	if got := inbox.got(); len(got) != 1 || !strings.Contains(got[0], actorID(site.reader.ID)) {
		t.Fatalf("the server received %v, want the other author's Create", got)
	}
	var held model.FediverseDelivery
	if err := site.db.Take(&held, "account_id = ?", site.author.ID).Error; err != nil {
		t.Fatal(err)
	}
	if held.Failed || held.Attempts != 0 || held.LocalFailureSince == nil {
		t.Fatalf("the delivery that could not be signed: failed %v, attempts %d, local failure since %v", held.Failed, held.Attempts, held.LocalFailureSince)
	}
}

// Work queued again (retried by an administrator, sent again, notified
// again) starts a fresh grace. Kept from its last failures, the first
// failure of this site's proxy after the retry counted against the other
// server at once, and gave its whole queue up.
func TestPostgresWorkQueuedAgainStartsAFreshGrace(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	adminFediverseRoutes(t, site.fediverseTestSite)
	site.app.Post("/webmention", receiveWebmention)
	stale := longFailingLocally
	future := time.Now().Add(24 * time.Hour)
	// PostgreSQL rounds deadlines to microseconds. A retry must replace the old backoff.
	started := time.Now().Add(-time.Microsecond)
	dueNow := func(at time.Time) bool { return !at.Before(started) && !at.After(time.Now().Add(time.Microsecond)) }
	author := actorID(site.author.ID)
	for _, name := range []string{"one", "two"} {
		if err := enqueueDelivery(site.author.ID, []string{"https://93.184.215.30/users/" + name + "/inbox"}, map[string]any{"id": author + "#create-" + name,
			"type": "Create", "actor": author, "object": map[string]any{"id": author + "#note-" + name, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := site.db.Model(&model.FediverseDelivery{}).Where("TRUE").Updates(map[string]any{"failed": true, "attempts": 3, "next_attempt_at": future, "local_failure_since": stale}).Error; err != nil {
		t.Fatal(err)
	}
	readDeliveries := func() []model.FediverseDelivery {
		t.Helper()
		var deliveries []model.FediverseDelivery
		if err := site.db.Order("inbox").Find(&deliveries).Error; err != nil || len(deliveries) != 2 {
			t.Fatalf("expected two deliveries, got %d: %v", len(deliveries), err)
		}
		return deliveries
	}
	deliveries := readDeliveries()
	if status, body := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/deliveries/"+deliveries[0].ID+"/retry", nil)); status != http.StatusNoContent {
		t.Fatalf("retry: %d %s", status, body)
	}
	if err := batchOperations["fediverse-deliveries"]["retry"].run(nil, deliveries[1].ID, noBatchRecord); err != nil {
		t.Fatal(err)
	}
	for i, delivery := range readDeliveries() {
		if delivery.ID != deliveries[i].ID || delivery.Failed || delivery.LocalFailureSince != nil || delivery.Attempts != 0 || !dueNow(delivery.NextAttemptAt) {
			t.Errorf("delivery %s after retry: %+v", deliveries[i].ID, delivery)
		}
	}
	target := "https://example.test/" + site.post.Slug
	mention := func(source string) model.Webmention {
		t.Helper()
		row := model.Webmention{ArticleID: site.post.ID, Source: source, Target: target, Status: model.WebmentionVerified,
			Attempts: 3, NextCheckAt: future, LocalFailureSince: &stale}
		if err := site.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	rechecked, notified := mention("https://93.184.215.31/a"), mention("https://93.184.215.31/b")
	if err := moderateWebmentionByID(rechecked.ID, "recheck", nil); err != nil {
		t.Fatal(err)
	}
	if status, body := postWebmention(t, site.app, notified.Source, target); status != http.StatusAccepted {
		t.Fatalf("notified again: %d %s", status, body)
	}
	for _, row := range []model.Webmention{rechecked, notified} {
		var stored model.Webmention
		if err := site.db.Take(&stored, "id = ?", row.ID).Error; err != nil {
			t.Fatalf("query: %v", err)
		}
		if !stored.NeedsCheck || stored.Status != model.WebmentionVerified || stored.LocalFailureSince != nil || stored.Attempts != 0 || !dueNow(stored.NextCheckAt) {
			t.Errorf("Webmention after recheck: %+v", stored)
		}
	}

	comment := memberCommentOnPost(t, site)
	outgoing := func(source string, commentID *string) model.OutgoingWebmention {
		t.Helper()
		row := model.OutgoingWebmention{ArticleID: &site.post.ID, CommentID: commentID, Source: source, Target: "https://93.184.215.32/post",
			Status: model.OutgoingWebmentionFailed, Error: "previous failure", Attempts: 3, NextAttemptAt: future, LocalFailureSince: &stale}
		if err := site.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	resent := outgoing(publicBaseURL()+"/a", nil)
	queuedAgain := outgoing(publicBaseURL()+"/b", nil)
	replyResent := outgoing(publicBaseURL()+"/replies/"+comment.ID, &comment.ID)
	if err := resendOutgoingWebmentionByID(resent.ID); err != nil {
		t.Fatal(err)
	}
	if err := queueOutgoingWebmentions(queuedAgain.Source, &site.post.ID, nil, map[string]bool{queuedAgain.Target: true}); err != nil {
		t.Fatal(err)
	}
	if err := resendReplyWebmentions(comment.ID); err != nil {
		t.Fatal(err)
	}
	for _, row := range []model.OutgoingWebmention{resent, queuedAgain, replyResent} {
		var stored model.OutgoingWebmention
		if err := site.db.Take(&stored, "id = ?", row.ID).Error; err != nil {
			t.Fatalf("query: %v", err)
		}
		if stored.Status != model.OutgoingWebmentionPending || stored.LocalFailureSince != nil || stored.Error != "" || stored.Attempts != 0 || !dueNow(stored.NextAttemptAt) {
			t.Errorf("Webmention after resend: %+v", stored)
		}
	}
}

func TestPostgresWebmentionDiscoveryPlaintextInTunnel(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	now := time.Now()
	row := model.OutgoingWebmention{Source: "https://example.test/" + site.post.Slug, Target: "https://93.184.215.21/post", Status: model.OutgoingWebmentionPending, NextAttemptAt: now.Add(-time.Minute)}
	if err := site.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	var calls atomic.Int32
	client := &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.String() != row.Target {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		return nil, tls.RecordHeaderError{Msg: "unexpected plaintext", Conn: conn}
	})}
	sendDueWebmentions(client)
	sendDueWebmentions(client)
	var saved model.OutgoingWebmention
	if err := site.db.Take(&saved, "id=?", row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || saved.Status != model.OutgoingWebmentionPending || saved.Attempts != 0 || saved.LocalFailureSince == nil || saved.LocalFailureSince.Before(now.Add(-time.Millisecond)) || saved.NextAttemptAt.Before(now.Add(localFailureRetryDelay)) || saved.NextAttemptAt.After(time.Now().Add(localFailureRetryDelay+time.Millisecond)) || !strings.Contains(saved.Error, "unexpected plaintext") {
		t.Fatalf("discovery did not defer after one request: %d calls, %+v", calls.Load(), saved)
	}
}
