//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresForwardPublicReplyOnce(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	bob, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	follower := model.FediverseFollower{AccountID: s.author.ID, ActorID: bob.ID, Inbox: bob.Inbox, FollowID: bob.ID + "/follow"}
	if err := s.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	dest := actorID(s.author.ID) + "/followers"
	note := f.note("carol", "reply", "approved", true)
	note["inReplyTo"] = articleObjectIDOf(&s.post)
	a := map[string]any{"actor": f.actor("carol"), "id": f.server.URL + "/notes/reply/activity", "type": "Create", "cc": []string{dest}, "to": []string{activitypub.PublicAudience}, "object": note}
	sendToAuthorInbox(t, s, f, "carol", a)
	sendToAuthorInbox(t, s, f, "carol", a)
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 {
		t.Fatalf("one forwarded delivery, got %v %+v", err, rows)
	}
	var sent activitypub.Object
	d := rows[0]
	if json.Unmarshal([]byte(d.Payload), &sent) != nil || d.Inbox != bob.Inbox || sent["actor"] != f.actor("carol") || sent["id"] != a["id"] || sent.Embedded("object")["content"] != "approved" {
		t.Fatalf("lost original identity or audience: %+v", d)
	}
	blocks, err := loadFediverseBlockList()
	if err != nil {
		t.Fatal(err)
	}
	checks, err := blocks.deliveryRefusals()
	if err != nil {
		t.Fatal(err)
	}
	if refused, err := checks.refuses(&d); err != nil || refused {
		t.Fatalf("eligible reply refused %v %v", refused, err)
	}
	if err := s.db.Model(&model.Comment{}).Where("remote_id=?", note["id"]).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if refused, err := checks.refuses(&d); err != nil || !refused {
		t.Fatalf("held reply remains eligible %v %v", refused, err)
	}
}

