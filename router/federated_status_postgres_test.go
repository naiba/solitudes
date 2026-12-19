//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresLimitedStatusAudience(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	initializeTestEmojis(t)
	f := newFakeFediverseServer(t)
	actor := model.RemoteActor{ID: f.actorID(), KeyID: f.keyID(), PublicKeyPEM: f.publicPEM, FetchedAt: time.Now(), Inbox: f.actorID() + "/inbox", SharedInbox: f.server.URL + "/inbox"}
	follower := model.FediverseFollower{ActorID: actor.ID, AccountID: s.author.ID, Inbox: actor.Inbox, SharedInbox: actor.SharedInbox, FollowID: actor.ID + "/follow"}
	if err := s.db.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"action": {"publish_status"}, "body": {"restricted <script> :blobhaj_heart:"}, "cw": {"hidden"}, "audience": {"followers"}, "choices": {"A\nB"}, "poll_duration": {"5"}, "poll_unit": {"minutes"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatalf("publish followers-only poll: %d", code)
	}
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "activity='Create Question'").Error; err != nil {
		t.Fatal(err)
	}
	var create activitypub.Object
	if err := json.Unmarshal([]byte(d.Payload), &create); err != nil {
		t.Fatal(err)
	}
	obj := create.Embedded("object")
	if d.Inbox != actor.Inbox || obj.IsPublic() || create.IsPublic() || obj.String("summary") != "hidden" || obj["sensitive"] != true || strings.Contains(obj.String("content"), "<script>") || !strings.Contains(emojiTags(obj), ":blobhaj_heart:") || obj["oneOf"] == nil || obj["endTime"] == nil {
		t.Fatalf("wrong poll or audience %s %s", d.Inbox, d.Payload)
	}
	published, err := time.Parse(time.RFC3339Nano, obj.String("published"))
	end, endErr := time.Parse(time.RFC3339Nano, obj.String("endTime"))
	if err != nil || endErr != nil || end.Sub(published) != 5*time.Minute {
		t.Fatalf("shortest federated poll runs from %v to %v", published, end)
	}
	id := obj.String("id")
	path := strings.TrimPrefix(id, publicBaseURL())
	read := func(want int) string {
		t.Helper()
		r := httptest.NewRequest("GET", id, nil)
		if err := activitypub.Sign(r, nil, f.keyID(), f.privatePEM); err != nil {
			t.Fatal(err)
		}
		status, b := s.do(t, r)
		if status != want {
			t.Fatalf("signed read %d want %d: %s", status, want, b)
		}
		return string(b)
	}
	if code, b, _ := s.get(t, path, ""); code != 404 || strings.Contains(string(b), "restricted") {
		t.Fatalf("anonymous poll %d", code)
	}
	read(200)
	vote := activitypub.Object{"type": "Create", "actor": actor.ID, "id": actor.ID + "/vote", "object": map[string]any{"id": actor.ID + "/answer", "attributedTo": actor.ID, "type": "Note", "inReplyTo": id, "name": "B", "to": []string{actorID(s.author.ID)}}}
	for range 2 {
		if err := handleActivity(t.Context(), vote, &actor, &s.author); err != nil {
			t.Fatal(err)
		}
	}
	if b := read(200); !strings.Contains(b, `"votersCount":1`) {
		t.Errorf("vote not counted exactly once %s", b)
	}
	if err := s.db.Model(&follower).Update("follow_id", actor.ID+"/again").Error; err != nil {
		t.Fatal(err)
	}
	read(404)
	blocks, err := loadFediverseBlockList()
	if err != nil {
		t.Fatal(err)
	}
	refusals, err := blocks.deliveryRefusals()
	if err != nil {
		t.Fatal(err)
	}
	if refused, err := refusals.refuses(&d); err != nil || !refused {
		t.Fatalf("new follow inherited old delivery: %t %v", refused, err)
	}
	withdraw := url.Values{"action": {"withdraw_status"}, "id": {strings.TrimPrefix(path, "/ap/statuses/")}}
	if code, _, _ := s.page(t, "POST", libraryPath, "reader-session", withdraw); code != 404 {
		t.Errorf("other author withdrawal %d", code)
	}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", withdraw); code != 303 {
		t.Errorf("withdrawal %d", code)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows, "object_id=?", id).Error; err != nil || len(rows) != 1 || !strings.HasPrefix(rows[0].Activity, "Delete") || strings.Contains(rows[0].Payload, "restricted") {
		t.Fatalf("withdrawal retained a stale body: %v %+v", err, rows)
	}
	if ok, err := publishedNow(id); err != nil || ok {
		t.Fatalf("still deliverable %v %v", ok, err)
	}
}

