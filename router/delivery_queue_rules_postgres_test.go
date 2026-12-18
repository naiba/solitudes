//go:build postgres_test

package router

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

// unreachableServer accepts connections and closes them at once: every
// delivery to it fails without an answer. It returns its address and the
// number of connections so far.
func unreachableServer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conn.Close()
		}
	}()
	return "http://" + listener.Addr().String(), &accepted
}

// switchableInbox records the activities it receives, as "type id", and
// answers 503 while refusing is set.
type switchableInbox struct {
	server   *httptest.Server
	mu       sync.Mutex
	received []string
	refusing bool
}

func newSwitchableInbox(t *testing.T) *switchableInbox {
	t.Helper()
	inbox := &switchableInbox{}
	inbox.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var activity activitypub.Object
		json.NewDecoder(r.Body).Decode(&activity)
		inbox.mu.Lock()
		defer inbox.mu.Unlock()
		inbox.received = append(inbox.received, activity.Type()+" "+activity.String("id"))
		if inbox.refusing {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(inbox.server.Close)
	return inbox
}

func (i *switchableInbox) refuse(refusing bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.refusing = refusing
}

func (i *switchableInbox) got() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.received...)
}

// queuedActivities lists the queued deliveries of an account, oldest first.
func queuedActivities(t *testing.T, site *followingTestSite, accountID string) []string {
	t.Helper()
	var rows []model.FediverseDelivery
	if err := site.db.Where("account_id = ?", accountID).Order("created_at").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, row := range rows {
		kinds = append(kinds, row.Activity)
	}
	return kinds
}