func TestPostgresVerifyForwardedActivityAtOrigin(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	origin := newFollowableServer(t)
	relay, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FollowedSource{AccountID: s.author.ID, Kind: "fediverse", Target: relay.ID, State: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	note := origin.note("carol", "forwarded", "from origin", true)
	note["inReplyTo"] = f.server.URL + "/notes/thread"
	id := origin.server.URL + "/notes/forwarded/activity"
	activity := map[string]any{"type": "Create", "id": id, "actor": origin.actor("carol"), "to": []string{activitypub.PublicAudience}, "cc": []string{relay.ID + "/followers"}, "object": note}
	origin.mu.Lock()
	origin.notes[id] = activity
	origin.mu.Unlock()
	if code, _ := s.do(t, f.signed(t, "bob", "/inbox", activity)); code != 202 {
		t.Fatalf("verified forwarding failed %d", code)
	}
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil || post.AuthorID != origin.actor("carol") || post.Content != "from origin" {
		t.Fatalf("missing original post %v %+v", err, post)
	}
	forged := origin.note("carol", "forged", "forgery", true)
	forged["inReplyTo"] = note["inReplyTo"]
	fake := map[string]any{"type": "Create", "id": id, "actor": activity["actor"], "to": activity["to"], "cc": activity["cc"], "object": forged}
	if code, _ := s.do(t, f.signed(t, "bob", "/inbox", fake)); code != 401 {
		t.Fatalf("forged body accepted %d", code)
	}
}

func TestPostgresRemotePollAndEmoji(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	actor, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	note := f.note("bob", "poll", "<p>pick :cat: <code>:cat:</code></p>", true)
	note["cc"] = []string{actorID(s.author.ID)}
	note["tag"] = []any{map[string]any{"type": "Emoji", "name": ":cat:", "icon": map[string]any{"type": "Image", "url": f.server.URL + "/cat.png"}}}
	note["type"] = "Question"
	note["anyOf"] = []any{map[string]any{"type": "Note", "name": "Tea"}, map[string]any{"type": "Note", "name": "Coffee"}}
	note["endTime"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if err := storePublicMentions(note, actor); err != nil {
		t.Fatal(err)
	}
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	path := "/following/posts/" + p.ID
	code, page, _ := s.page(t, "GET", path, "author-session", nil)
	if code != 200 || !strings.Contains(page, "Coffee") || !strings.Contains(page, `name="choice"`) {
		t.Errorf("missing remote options on post %d", code)
	}
	if !strings.Contains(page, `alt=":cat:"`) || !strings.Contains(page, "/r/img?") || strings.Contains(page, f.server.URL+"/cat.png") || strings.Count(page, `alt=":cat:"`) != 1 {
		t.Error("expected one scoped, proxied emoji outside code")
	}
	// A discussion can outlive its cached actor. Rediscover the inbox
	// only after checking this member may still read the poll.
	if err := s.db.Delete(&model.RemoteActor{}, "id=?", actor.ID).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"action": {"vote"}, "id": {p.ID}, "choice": {"Tea", "Coffee"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "reader-session", form); code != 404 {
		t.Errorf("unrelated voter %d", code)
	}
	var count int64
	if err := s.db.Model(&model.RemoteActor{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("unrelated voter triggered actor lookup")
	}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatalf("multi vote %d", code)
	}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 409 {
		t.Errorf("repeated vote %d", code)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 2 {
		t.Fatalf("expected one Note per choice %v %+v", err, rows)
	}
	choices := map[string]bool{}
	for _, r := range rows {
		var sent activitypub.Object
		if json.Unmarshal([]byte(r.Payload), &sent) != nil || sent.IsPublic() || sent.Embedded("object").String("inReplyTo") != p.ObjectID || r.Inbox != actor.Inbox || sent.Embedded("object").String("name") == "" {
			t.Fatalf("bad ballot %+v", r)
		}
		note := sent.Embedded("object")
		if sent.Type() != "Create" || note.Type() != "Note" || note.IsPublic() || sent.String("actor") != actorID(s.author.ID) || note.String("attributedTo") != actorID(s.author.ID) || !slices.Equal(localAddresses(note), []string{actor.ID}) || !slices.Equal(localAddresses(sent), []string{actor.ID}) || r.Activity != "Vote" || r.ObjectID != p.ObjectID {
			t.Fatalf("vote did not go privately to the poll author: %s", r.Payload)
		}
		choices[note.String("name")] = true
	}
	if !choices["Tea"] || !choices["Coffee"] {
		t.Fatalf("missing choice in %v", choices)
	}
	var charges []model.OutgoingCharge
	if err := s.db.Find(&charges).Error; err != nil || len(charges) != 1 || charges[0].AccountID != s.author.ID || charges[0].Units != 2 {
		t.Fatalf("duplicate or incorrect ballot charge: %+v %v", charges, err)
	}
}

func TestPostgresMultipleChoiceVoters(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	form := url.Values{"action": {"publish_status"}, "body": {"poll"}, "choices": {"Tea\nCoffee"}, "poll_duration": {"1"}, "poll_unit": {"hours"}, "multiple": {"1"}, "audience": {"unlisted"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatal(code)
	}
	var p model.FederatedStatus
	if err := s.db.Take(&p).Error; err != nil {
		t.Fatal(err)
	}
	wrong := f.note("bob", "wrong-recipient", "", false)
	wrong["to"], wrong["name"], wrong["inReplyTo"] = []string{actorID(s.author.ID)}, "Tea", statusObjectID(p.ID)
	s.inbox(t, f, "bob", map[string]any{"type": "Create", "id": f.actor("bob") + "/wrong", "actor": f.actor("bob"), "object": wrong})
	withdrawn := f.note("bob", "withdrawn-vote", "", false)
	withdrawn["to"], withdrawn["name"], withdrawn["inReplyTo"] = []string{actorID(s.author.ID)}, "Tea", statusObjectID(p.ID)
	if err := revokeRemoteCreate(s.db, f.actor("bob"), withdrawn["id"].(string)); err != nil {
		t.Fatal(err)
	}
	sendToAuthorInbox(t, s, f, "bob", map[string]any{"type": "Create", "id": f.actor("bob") + "/withdrawn", "actor": f.actor("bob"), "object": withdrawn})
	var ballots int64
	if err := s.db.Model(&model.PollVote{}).Count(&ballots).Error; err != nil || ballots != 0 {
		t.Fatalf("misdirected or previously withdrawn vote counted: %d %v", ballots, err)
	}
	for i, name := range []string{"Tea", "Coffee", "Tea"} {
		v := f.note("bob", []string{"tea", "coffee", "again"}[i], "", false)
		v["to"] = []string{actorID(s.author.ID)}
		v["name"] = name
		v["inReplyTo"] = statusObjectID(p.ID)
		sendToAuthorInbox(t, s, f, "bob", map[string]any{"type": "Create", "id": v["id"].(string) + "/vote", "actor": f.actor("bob"), "object": v})
	}
	code, body, _ := s.get(t, "/ap/statuses/"+p.ID, "")
	var obj activitypub.Object
	if code != 200 || json.Unmarshal(body, &obj) != nil || obj["anyOf"] == nil || obj["oneOf"] != nil || obj["votersCount"] != float64(1) || strings.Count(string(body), `"totalItems":1`) != 2 {
		t.Fatalf("one person, two choices: %s", body)
	}
}

func TestPostgresIncomingQuoteLifecycle(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	note := f.note("bob", "quote", "quoted", true)
	target := articleObjectIDOf(&s.post)
	note["quote"] = target
	request := map[string]any{"actor": f.actor("bob"), "type": "QuoteRequest", "object": target, "id": f.actor("bob") + "/request", "instrument": note, "to": []string{actorID(s.author.ID)}}
	sendToAuthorInbox(t, s, f, "bob", request)
	sendToAuthorInbox(t, s, f, "bob", request)
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 {
		t.Fatalf("one approval expected %v %+v", err, rows)
	}
	var answer activitypub.Object
	if json.Unmarshal([]byte(rows[0].Payload), &answer) != nil || answer.Type() != "Accept" || activitypub.ID(answer["object"]) != request["id"] {
		t.Fatalf("missing acceptance: %+v", rows)
	}
	stamp := activitypub.ID(answer["result"])
	path := strings.TrimPrefix(stamp, publicBaseURL())
	code, b, _ := s.get(t, path, "")
	var doc activitypub.Object
	if code != 200 || json.Unmarshal(b, &doc) != nil || doc["interactingObject"] != note["id"] || doc["interactionTarget"] != target || doc["attributedTo"] != actorID(s.author.ID) || strings.Contains(string(b), "quoted") {
		t.Fatalf("bad authorization %d %s", code, b)
	}
	work, err := articleChangeWork(s.post, &model.Article{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Transaction(work.storeIn); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.get(t, path, ""); code != 404 {
		t.Fatalf("withdrawn approval %d", code)
	}
	if err := s.db.Model(&s.post).Update("visibility", "private").Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.get(t, path, ""); code != 404 {
		t.Fatalf("private article left stamp available %d", code)
	}
	if err := s.db.Model(&s.post).Updates(map[string]any{"visibility": "public", "federation_generation": 1}).Error; err != nil {
		t.Fatal(err)
	}
	sendToAuthorInbox(t, s, f, "bob", request)
	if code, _, _ := s.get(t, path, ""); code != 404 {
		t.Fatalf("republication restored approval %d", code)
	}
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 || !strings.Contains(rows[0].Payload, stamp) || !strings.HasPrefix(rows[0].Activity, "Delete") {
		t.Fatalf("revocation did not replace acceptance: %v %+v", err, rows)
	}
}

func sendToAuthorInbox(t *testing.T, s *followingTestSite, f *followableServer, user string, a map[string]any) {
	t.Helper()
	if code, b := s.do(t, f.signed(t, user, "/ap/users/"+s.author.ID+"/inbox", a)); code != 202 {
		t.Fatalf("author inbox %d %s", code, b)
	}
}

func TestPostgresQuotePermissions(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	act := func(session, action, id string, want int) {
		t.Helper()
		if got, _, _ := s.page(t, "POST", libraryPath, session, url.Values{"action": {action}, "id": {id}}); got != want {
			t.Fatalf("%s %s got %d", session, action, got)
		}
	}
	request := func(key, policy, state string) model.QuoteGrant {
		t.Helper()
		act("author-session", "quote_policy", policy, 303)
		target := articleObjectIDOf(&s.post)
		note := f.note("bob", key, "<p>Read &amp; quote</p>", true)
		note["quote"] = target
		a := map[string]any{"type": "QuoteRequest", "actor": f.actor("bob"), "object": target, "instrument": note, "id": f.actor("bob") + "/" + key}
		sendToAuthorInbox(t, s, f, "bob", a)
		var g model.QuoteGrant
		if err := s.db.Take(&g, "quote=?", note["id"]).Error; err != nil || g.State != state {
			t.Fatalf("policy %s: %v %+v", policy, err, g)
		}
		return g
	}
	g := request("manual", "manual", "pending")
	if code, page, _ := s.page(t, "GET", libraryPath, "author-session", nil); code != 200 || !strings.Contains(page, "Read &amp; quote") || !strings.Contains(page, `value="quote_approve"`) {
		t.Fatalf("missing pending request %d", code)
	}
	act("reader-session", "quote_approve", g.ID, 404)
	act("author-session", "quote_approve", g.ID, 303)
	path := "/ap/quote-authorizations/" + g.ID
	if code, _, _ := s.get(t, path, ""); code != 200 {
		t.Fatalf("manual grant %d", code)
	}
	act("author-session", "quote_revoke", g.ID, 303)
	if code, _, _ := s.get(t, path, ""); code != 404 {
		t.Fatalf("old grant %d", code)
	}
	act("author-session", "quote_approve", g.ID, 409)
	request("no", "none", "rejected")
	request("unfollowed", "followers", "rejected")
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: f.actor("bob"), Inbox: f.actor("bob") + "/inbox", FollowID: "current"}).Error; err != nil {
		t.Fatal(err)
	}
	request("followed", "followers", "approved")
	denied := request("refuse", "manual", "pending")
	act("author-session", "quote_reject", denied.ID, 303)
	if err := s.db.Take(&denied, "id=?", denied.ID).Error; err != nil || denied.State != "rejected" || denied.Excerpt != "" {
		t.Fatalf("rejection retained private text: %v %+v", err, denied)
	}
}

func TestPostgresForwardingAudience(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	bob, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	follower := model.FediverseFollower{AccountID: s.author.ID, ActorID: bob.ID, Inbox: bob.Inbox, FollowID: bob.ID + "/original"}
	if err := s.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	target := articleObjectIDOf(&s.post)
	dest := actorID(s.author.ID) + "/followers"
	for _, kind := range []string{"inner", "blind", "private", "wrong", "hidden", "empty"} {
		note := f.note("carol", kind, "a reply", kind != "private")
		note["inReplyTo"] = target
		a := map[string]any{"type": "Create", "actor": f.actor("carol"), "id": note["id"].(string) + "/create", "object": note, "to": activitypub.PublicAudience, "audience": dest}
		switch kind {
		case "inner":
			delete(a, "audience")
			note["cc"] = dest
		case "blind":
			a["bcc"] = f.actor("bob")
		case "wrong":
			a["audience"] = actorID(s.reader.ID) + "/followers"
		case "hidden":
			a["to"] = dest
		case "empty":
			if err := s.db.Model(&follower).Update("pending", true).Error; err != nil {
				t.Fatal(err)
			}
		}
		sendToAuthorInbox(t, s, f, "carol", a)
		if kind == "empty" || kind == "inner" {
			if err := s.db.Model(&follower).Update("pending", false).Error; err != nil {
				t.Fatal(err)
			}
			a["audience"] = dest
			sendToAuthorInbox(t, s, f, "carol", a)
		}
	}
	var n int64
	if err := s.db.Model(&model.FediverseDelivery{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("unauthorized deliveries %v %d", err, n)
	}
	reaction := map[string]any{"type": "Like", "actor": f.actor("carol"), "id": f.actor("carol") + "/like", "object": target, "to": activitypub.PublicAudience, "cc": dest}
	sendToAuthorInbox(t, s, f, "carol", reaction)
	if err := s.db.Model(&model.FediverseDelivery{}).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("public like %v %d", err, n)
	}
	if err := s.db.Model(&follower).Update("follow_id", bob.ID+"/new").Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if len(f.received("Like")) != 0 {
		t.Fatal("a replacement follow inherited an older delivery")
	}
	reaction["type"], reaction["id"] = "Announce", f.actor("carol")+"/announce"
	sendToAuthorInbox(t, s, f, "carol", reaction)
	deliverDueActivities()
	if sent := f.received("Announce"); len(sent) != 1 || sent[0]["actor"] != f.actor("carol") || sent[0]["id"] != reaction["id"] {
		t.Fatalf("forwarded activity %+v", sent)
	}
}

func TestPostgresForwardingOriginErrors(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	relay, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	source := model.FollowedSource{AccountID: s.author.ID, Kind: "fediverse", Target: relay.ID, State: "active"}
	if err := s.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			w.WriteHeader(410)
			return
		}
		w.WriteHeader(503)
	}))
	defer origin.Close()
	author := origin.URL + "/author"
	note := map[string]any{"id": origin.URL + "/post", "type": "Note", "attributedTo": author, "content": "never verified", "to": activitypub.PublicAudience, "inReplyTo": relay.ID + "/thread"}
	a := map[string]any{"actor": author, "id": origin.URL + "/busy", "type": "Create", "object": note, "to": activitypub.PublicAudience, "cc": relay.ID + "/followers"}
	for _, tc := range []struct {
		path string
		want int
	}{{"/busy", 503}, {"/gone", 401}} {
		a["id"] = origin.URL + tc.path
		resp, err := testRequest(s.app, f.signed(t, "bob", "/inbox", a))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want || (tc.want == 503) != (resp.Header.Get("Retry-After") != "") {
			t.Fatalf("%s got %d %v", tc.path, resp.StatusCode, resp.Header)
		}
	}
	if err := s.db.Model(&source).Update("state", "pending").Error; err != nil {
		t.Fatal(err)
	}
	a["id"] = origin.URL + "/busy"
	if code, _ := s.do(t, f.signed(t, "bob", "/inbox", a)); code != 401 {
		t.Fatalf("pending follow qualified %d", code)
	}
	var n int64
	if err := s.db.Model(&model.RemotePost{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("stored an unverified post %d %v", n, err)
	}
}

func TestPostgresRemotePollClosesBeforeDelivery(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	note := f.note("bob", "question", "Choose one", true)
	note["cc"] = []string{actorID(s.author.ID)}
	note["type"] = "Question"
	note["oneOf"] = []any{map[string]any{"type": "Note", "name": "Blue", "replies": map[string]any{"totalItems": 12345}}, map[string]any{"type": "Note", "name": "Red"}}
	a := map[string]any{"id": f.actor("bob") + "/create", "type": "Create", "actor": f.actor("bob"), "object": note}
	sendToAuthorInbox(t, s, f, "bob", a)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	path := "/following/posts/" + p.ID
	if code, page, _ := s.page(t, "GET", path, "author-session", nil); code != 200 || !strings.Contains(page, `type="radio"`) || strings.Contains(page, "12345") {
		t.Fatalf("single poll unavailable or leaked early tally %d", code)
	}
	for _, vals := range [][]string{{"Blue", "Red"}, {"Blue", "Blue"}, {"Other"}} {
		if code, _, _ := s.page(t, "POST", libraryPath, "author-session", url.Values{"id": {p.ID}, "action": {"vote"}, "choice": vals}); code != 409 {
			t.Fatalf("invalid vote %q %d", vals, code)
		}
	}
	form := url.Values{"id": {p.ID}, "action": {"vote"}, "choice": {"Blue"}}
	codes := make(chan int, 2)
	for range 2 {
		go func() { code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); codes <- code }()
	}
	first, second := <-codes, <-codes
	if first+second != 303+409 || first != 303 && second != 303 {
		t.Fatalf("concurrent votes %d %d", first, second)
	}
	if code, page, _ := s.page(t, "GET", path, "author-session", nil); code != 200 || strings.Contains(page, `name="choice"`) || !strings.Contains(page, "12345") {
		t.Fatalf("missing tally %d", code)
	}
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "activity='Vote'").Error; err != nil {
		t.Fatal(err)
	}
	blocks, err := loadFediverseBlockList()
	if err != nil {
		t.Fatal(err)
	}
	checks, err := blocks.deliveryRefusals()
	if err != nil {
		t.Fatal(err)
	}
	if refused, err := checks.refuses(&d); err != nil || refused {
		t.Fatalf("vote prematurely refused %v %v", refused, err)
	}
	note["updated"] = time.Now().UTC().Format(time.RFC3339Nano)
	note["closed"] = true
	a["type"], a["id"] = "Update", f.actor("bob")+"/update"
	sendToAuthorInbox(t, s, f, "bob", a)
	if refused, err := checks.refuses(&d); err != nil || !refused {
		t.Fatalf("closed poll kept outgoing vote %v %v", refused, err)
	}
	deliverDueActivities()
	if len(f.received("Create")) != 0 {
		t.Fatal("late ballot delivered")
	}
}