// These publications have no followers. A rejected command must not
// consume quota, create a draft or schedule any work.
func checkUnlistedPublications(t *testing.T, s *followingTestSite, want int64) {
	t.Helper()
	for _, tc := range []struct {
		model any
		count int64
	}{
		{&model.FederatedStatus{}, want}, {&model.OutgoingCharge{}, want},
		{&model.StatusRecipient{}, 0}, {&model.FediverseDelivery{}, 0},
	} {
		var count int64
		if err := s.db.Model(tc.model).Count(&count).Error; err != nil || count != tc.count {
			t.Errorf("%T rows: got %d want %d: %v", tc.model, count, tc.count, err)
		}
	}
}

func TestPostgresUnlistedStatus(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	post := func(form url.Values) int {
		code, _, _ := s.page(t, "POST", libraryPath, "author-session", form)
		return code
	}
	// Keep the form's valid defaults so a duplicate option fails on its
	// name, independently of the duration checks.
	form := url.Values{"action": {"publish_status"}, "body": {"by direct URL only"}, "audience": {"unlisted"}, "poll_unit": {"hours"}, "poll_duration": {"24"}}
	if code := post(form); code != 303 {
		t.Fatalf("unlisted publication %d", code)
	}
	code, body, _ := s.page(t, "GET", libraryPath, "author-session", nil)
	_, tail, found := strings.Cut(body, "/ap/statuses/")
	if code != 200 || !found {
		t.Fatal("missing unlisted URL")
	}
	id, _, _ := strings.Cut(tail, `"`)
	status, payload, _ := s.get(t, "/ap/statuses/"+id, "")
	var obj activitypub.Object
	if status != 200 || json.Unmarshal(payload, &obj) != nil || obj.Type() != "Note" || audienceOf(obj, &model.RemoteActor{}) != model.AudienceUnlisted || !strings.Contains(obj.String("content"), "by direct URL only") {
		t.Fatalf("bad unlisted object %d %s", status, payload)
	}
	if code := post(url.Values{"action": {"close_poll"}, "id": {id}}); code != 409 {
		t.Fatalf("ordinary posts cannot be closed as polls: %d", code)
	}
	for key, v := range map[string]string{"body": "", "audience": "any", "choices": "same\nsame", "icon": "https://external.test/track.png", "quote": "not-a-post"} {
		form.Set(key, v)
		if code := post(form); code != 400 {
			t.Errorf("%s accepted %d", key, code)
		}
		form.Del(key)
		form.Set("body", "text")
		form.Set("audience", "unlisted")
	}
	checkUnlistedPublications(t, s, 1)
	if code, after, _ := s.get(t, "/ap/statuses/"+id, ""); code != 200 || string(after) != string(payload) {
		t.Fatal("rejected commands changed the original Note")
	}
}