// A server that cannot be reached puts all its deliveries off until its
// next try. Only skipped within one pass, they stayed due and oldest:
// read first again in every pass, a large backlog for dead servers filled
// each pass's quota and the deliveries to reachable servers were never read.
func TestPostgresAnUnreachableServerDoesNotHoldBackTheOthers(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	previous := maxQueueRowsPerPass
	maxQueueRowsPerPass = 3
	t.Cleanup(func() { maxQueueRowsPerPass = previous })
	dead, tries := unreachableServer(t)
	healthy := newSwitchableInbox(t)
	author := actorID(site.author.ID)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		if err := enqueueDelivery(site.author.ID, []string{dead + "/users/" + name + "/inbox"}, map[string]any{"id": author + "#create-" + name,
			"type": "Create", "actor": author, "object": map[string]any{"id": author + "#note-" + name, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if err := enqueueDelivery(site.author.ID, []string{healthy.server.URL + "/inbox"}, map[string]any{"id": author + "#create-healthy",
		"type": "Create", "actor": author, "object": map[string]any{"id": author + "#note-healthy", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	deliverDueActivities()
	if got := healthy.got(); len(got) != 1 {
		t.Fatalf("after two passes the reachable server received %v", got)
	}
	if n := tries.Load(); n != 1 {
		t.Fatalf("the unreachable server was tried %d times, want once until its retry time", n)
	}
	var due int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("NOT failed AND next_attempt_at <= ?", time.Now()).Count(&due).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if due != 0 {
		t.Fatalf("%d deliveries to the unreachable server are still due", due)
	}
}

// When the server has stayed unreachable through the last retry, its other
// deliveries are given up with it, for the administrator to retry. Put off
// without attempts of their own, they were each retried for half a day in
// turn, and the queue of a server gone for good never emptied.
//
// Their authors are told: given up without an attempt of their own, they
// were left out of the delivery problems, and another author whose
// deliveries went with the server never learned of it.
func TestPostgresAServerGoneForGoodFailsItsWholeQueue(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	dead, _ := unreachableServer(t)
	// The first delivery is the author's; the two given up with the
	// server are another author's.
	accounts := map[string]*model.Account{"a": &site.author, "b": &site.reader, "c": &site.reader}
	for _, name := range []string{"a", "b", "c"} {
		author := actorID(accounts[name].ID)
		if err := enqueueDelivery(accounts[name].ID, []string{dead + "/users/" + name + "/inbox"}, map[string]any{"id": author + "#create-" + name,
			"type": "Create", "actor": author, "object": map[string]any{"id": author + "#note-" + name, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	// The oldest has been retried all but once.
	if err := site.db.Model(&model.FediverseDelivery{}).Where("activity = 'Create Note' AND object_id = ?", actorID(site.author.ID)+"#note-a").Update("attempts", maxDeliveryAttempts-1).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	// All three stay, failed, for the administrator to retry: the two given
	// up with the server say so and were never tried themselves.
	var rows []model.FediverseDelivery
	site.db.Order("created_at").Find(&rows)
	if len(rows) != 3 {
		t.Fatalf("%d deliveries left, want the 3 kept as failed", len(rows))
	}
	for i, row := range rows {
		if !row.Failed {
			t.Fatalf("delivery %d still waits: %+v", i, row)
		}
		if i == 0 {
			if row.Attempts != maxDeliveryAttempts {
				t.Fatalf("the delivery tried to the end has %d attempts", row.Attempts)
			}
			continue
		}
		if row.Attempts != 0 || !strings.HasPrefix(row.LastError, "gave up with the server: ") {
			t.Fatalf("delivery %d given up with the server: attempts %d, error %q", i, row.Attempts, row.LastError)
		}
	}
	problems, err := loadDeliveryProblems(site.reader.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems.Failed) != 1 || problems.Failed[0].Host != deliveryHost(dead+"/inbox") || problems.Failed[0].Reason != "delivery_reason_unreachable" {
		t.Fatalf("the other author's problems: %+v, want the server given up, unreachable", problems.Failed)
	}
}

// This site's proxy failing says nothing of the servers it was to reach:
// such a failure puts deliveries off without counting an attempt, and
// never gives a server up. Counted as the servers' failure, a proxy outage
// of half a day failed every server's queue, deliveries never tried among
// them.
func TestPostgresThisSitesProxyFailingNeverFailsTheQueue(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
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
	author := actorID(site.author.ID)
	for _, inbox := range []string{"https://93.184.215.10/users/a/inbox", "https://93.184.215.10/users/b/inbox", "https://93.184.215.11/inbox"} {
		if err := enqueueDelivery(site.author.ID, []string{inbox}, map[string]any{"id": author + "#create-" + inbox, "type": "Create",
			"actor": author, "object": map[string]any{"id": author + "#note-" + inbox, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	// The oldest has been retried all but once.
	if err := site.db.Model(&model.FediverseDelivery{}).Where("inbox = ?", "https://93.184.215.10/users/a/inbox").Update("attempts", maxDeliveryAttempts-1).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	var rows []model.FediverseDelivery
	site.db.Order("created_at").Find(&rows)
	if len(rows) != 3 {
		t.Fatalf("%d deliveries left, want 3", len(rows))
	}
	for i, row := range rows {
		want := 0
		if i == 0 {
			want = maxDeliveryAttempts - 1
		}
		if row.Failed || row.Attempts != want || !row.NextAttemptAt.After(time.Now()) {
			t.Fatalf("delivery %d after the proxy failed: failed %v, attempts %d (want %d), next %v", i, row.Failed, row.Attempts, want, row.NextAttemptAt)
		}
	}
}

func storeQueuedLikes(t *testing.T, site *followingTestSite, post string, accounts ...string) {
	t.Helper()
	p := model.RemotePost{ObjectID: post, Kind: model.FollowKindFediverse, PublishedAt: time.Now()}
	if err := site.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		if err := site.db.Create(&model.RemoteReaction{AccountID: a, Kind: model.ReactionLike, PostID: p.ID, ActivityID: actorID(a) + "#likes/1"}).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// An Undo waits for, or takes back, the activity it withdraws: keyed by
// the withdrawn activity's own id, it went first while a Like or Follow
// waited for a retry, the server ignored it, and the like or follow it
// withdrew arrived after it and stayed.
func TestPostgresUndoNeverOvertakesWhatItWithdraws(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	inbox := newSwitchableInbox(t)
	member := actorID(site.reader.ID)
	post := inbox.server.URL + "/notes/1"
	target := inbox.server.URL + "/users/bob"
	enqueue := func(activity map[string]any) {
		t.Helper()
		if err := enqueueDelivery(site.reader.ID, []string{inbox.server.URL + "/inbox"}, activity); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	inbox.refuse(true)
	like := map[string]any{"id": member + "#likes/1", "type": "Like", "actor": member, "object": post}
	follow := map[string]any{"id": member + "#follows/1", "type": "Follow", "actor": member, "object": target}
	storeQueuedLikes(t, site, post, site.reader.ID)
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Target: target, Kind: model.FollowKindFediverse, State: model.FollowStatePending, FollowActivityID: member + "#follows/1"}).Error; err != nil {
		t.Fatal(err)
	}
	enqueue(like)
	enqueue(follow)
	deliverDueActivities() // both refused for now: retried in a few minutes
	if got := inbox.got(); len(got) != 2 {
		t.Fatalf("initial attempts %v", got)
	}
	enqueue(map[string]any{"id": member + "#undo-like", "type": "Undo", "actor": member, "object": like})
	enqueue(map[string]any{"id": member + "#undo-follow", "type": "Undo", "actor": member, "object": follow})
	if queued := queuedActivities(t, site, site.reader.ID); len(queued) != 2 || queued[0] != "Undo Like" || queued[1] != "Undo Follow" {
		t.Fatalf("after the Undos, queued: %v", queued)
	}
	// Liked and followed again: each waits for the Undo before it.
	enqueue(map[string]any{"id": member + "#likes/2", "type": "Like", "actor": member, "object": post})
	enqueue(map[string]any{"id": member + "#follows/2", "type": "Follow", "actor": member, "object": target})
	deliverDueActivities() // the Undos are refused for now
	got := inbox.got()
	for _, sent := range got {
		if sent == "Like "+member+"#likes/2" || sent == "Follow "+member+"#follows/2" {
			t.Fatalf("a new like or follow went before the Undo it follows: %v", got)
		}
	}
	// The Undos themselves were sent (and refused); the new like and
	// follow wait behind them, in order.
	if !slices.Contains(got, "Undo "+member+"#undo-like") || !slices.Contains(got, "Undo "+member+"#undo-follow") {
		t.Fatalf("the Undos were not sent: %v", got)
	}
	if queued := queuedActivities(t, site, site.reader.ID); strings.Join(queued, ", ") != "Undo Like, Undo Follow, Like, Follow" {
		t.Fatalf("queued after the second pass: %v", queued)
	}
}

// The order of activities about one object is kept per member: the like
// of one member waiting for a retry held back every other member's like
// of the same post.
func TestPostgresOneMembersRetryDoesNotHoldBackAnother(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	inbox := newSwitchableInbox(t)
	post := inbox.server.URL + "/notes/1"
	inbox.refuse(true)
	storeQueuedLikes(t, site, post, site.reader.ID, site.author.ID)
	first := actorID(site.reader.ID)
	if err := enqueueDelivery(site.reader.ID, []string{inbox.server.URL + "/inbox"}, map[string]any{"id": first + "#likes/1", "type": "Like", "actor": first, "object": post}); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	inbox.refuse(false)
	second := actorID(site.author.ID)
	if err := enqueueDelivery(site.author.ID, []string{inbox.server.URL + "/inbox"}, map[string]any{"id": second + "#likes/1", "type": "Like", "actor": second, "object": post}); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	got := inbox.got()
	if len(got) != 2 || got[1] != "Like "+second+"#likes/1" {
		t.Fatalf("another member's like waited: %v", got)
	}
}

// A Delete takes back what is still queued about its object even when
// nobody is left to send it to: the server whose Create was waiting for a
// retry got the deleted article once it came back.
func TestPostgresADeleteWithNoInboxStillTakesBackTheQueue(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	inbox := newSwitchableInbox(t)
	inbox.refuse(true)
	follower := model.FediverseFollower{AccountID: site.author.ID, ActorID: inbox.server.URL + "/users/x", Inbox: inbox.server.URL + "/inbox"}
	if err := site.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateArticle(&site.post, "Create"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	deliverDueActivities()
	// The follower leaves; then the article is deleted.
	site.db.Where("account_id = ? AND actor_id = ?", site.author.ID, follower.ActorID).Delete(&model.FediverseFollower{})
	if err := federateArticle(&site.post, "Delete"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	var left int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ? AND activity LIKE 'Create%'", articleObjectID(site.post.ID)).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatal("the Create of a deleted article stayed queued")
	}
}

// A delivery is a POST to the inbox itself: a redirect is not followed.
// Followed, a 302 turned the POST into a GET, and the page it led to,
// answering 200, counted as delivered.
func TestPostgresADeliveryDoesNotFollowRedirects(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var landed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/landing" {
			landed.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/landing", http.StatusFound)
	}))
	t.Cleanup(server.Close)
	author := actorID(site.author.ID)
	if err := enqueueDelivery(site.author.ID, []string{server.URL + "/inbox"}, map[string]any{"id": author + "#create", "type": "Create",
		"actor": author, "object": map[string]any{"id": author + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	var row model.FediverseDelivery
	if err := site.db.Take(&row, "TRUE").Error; err != nil {
		t.Fatalf("the redirected delivery counted as delivered: %v", err)
	}
	if row.Attempts != 1 || row.LastStatus != http.StatusFound || landed.Load() != 0 {
		t.Fatalf("after a redirect: attempts %d, status %d, the page it led to asked %d times", row.Attempts, row.LastStatus, landed.Load())
	}
}

// A 307 or 308 keeps the POST and its body, and is followed (as Mastodon
// follows them), signed again for the new address: the signature covers
// the host and path, and the old one did not hold where the inbox moved.
// Refused like the others, the delivery was retried until it failed.
func TestPostgresADeliveryFollowsARedirectThatKeepsThePost(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	key, err := actorKey(site.author.ID)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var verified []string
	// One server, its inbox moved to another path: on two test servers
	// (two ports), the test passed only because the same-host check left
	// the port out.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/inbox" {
			http.Redirect(w, r, "/inbox", http.StatusPermanentRedirect)
			return
		}
		body, _ := io.ReadAll(r.Body)
		parameters, err := activitypub.ParseSignature(r)
		if err == nil {
			err = activitypub.Verify(r, body, parameters, key.PublicKeyPEM)
		}
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			verified = append(verified, "invalid: "+err.Error())
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		verified = append(verified, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	author := actorID(site.author.ID)
	if err := enqueueDelivery(site.author.ID, []string{server.URL + "/users/x/inbox"}, map[string]any{"id": author + "#create", "type": "Create",
		"actor": author, "object": map[string]any{"id": author + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(verified, ",") != "POST /inbox" {
		t.Fatalf("the moved inbox received %v", verified)
	}
	var left int64
	if err := site.db.Model(&model.FediverseDelivery{}).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatal("the delivery that reached the moved inbox stays queued")
	}
}

// A newer Update of an object replaces the older content of what failed
// about it: an administrator retrying the failed ones sent an older Update
// (or a Create with older content) after the newer one, and the server
// showed the old content.
func TestPostgresANewerUpdateReplacesFailedOlderContent(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	author := actorID(site.author.ID)
	inbox := "https://remote.example/inbox"
	activity := func(kind, object, content string) map[string]any {
		return map[string]any{"id": newActivityID(site.author.ID), "type": kind, "actor": author,
			"object": map[string]any{"id": object, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}, "content": content, "inReplyTo": content + "-parent"}}
	}
	queue := func(a map[string]any) {
		t.Helper()
		if err := enqueueDelivery(site.author.ID, []string{inbox}, a); err != nil {
			t.Fatal(err)
		}
	}
	// An Update that failed, then a newer one.
	updated := author + "#updated-note"
	queue(activity("Update", updated, "first edit"))
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ?", updated).Update("failed", true).Error; err != nil {
		t.Fatal(err)
	}
	queue(activity("Update", updated, "second edit"))
	var rows []model.FediverseDelivery
	site.db.Where("object_id = ?", updated).Find(&rows)
	if len(rows) != 1 || !strings.Contains(rows[0].Payload, "second edit") {
		t.Fatalf("queued about the edited note: %+v", rows)
	}
	// A Create that failed, then an Update: the Create carries the new
	// content when it is retried.
	created := author + "#created-note"
	queue(activity("Create", created, "original"))
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ?", created).Update("failed", true).Error; err != nil {
		t.Fatal(err)
	}
	queue(activity("Update", created, "edited"))
	var failedCreate model.FediverseDelivery
	if err := site.db.Take(&failedCreate, "object_id = ? AND activity = 'Create Note'", created).Error; err != nil {
		t.Fatal(err)
	}
	if !failedCreate.Failed || failedCreate.ParentObjectID != "edited-parent" || !strings.Contains(failedCreate.Payload, "edited") || strings.Contains(failedCreate.Payload, "original") {
		t.Fatalf("the failed Create: %+v", failedCreate)
	}
	// An Update still waiting is left to go before the newer one.
	waiting := author + "#waiting-note"
	queue(activity("Update", waiting, "first"))
	queue(activity("Update", waiting, "second"))
	var queued int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ?", waiting).Count(&queued).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if queued != 2 {
		t.Fatalf("%d Updates waiting, want both", queued)
	}
}

// A slow server takes its share of the whole pass, not of each batch: its
// deliveries in a later batch waited for the next pass, and they went in
// order. Counted per batch, its later deliveries got a new share in the
// next batch and went before the ones left from the batch before.
func TestPostgresASlowServerTakesOnlyItsShareOfThePass(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	previous := queueHostBudget
	queueHostBudget = 150 * time.Millisecond
	t.Cleanup(func() { queueHostBudget = previous })
	var mu sync.Mutex
	var slowGot []string
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var activity activitypub.Object
		json.NewDecoder(r.Body).Decode(&activity)
		mu.Lock()
		slowGot = append(slowGot, activity.String("id"))
		mu.Unlock()
		time.Sleep(40 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(slow.Close)
	fast := newSwitchableInbox(t)
	author := actorID(site.author.ID)
	queue := func(inbox string, i int) string {
		t.Helper()
		id := fmt.Sprintf("%s#create-%03d", author, i)
		if err := enqueueDelivery(site.author.ID, []string{inbox}, map[string]any{"id": id, "type": "Create", "actor": author,
			"object": map[string]any{"id": fmt.Sprintf("%s#note-%03d", author, i), "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// 60 deliveries to the slow server (more than a batch), then one to
	// another server, read in the second batch.
	var slowQueued []string
	for i := 0; i < 60; i++ {
		slowQueued = append(slowQueued, queue(slow.URL+"/inbox", i))
	}
	time.Sleep(2 * time.Millisecond)
	queue(fast.server.URL+"/inbox", 99)
	deliverDueActivities()
	if got := fast.got(); len(got) != 1 {
		t.Fatalf("the other server received %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(slowGot) == 0 || len(slowGot) > 5 {
		t.Fatalf("the slow server received %d deliveries in the pass, want its share (a few)", len(slowGot))
	}
	for i, id := range slowGot {
		if id != slowQueued[i] {
			t.Fatalf("the slow server received %v, want the first ones in order", slowGot)
		}
	}
	// The rest wait, untried, for the next pass.
	var waiting int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("NOT failed AND attempts = 0").Count(&waiting).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if waiting != int64(60-len(slowGot)) {
		t.Fatalf("%d deliveries wait, want %d", waiting, 60-len(slowGot))
	}
}

// The database reads a queue row's site as queueHost does: a site past its
// share of a pass is left out of the pass's later batches by it.
func TestPostgresQueueHostSQLMatchesQueueHost(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	for _, address := range []string{"https://example.org.:443/inbox", "http://example.org.:80/a", "https://example.org.:8443/", "https://user@site.example/inbox", "https://%E4%BE%8B.example/inbox", "https://Example.COM/inbox", "https://example.com:8443/a/b", "https://example.com?x=1", "https://example.com#top", "http://127.0.0.1:41234/users/a/inbox", "http://[2001:DB8::1]:80/a"} {
		var got string
		if err := site.db.Raw("SELECT "+queueHostSQL("CAST(@address AS text)"), map[string]any{"address": address}).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got != queueHost(address) {
			t.Errorf("%s: the database reads %q, queueHost %q", address, got, queueHost(address))
		}
	}
}

// A Create that fails after an Update of its object was queued takes the
// Update's content: the Update, waiting behind it, went out once the
// Create failed (ignored by a server without the post), and an
// administrator retrying the Create sent the old content.
func TestPostgresACreateThatFailsLaterTakesTheNewerContent(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) }))
	t.Cleanup(refusing.Close)
	author := actorID(site.author.ID)
	object := author + "#later-note"
	for _, step := range []struct{ kind, content string }{{"Create", "original"}, {"Update", "edited"}} {
		if err := enqueueDelivery(site.author.ID, []string{refusing.URL + "/inbox"}, map[string]any{"id": newActivityID(site.author.ID), "type": step.kind,
			"actor": author, "object": map[string]any{"id": object, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}, "content": step.content, "inReplyTo": step.content + "-parent"}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	deliverDueActivities()
	var created model.FediverseDelivery
	if err := site.db.Take(&created, "object_id = ? AND activity = 'Create Note'", object).Error; err != nil {
		t.Fatal(err)
	}
	if !created.Failed || created.ParentObjectID != "edited-parent" || !strings.Contains(created.Payload, "edited") || strings.Contains(created.Payload, "original") {
		t.Fatalf("the failed Create: %+v", created)
	}
}

// A Create given up with its whole server takes the newer content too.
func TestPostgresACreateGivenUpWithItsServerTakesTheNewerContent(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	dead, _ := unreachableServer(t)
	first := actorID(site.author.ID)
	if err := enqueueDelivery(site.author.ID, []string{dead + "/users/a/inbox"}, map[string]any{"id": first + "#create-first",
		"type": "Create", "actor": first, "object": map[string]any{"id": first + "#first-note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ?", first+"#first-note").Update("attempts", maxDeliveryAttempts-1).Error; err != nil {
		t.Fatal(err)
	}
	reader := actorID(site.reader.ID)
	object := reader + "#given-up-note"
	for _, step := range []struct{ kind, content string }{{"Create", "original"}, {"Update", "edited"}} {
		if err := enqueueDelivery(site.reader.ID, []string{dead + "/users/b/inbox"}, map[string]any{"id": newActivityID(site.reader.ID), "type": step.kind,
			"actor": reader, "object": map[string]any{"id": object, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}, "content": step.content, "inReplyTo": step.content + "-parent"}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	deliverDueActivities()
	var created model.FediverseDelivery
	if err := site.db.Take(&created, "object_id = ? AND activity = 'Create Note'", object).Error; err != nil {
		t.Fatal(err)
	}
	if !created.Failed || created.ParentObjectID != "edited-parent" || created.Attempts != 0 || !strings.Contains(created.Payload, "edited") || strings.Contains(created.Payload, "original") {
		t.Fatalf("the Create given up with its server: %+v", created)
	}
}
func TestPostgresServerFailurePreservesWithdrawals(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	for _, action := range []string{"Delete Note", "Undo Like", "Reject Follow"} {
		row := model.FediverseDelivery{AccountID: site.reader.ID, Inbox: "https://down.example/inbox", Payload: "{}", Activity: action, NextAttemptAt: time.Now()}
		if err := site.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		putOffServer("down.example", &model.FediverseDelivery{ID: site.author.ID, Inbox: "https://down.example/inbox"}, time.Now(), time.Time{})
		if err := site.db.Take(&row).Error; err != nil || row.Failed || !row.NextAttemptAt.After(time.Now()) || row.Attempts != 0 {
			t.Errorf("withdrawal %+v %v", row, err)
		}
	}
}

func TestPostgresOvertakenFailureCannotGiveUpTheServer(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	d := model.FediverseDelivery{AccountID: site.author.ID, Inbox: "https://remote.example/inbox", Activity: "Like", Payload: "{}", Attempts: maxDeliveryAttempts - 1, NextAttemptAt: time.Now()}
	if err := site.db.Create(&d).Error; err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: requestTransport(func(req *http.Request) (*http.Response, error) {
		if err := site.db.Model(&model.FediverseDelivery{}).Where("id=?", d.ID).Update("attempts", 0).Error; err != nil {
			t.Error(err)
		}
		return nil, io.ErrUnexpectedEOF
	})}
	if reached, retry := deliverActivity(client, &d); !reached && retry.IsZero() {
		t.Error("outdated failure would abandon the entire server")
	}
	var stored model.FediverseDelivery
	if err := site.db.Take(&stored, "id=?", d.ID).Error; err != nil || stored.Failed || stored.Attempts != 0 {
		t.Fatalf("lost retry: %+v %v", stored, err)
	}
}
func TestPostgresDeliveryFanoutAndOrigin(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	var inboxes []string
	for i := range 6000 {
		inboxes = append(inboxes, fmt.Sprintf("https://example.org/users/%d/inbox", i))
	}
	inboxes = append(inboxes, "http://example.org/inbox")
	if err := enqueueDelivery(s.reader.ID, inboxes, map[string]any{"id": newActivityID(s.reader.ID), "type": "Create", "object": map[string]any{"id": "https://example.test/post", "type": "Note"}}); err != nil {
		t.Errorf("bulk enqueue: %v", err)
	} else {
		var n int64
		if err := s.db.Model(&model.FediverseDelivery{}).Count(&n).Error; err != nil || n != int64(len(inboxes)) {
			t.Errorf("%d %v", n, err)
		}
	}
	row := model.FediverseDelivery{AccountID: s.reader.ID, Inbox: "http://example.org/alternate", Payload: "{}", Activity: "Create Note", NextAttemptAt: time.Now()}
	if err := s.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	putOffServer("example.org", &model.FediverseDelivery{ID: s.author.ID, Inbox: "https://example.org/down"}, time.Now(), time.Time{})
	if err := s.db.Take(&row).Error; err != nil || row.Failed || row.NextAttemptAt.After(time.Now()) {
		t.Errorf("different origin affected: %t %v", row.Failed, err)
	}
}