func TestPostgresBlockCleanupKeepsUnrelatedDecisions(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	bob, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: bob.ID, Inbox: bob.Inbox, FollowID: bob.ID + "/follow"}).Error; err != nil {
		t.Fatal(err)
	}
	quote := f.note("bob", "granted", "Please quote", true)
	quote["quote"] = articleObjectIDOf(&s.post)
	req := map[string]any{"type": "QuoteRequest", "id": bob.ID + "/ask", "actor": bob.ID, "object": quote["quote"], "instrument": quote}
	sendToAuthorInbox(t, s, f, "bob", req)
	sendToAuthorInbox(t, s, f, "carol", map[string]any{"type": "Like", "id": f.actor("carol") + "/like", "actor": f.actor("carol"), "object": quote["quote"], "to": activitypub.PublicAudience, "cc": actorID(s.author.ID) + "/followers"})
	var g model.QuoteGrant
	if err := s.db.Take(&g).Error; err != nil {
		t.Fatal(err)
	}
	path := "/ap/quote-authorizations/" + g.ID
	block := model.FediverseBlock{Kind: model.FediverseBlockActor, Target: "https://other.example/users/stranger"}
	if err := s.db.Create(&block).Error; err != nil {
		t.Fatal(err)
	}
	if err := applyFediverseBlock(&block); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := s.db.Model(&model.FediverseDelivery{}).Count(&n).Error; err != nil || n != 2 {
		t.Errorf("unrelated cleanup lost valid decisions: %v %d", err, n)
	}
	block = model.FediverseBlock{Kind: model.FediverseBlockActor, Target: blockActorKey(bob.ID)}
	if err := s.db.Create(&block).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.get(t, path, ""); code != 404 {
		t.Errorf("blocked quote authorization readable %d", code)
	}
	if err := applyFediverseBlock(&block); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Delete(&block).Error; err != nil {
		t.Fatal(err)
	}
	sendToAuthorInbox(t, s, f, "bob", req)
	if code, _, _ := s.get(t, path, ""); code != 404 {
		t.Error("unblocking restored approval")
	}
	if err := s.db.Model(&model.QuoteGrant{}).Where("state IN ('approved','pending')").Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("old grant survives block %d %v", n, err)
	}
}