func TestPostgresQuoteApproval(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	actor, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	note := f.note("bob", "original", "public text", true)
	note["cc"] = []string{actorID(s.author.ID)}
	if err := storePublicMentions(note, actor); err != nil {
		t.Fatal(err)
	}
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	follower := model.FediverseFollower{ActorID: actor.ID, AccountID: s.author.ID, Inbox: actor.Inbox, FollowID: actor.ID + "/follow"}
	if err := s.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"action": {"publish_status"}, "body": {"my opinion"}, "audience": {"unlisted"}, "quote": {post.ID}}
	if code, _, _ := s.page(t, "POST", libraryPath, "reader-session", form); code != 404 {
		t.Fatalf("unrelated account quote %d", code)
	}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatalf("quote request %d", code)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Activity != "QuoteRequest" || rows[0].Inbox != actor.Inbox {
		t.Fatalf("premature publication: %v %+v", err, rows)
	}
	var request activitypub.Object
	if json.Unmarshal([]byte(rows[0].Payload), &request) != nil || request.Embedded("instrument").String("quote") != post.ObjectID {
		t.Fatal("missing quote instrument")
	}
	id := rows[0].ObjectID
	get := func(want int) string {
		t.Helper()
		code, b, _ := s.get(t, strings.TrimPrefix(id, publicBaseURL()), "")
		if code != want {
			t.Fatalf("quote GET %d want %d", code, want)
		}
		return string(b)
	}
	get(404)
	stampID := f.server.URL + "/notes/stamp"
	stamp := map[string]any{"id": stampID, "type": "QuoteAuthorization", "attributedTo": actor.ID, "interactingObject": id, "interactionTarget": post.ObjectID}
	f.mu.Lock()
	f.notes[stampID] = stamp
	f.mu.Unlock()
	answer := activitypub.Object{"id": actor.ID + "/accept", "type": "Accept", "actor": actor.ID, "object": request, "result": stampID}
	impersonator := model.RemoteActor{ID: f.actor("carol")}
	if err := handleActivity(t.Context(), answer, &impersonator, &s.author); err != nil {
		t.Fatal(err)
	}
	get(404)
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Activity != "QuoteRequest" || rows[0].ObjectID != id || rows[0].Inbox != actor.Inbox {
		t.Fatalf("wrong signer changed pending quote: %v %+v", err, rows)
	}
	if err := handleActivity(t.Context(), answer, actor, &s.author); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(get(200), stampID) {
		t.Fatal("missing approval stamp")
	}
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Activity != "Create Note" || !strings.Contains(rows[0].Payload, stampID) {
		t.Fatalf("approved quote delivery: %v %+v", err, rows)
	}
	if err := handleActivity(t.Context(), activitypub.Object{"type": "Delete", "actor": actor.ID, "object": stampID}, actor, &s.author); err != nil {
		t.Fatal(err)
	}
	get(404)
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Activity != "Delete Tombstone" {
		t.Fatalf("revoked stamp left quote queued: %v %+v", err, rows)
	}
}

func TestPostgresOpenEndedStatusPoll(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	post := func(token string, form url.Values) int {
		code, _, _ := s.page(t, "POST", libraryPath, token, form)
		return code
	}
	for _, invalid := range []url.Values{
		{"choices": {"A\nB"}, "poll_unit": {"minutes"}, "poll_duration": {"4"}},
		{"choices": {"A\n" + strings.Repeat("👩🏽‍💻", 51)}, "poll_unit": {"unlimited"}},
	} {
		invalid.Set("action", "publish_status")
		invalid.Set("body", "Which trail?")
		invalid.Set("audience", "unlisted")
		if code := post("author-session", invalid); code != 400 {
			t.Fatalf("invalid poll returned %d", code)
		}
	}
	checkUnlistedPublications(t, s, 0)
	form := url.Values{"action": {"publish_status"}, "body": {"Which trail?"}, "audience": {"unlisted"}, "choices": {numberedPollChoices(5)}, "poll_unit": {"unlimited"}}
	if code := post("author-session", form); code != 303 {
		t.Fatalf("publish five choices without a deadline: %d", code)
	}
	var status model.FederatedStatus
	if err := s.db.Take(&status).Error; err != nil || !status.Open() || status.EndsAt != nil || len(status.Choices) != 5 {
		t.Fatalf("unexpected status: %+v %v", status, err)
	}
	get := func() activitypub.Object {
		code, data, _ := s.get(t, "/ap/statuses/"+status.ID, "")
		var obj activitypub.Object
		if code != 200 || json.Unmarshal(data, &obj) != nil || obj.Type() != "Question" || obj["oneOf"] == nil {
			t.Fatalf("wrong status %d: %s", code, data)
		}
		return obj
	}
	if obj := get(); obj["closed"] != nil || obj["endTime"] != nil {
		t.Fatalf("unexpected deadline: %v", obj)
	}
	form.Set("quote", s.post.ID)
	if code := post("author-session", form); code != 400 {
		t.Fatalf("quote combined with an unlimited poll: %d", code)
	}
	closeForm := url.Values{"action": {"close_poll"}, "id": {status.ID}}
	if code := post("reader-session", closeForm); code != 404 {
		t.Fatalf("non-owner close: %d", code)
	}
	checkUnlistedPublications(t, s, 1)
	if obj := get(); obj["closed"] != nil || obj["endTime"] != nil || obj["votersCount"] != float64(0) {
		t.Fatalf("unauthorized closure changed poll: %v", obj)
	}
	if code := post("author-session", closeForm); code != 303 {
		t.Fatalf("owner close: %d", code)
	}
	obj := get()
	if obj.String("closed") == "" || obj["closed"] != obj["endTime"] {
		t.Fatalf("missing closure: %v", obj)
	}
	if code := post("author-session", closeForm); code != 409 {
		t.Fatalf("changing a recorded deadline: %d", code)
	}
	if after := get(); after["closed"] != obj["closed"] || after["updated"] != obj["updated"] {
		t.Fatal("repeated close moved the deadline or revision")
	}
	checkUnlistedPublications(t, s, 1)
}