func TestPostgresWithdrawPendingQuote(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	actor, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	note := f.note("bob", "quote-original", "quote this", true)
	note["interactionPolicy"] = map[string]any{"canQuote": map[string]any{"automaticApproval": []string{activitypub.PublicAudience}}}
	note["cc"] = []string{actorID(s.author.ID)}
	if err := storePublicMentions(note, actor); err != nil {
		t.Fatal(err)
	}
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	act := func(form url.Values) {
		t.Helper()
		if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
			t.Fatalf("%s: %d", form.Get("action"), code)
		}
	}
	act(url.Values{"action": {"publish_status"}, "body": {"my commentary"}, "quote": {p.ID}, "audience": {"unlisted"}})
	deliverDueActivities()
	sent := f.received("QuoteRequest")
	if len(sent) != 1 {
		t.Fatalf("missing request: %+v", sent)
	}
	id := activitypub.ID(sent[0]["instrument"])
	act(url.Values{"action": {"withdraw_status"}, "id": {strings.TrimPrefix(id, statusObjectID(""))}})
	deliverDueActivities()
	del := f.received("Delete")
	if len(del) != 1 || activitypub.ID(del[0]["object"]) != id || !addressesCollection(del[0], actor.ID) || strings.Contains(del[0].Embedded("object").String("content"), "my commentary") {
		t.Fatalf("remote approval queue never received a withdrawal: %+v", del)
	}
}