func TestPostgresStatusPollPrivateBallots(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFakeFediverseServer(t)
	form := url.Values{"action": {"publish_status"}, "body": {"Pick a drink"}, "choices": {"Tea\nCoffee"}, "poll_unit": {"unlimited"}, "audience": {"unlisted"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatal(code)
	}
	var p model.FederatedStatus
	if err := s.db.Take(&p).Error; err != nil {
		t.Fatal(err)
	}
	owner := actorID(s.author.ID)
	other := actorID(s.reader.ID)
	for _, tc := range []struct{ name, outer, copyTo string }{
		{"public-create", activitypub.PublicAudience, ""},
		{"another-inbox", other, ""},
		{"blind-copy", owner, other},
	} {
		// A prior vote by this actor would mask missing audience checks.
		actor := model.RemoteActor{ID: f.actorID() + "/" + tc.name}
		note := activitypub.Object{"type": "Note", "id": actor.ID + "/vote", "attributedTo": actor.ID, "inReplyTo": statusObjectID(p.ID), "name": "Tea", "to": []string{owner}}
		if tc.copyTo != "" {
			note["bcc"] = tc.copyTo
		}
		create := activitypub.Object{"id": note.String("id") + "/create", "type": "Create", "actor": actor.ID, "to": tc.outer, "object": note}
		if err := handleActivity(t.Context(), create, &actor, &s.author); err != nil {
			t.Fatal(err)
		}
		var stored model.FederatedStatus
		if err := s.db.Take(&stored, "id=?", p.ID).Error; err != nil || stored.Voters != 0 || stored.Counts[0] != 0 || !stored.UpdatedAt.Equal(p.UpdatedAt) {
			t.Errorf("%s changed the poll: %+v %v", tc.name, stored.Poll, err)
		}
	}
	for _, table := range []any{&model.PollVote{}, &model.RemotePost{}, &model.FediverseDelivery{}, &model.RemoteObjectRevocation{}} {
		var n int64
		if err := s.db.Model(table).Count(&n).Error; err != nil || n != 0 {
			t.Errorf("rejected votes left %d %T rows: %v", n, table, err)
		}
	}
}

func TestPostgresStatusPollTallyDelivery(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFakeFediverseServer(t)
	actor, err := remoteActor(t.Context(), f.actorID(), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: actor.ID, FollowID: actor.ID + "/follow", Inbox: actor.Inbox}).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"action": {"publish_status"}, "body": {"Which drinks?"}, "audience": {"followers"}, "choices": {"Tea\nCoffee"}, "multiple": {"1"}, "poll_unit": {"unlimited"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatal(code)
	}
	var p model.FederatedStatus
	if err := s.db.Take(&p).Error; err != nil {
		t.Fatal(err)
	}
	id := statusObjectID(p.ID)
	vote := func(name string) {
		t.Helper()
		note := activitypub.Object{"type": "Note", "id": actor.ID + "/" + name, "attributedTo": actor.ID, "name": name, "inReplyTo": id, "to": actorID(s.author.ID)}
		if err := handleActivity(t.Context(), activitypub.Object{"type": "Create", "actor": actor.ID, "id": note.String("id") + "/create", "object": note}, actor, &s.author); err != nil {
			t.Fatal(err)
		}
	}
	vote("Tea")
	var pending model.FediverseDelivery
	if err := s.db.Take(&pending, "object_id=? AND activity='Update Question'", id).Error; err != nil {
		t.Fatal(err)
	}
	retry := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	if err := s.db.Model(&pending).Updates(map[string]any{"attempts": 3, "next_attempt_at": retry, "last_status": 503}).Error; err != nil {
		t.Fatal(err)
	}
	var create model.FediverseDelivery
	if err := s.db.Take(&create, "object_id=? AND activity='Create Question'", id).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&create).Updates(map[string]any{"failed": true, "attempts": 7, "last_status": 502}).Error; err != nil {
		t.Fatal(err)
	}
	vote("Coffee")
	checkTally := func(a activitypub.Object, closed bool) {
		t.Helper()
		obj := a.Embedded("object")
		poll := decodePoll(encodePoll(obj))
		if a.IsPublic() || obj.IsPublic() || obj.String("id") != id || obj["votersCount"] != float64(1) ||
			poll == nil || !poll.Multiple || poll.Closed != closed || obj["closed"] != obj["endTime"] || len(poll.Options) != 2 {
			t.Fatalf("incorrect private tally: %v", a)
		}
		for i, name := range []string{"Tea", "Coffee"} {
			if opt := poll.Options[i]; opt.Name != name || opt.Votes == nil || *opt.Votes != 1 {
				t.Fatalf("expected one vote for %s, got %v", name, obj)
			}
		}
	}
	check := func(closed bool) model.FediverseDelivery {
		t.Helper()
		var rows []model.FediverseDelivery
		if err := s.db.Find(&rows, "object_id=? AND activity='Update Question'", id).Error; err != nil || len(rows) != 1 {
			t.Fatalf("want one outstanding tally, got %d: %v", len(rows), err)
		}
		row := rows[0]
		if row.ID != pending.ID || row.Failed || row.Attempts != 3 || !row.NextAttemptAt.Equal(retry) || row.LastStatus != 503 {
			t.Errorf("replaced retry state on tally (closed=%v): attempts=%d status=%d retry=%s", closed, row.Attempts, row.LastStatus, row.NextAttemptAt)
		}
		var a activitypub.Object
		if err := json.Unmarshal([]byte(row.Payload), &a); err != nil {
			t.Fatal(err)
		}
		if row.Inbox != actor.Inbox || len(row.NamedRecipients) != 1 || row.NamedRecipients[0] != actor.ID || a.Type() != "Update" {
			t.Fatalf("wrong tally destination: %+v", row)
		}
		checkTally(a, closed)
		return row
	}
	check(false)
	deliverDueActivities()
	if got := f.deliveries(); len(got) != 0 {
		t.Fatalf("new ballot retried failed delivery: %v", got)
	}
	s.app.Post("/admin/fediverse/deliveries/{id}/retry", retryDeliveries)
	if code, _ := s.do(t, adminForm("POST", "/admin/fediverse/deliveries/"+create.ID+"/retry", nil)); code != 204 {
		t.Fatalf("manual retry: %d", code)
	}
	deliverDueActivities()
	if got := f.deliveries(); len(got) != 1 || got[0].Type() != "Create" {
		t.Fatalf("retry deadline bypassed: %v", got)
	} else {
		checkTally(got[0], false)
	}
	retry = time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	if err := s.db.Model(&pending).Update("next_attempt_at", retry).Error; err != nil {
		t.Fatal(err)
	}
	// Close while the previous tally is in flight. Its successful response
	// must acknowledge only the revision actually sent to the inbox.
	sending := check(false)
	sent := false
	client := &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
		var a activitypub.Object
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil || r.URL.String() != actor.Inbox || a.Type() != "Update" || a.Embedded("object")["closed"] != nil {
			t.Fatalf("unexpected in-flight delivery: %v %v", a, err)
		}
		sent = true
		if code, _, _ := s.page(t, "POST", libraryPath, "author-session", url.Values{"action": {"close_poll"}, "id": {p.ID}}); code != 303 {
			t.Fatal(code)
		}
		return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Header: make(http.Header)}, nil
	})}
	if reached, next := deliverActivity(client, &sending); !sent || !reached || !next.IsZero() {
		t.Fatalf("unexpected outcome: sent=%t reached=%t next=%s", sent, reached, next)
	}
	check(true)
	deliverDueActivities()
	if got := f.deliveries(); len(got) != 2 || got[1].Type() != "Update" || got[1].Embedded("object").String("closed") == "" {
		t.Fatalf("expected final tally after retry: %v", got)
	} else {
		checkTally(got[1], true)
	}
	if rows := queuedPayloads(t, s.db, "Update", id); len(rows) != 0 {
		t.Fatal("acknowledged tally still queued")
	}
}