func TestPostgresBlockRetiresOutgoingQuote(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	actor, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	note := f.note("bob", "to-quote", "public", true)
	note["interactionPolicy"] = map[string]any{"canQuote": map[string]any{"automaticApproval": []string{activitypub.PublicAudience}}}
	note["cc"] = []string{actorID(s.author.ID)}
	if err := storePublicMentions(note, actor); err != nil {
		t.Fatal(err)
	}
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"action": {"publish_status"}, "body": {"a quote"}, "quote": {p.ID}, "audience": {"unlisted"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatal(code)
	}
	for _, action := range []string{"block", "unblock"} {
		if err := updateReaderList(s.db, &s.author, action, actor.ID); err != nil {
			t.Fatal(err)
		}
	}
	deliverDueActivities()
	if len(f.received("QuoteRequest")) != 0 {
		t.Error("unblock resubmitted a retired draft")
	}
	var n int64
	if err := s.db.Model(&model.FederatedStatus{}).Where("quote_author=? AND rejected AND quote_authorization='' AND body='a quote'", actor.ID).Count(&n).Error; err != nil || n != 1 {
		t.Errorf("missing independent post after block %v %d", err, n)
	}
}

func TestPostgresEmojiMarkupBoundaries(t *testing.T) {
	newFollowingTestSite(t, "indie")
	icon := func(name, src string) any {
		return map[string]any{"type": "Emoji", "name": name, "icon": map[string]any{"type": "Image", "url": src}}
	}
	tags := emojiTags(activitypub.Object{"tag": []any{icon(":cat:", "https://remote.example/cat.png"), icon(":unsafe:", "javascript:alert(1)"), icon(`:cat:" onclick="bad`, "https://remote.example/bad")}})
	if strings.Contains(tags, "unsafe") || strings.Contains(tags, "bad") {
		t.Fatalf("invalid tag persisted %s", tags)
	}
	const markup = `<a href="/:cat:">:cat:</a><pre>:cat:</pre><code>:cat:</code><span title=":cat:">:cat: :unsafe:</span>`
	rendered := string(emojiHTML(markup, tags))
	if !strings.Contains(rendered, `<a href="/:cat:">:cat:</a><pre>:cat:</pre><code>:cat:</code><span title=":cat:">`) || strings.Count(rendered, `alt=":cat:"`) != 1 || !strings.Contains(rendered, "/r/img?") || strings.Contains(rendered, "remote.example") {
		t.Fatalf("unsafe expansion %s", rendered)
	}
	escaped := string(emojiText("<script>"+strings.Repeat(":cat:", 105), tags))
	if strings.Contains(escaped, "<script>") || strings.Count(escaped, "<img ") != 100 {
		t.Fatal("unbounded or unescaped shortcode expansion")
	}
}
