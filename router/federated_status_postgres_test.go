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

	"github.com/google/uuid"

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
	code, body, _ := s.page(t, "GET", accountStatusesPath, "author-session", nil)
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
	note["interactionPolicy"] = map[string]any{"canQuote": map[string]any{"manualApproval": []string{activitypub.PublicAudience}}}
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
	if code, _, to := s.page(t, "POST", libraryPath, "author-session", form); code != 303 || to != "/account/statuses#statuses" {
		t.Fatalf("quote request %d returned to %q", code, to)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Order("activity desc").Find(&rows).Error; err != nil || len(rows) != 2 || rows[1].Activity != "Create Note" || !strings.Contains(rows[1].Payload, "my opinion") || rows[0].Activity != "QuoteRequest" || rows[0].Inbox != actor.Inbox {
		t.Fatalf("post and consent must be sent independently: %v %+v", err, rows)
	}
	var request activitypub.Object
	if json.Unmarshal([]byte(rows[0].Payload), &request) != nil || request.Embedded("instrument").String("quote") != post.ObjectID || !strings.Contains(request.Embedded("instrument").String("content"), "my opinion") {
		t.Fatal("the original author must receive the proposed text with the quote request")
	}
	id := rows[0].ObjectID
	readQuote := func() activitypub.Object {
		t.Helper()
		code, b, _ := s.get(t, strings.TrimPrefix(id, publicBaseURL()), "")
		var obj activitypub.Object
		if code != http.StatusOK || json.Unmarshal(b, &obj) != nil || obj.String("id") != id {
			t.Fatalf("quote GET %d: %s", code, b)
		}
		return obj
	}
	pending := readQuote()
	content := pending.String("content")
	if pending.String("quote") != post.ObjectID || pending["quoteAuthorization"] != nil || !strings.Contains(content, "my opinion") || strings.Contains(content, post.ObjectID) || strings.Contains(content, "public text") {
		t.Fatalf("unexpected pending quote: %v", pending)
	}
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
	if obj := readQuote(); obj.String("content") != content || obj.String("quote") != post.ObjectID || obj["quoteAuthorization"] != nil {
		t.Fatalf("wrong signer changed public quote: %v", obj)
	}
	if err := s.db.Order("activity desc").Find(&rows).Error; err != nil || len(rows) != 2 || rows[1].Activity != "Create Note" || !strings.Contains(rows[1].Payload, "my opinion") || rows[0].Activity != "QuoteRequest" || rows[0].ObjectID != id || rows[0].Inbox != actor.Inbox {
		t.Fatalf("wrong signer changed pending quote: %v %+v", err, rows)
	}
	if err := handleActivity(t.Context(), answer, actor, &s.author); err != nil {
		t.Fatal(err)
	}
	if obj := readQuote(); obj.String("content") != content || obj.String("quote") != post.ObjectID || obj.String("quoteAuthorization") != stampID {
		t.Fatalf("approval must only add authorization: %v", obj)
	}
	if err := s.db.Order("activity desc").Find(&rows).Error; err != nil || len(rows) != 2 || rows[0].Activity != "Update Note" || !strings.Contains(rows[0].Payload, stampID) {
		t.Fatalf("approval must update the existing post %v %+v", err, rows)
	}
	if err := handleActivity(t.Context(), activitypub.Object{"type": "Delete", "actor": actor.ID, "object": stampID}, actor, &s.author); err != nil {
		t.Fatal(err)
	}
	if err := handleActivity(t.Context(), answer, actor, &s.author); err != nil {
		t.Fatal(err)
	}
	if obj := readQuote(); obj.String("content") != content || obj.Embedded("quote").Type() != "Tombstone" || obj["quoteAuthorization"] != nil {
		t.Fatalf("revoked quote: %v", obj)
	}
	if err := s.db.Find(&rows).Error; err != nil || len(rows) == 0 {
		t.Fatal(err)
	}
	for _, d := range rows {
		if strings.Contains(d.Payload, stampID) || strings.Contains(d.Payload, post.ObjectID) || !strings.Contains(d.Payload, "my opinion") {
			t.Fatalf("stale quote after revocation %+v", d)
		}
	}
}

func TestPostgresPublicQuote(t *testing.T) {
	s, _ := editorSite(t)
	f := newFollowableServer(t)
	actor, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"action": {"publish_status"}, "body": {"independent commentary"}, "audience": {"public"}}
	for _, mode := range []string{"absent", "denied", "automatic"} {
		note := f.note("bob", mode, "original contents", true)
		note["cc"] = []string{actorID(s.author.ID)}
		if mode != "absent" {
			grant := actor.ID
			if mode == "automatic" {
				grant = activitypub.PublicAudience
			}
			note["interactionPolicy"] = map[string]any{"canQuote": map[string]any{"automaticApproval": []string{grant}}}
		}
		if err := storePublicMentions(note, actor); err != nil {
			t.Fatal(err)
		}
		var post model.RemotePost
		if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil {
			t.Fatal(err)
		}
		form.Set("quote", post.ID)
		code, _, to := s.page(t, "POST", libraryPath, "author-session", form)
		if mode != "automatic" {
			if code != 403 {
				t.Errorf("%s policy accepted or wrong status %d", mode, code)
			}
			continue
		}
		if code != 303 {
			t.Fatalf("post public quote: %d", code)
		}
		var article model.Article
		if err := s.db.Take(&article, "content=?", form.Get("body")).Error; err != nil || !article.IsShortPost() || !article.Public() || to != articlePathOf(&article) {
			t.Fatalf("not a public note %s %+v %v", to, article, err)
		}
		id := articleObjectIDOf(&article)
		var req model.FediverseDelivery
		if err := s.db.Take(&req, "activity='QuoteRequest' AND object_id=?", id).Error; err != nil || !strings.Contains(req.Payload, id+"/quote") {
			t.Fatalf("request for public note %v %+v", err, req)
		}
		deliverDueActivities()
		if len(f.received("QuoteRequest")) != 1 {
			t.Fatal("no request delivered")
		}
		// A quote request is not a timeline delivery. Even a non-follower
		// receives the post, without a synthetic mention in the body.
		creates := f.received("Create")
		if len(creates) != 1 || activitypub.ID(creates[0]["object"]) != id || !creates[0].IsPublic() || strings.Contains(creates[0].Embedded("object").String("content"), "mention") {
			t.Errorf("original author did not receive exactly one public post: %+v", creates)
		}
		if err := handleActivity(t.Context(), activitypub.Object{"type": "Reject", "actor": actor.ID, "object": id + "/quote"}, actor, &s.author); err != nil {
			t.Fatal(err)
		}
		code, data, _ := s.get(t, strings.TrimPrefix(id, publicBaseURL()), "application/activity+json")
		var declined activitypub.Object
		if code != 200 || json.Unmarshal(data, &declined) != nil || declined.Embedded("quote").Type() != "Tombstone" || !strings.Contains(string(data), form.Get("body")) || strings.Contains(string(data), post.ObjectID) {
			t.Fatalf("rejection must leave only the commentary %d %s", code, data)
		}
	}
}

func TestPostgresRemovingQuotedOriginalRetiresOnlyItsRequests(t *testing.T) {
	s, _ := editorSite(t)
	f := newFollowableServer(t)
	actor, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	var originals []model.RemotePost
	for _, audience := range []string{"public", "unlisted"} {
		note := f.note("bob", audience, "cited text", true)
		note["cc"] = []string{actorID(s.author.ID)}
		note["interactionPolicy"] = map[string]any{"canQuote": map[string]any{"manualApproval": []string{activitypub.PublicAudience}}}
		if err := storePublicMentions(note, actor); err != nil {
			t.Fatal(err)
		}
		var post model.RemotePost
		if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil {
			t.Fatal(err)
		}
		originals = append(originals, post)
		form := url.Values{"action": {"publish_status"}, "body": {audience + " opinion"}, "audience": {audience}, "quote": {post.ID}}
		if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
			t.Fatalf("publish %s quote: %d", audience, code)
		}
	}
	check := func(removed int) {
		t.Helper()
		var article model.Article
		var status model.FederatedStatus
		if err := s.db.Take(&article, "content=?", "public opinion").Error; err != nil {
			t.Fatal(err)
		}
		if err := s.db.Take(&status, "body=?", "unlisted opinion").Error; err != nil {
			t.Fatal(err)
		}
		for i, q := range []quotePublication{articleQuote(&article), statusQuote(&status)} {
			if q.Rejected != (i < removed) || q.AwaitingApproval() != (i >= removed) {
				t.Errorf("after %d removals, quote %d = %+v", removed, i, q.OutgoingQuote)
			}
			var rows []model.FediverseDelivery
			if err := s.db.Where("object_id=?", q.ref).Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			var requests int
			for _, row := range rows {
				if row.Activity == "QuoteRequest" {
					requests++
				}
				if i < removed && strings.Contains(row.Payload, originals[i].ObjectID) {
					t.Errorf("stale %s for %s", row.Activity, q.ref)
				}
			}
			if len(rows) == 0 || i < removed && requests != 0 || i >= removed && requests != 1 {
				t.Errorf("after %d removals, %s has %d requests in %d deliveries", removed, q.ref, requests, len(rows))
			}
		}
	}
	check(0)
	// An incomplete copy from the same author cannot identify either original.
	incomplete := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: actor.ID, PublishedAt: time.Now()}
	if err := s.db.Create(&incomplete).Error; err != nil {
		t.Fatal(err)
	}
	if err := withdrawRemotePostRecorded(&incomplete, nil); err != nil {
		t.Fatal(err)
	}
	check(0)
	for i := range originals {
		if err := withdrawRemotePostRecorded(&originals[i], nil); err != nil {
			t.Fatal(err)
		}
		check(i + 1)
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

func TestPostgresQuoteAudience(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	bob, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remoteActor(t.Context(), f.actor("carol"), true); err != nil {
		t.Fatal(err)
	}
	note := f.note("bob", "followers-may-quote", "original", true)
	note["cc"] = []string{actorID(s.author.ID)}
	note["interactionPolicy"] = map[string]any{"canQuote": map[string]any{"automaticApproval": []string{bob.ID + "/followers"}}}
	if err := storePublicMentions(note, bob); err != nil {
		t.Fatal(err)
	}
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	source := model.FollowedSource{AccountID: s.author.ID, Kind: model.FollowKindFediverse, Target: bob.ID, State: model.FollowStatePending}
	if err := s.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"action": {"publish_status"}, "audience": {"followers"}, "body": {"my restricted quote"}, "quote": {post.ID}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 403 {
		t.Fatalf("pending follow may not quote: %d", code)
	}
	checkUnlistedPublications(t, s, 0)
	// A reverse follow is a different grant. Mastodon may name either collection.
	reverse := f.note("bob", "people-i-follow", "Another post", true)
	reverse["cc"] = []string{actorID(s.author.ID)}
	reverse["interactionPolicy"] = map[string]any{"canQuote": map[string]any{"manualApproval": bob.ID + "/following"}}
	if err := storePublicMentions(reverse, bob); err != nil {
		t.Fatal(err)
	}
	var other model.RemotePost
	if err := s.db.Take(&other, "object_id=?", reverse["id"]).Error; err != nil {
		t.Fatal(err)
	}
	follower := model.FediverseFollower{ActorID: bob.ID, AccountID: s.author.ID, Inbox: bob.Inbox, FollowID: bob.ID + "/follow", Pending: true}
	if err := s.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := checkQuote(s.db, &s.author, other.ID, nil); err == nil {
		t.Error("pending follower gained an author-following grant")
	}
	if err := s.db.Model(&follower).Update("pending", false).Error; err != nil {
		t.Fatal(err)
	}
	views := []remotePostView{{Post: post}, {Post: other}}
	if err := setQuoteModes(s.db, s.author.ID, views); err != nil || views[0].QuoteMode != "denied" || views[1].QuoteMode != "manual" {
		t.Errorf("follow directions: %q %q %v", views[0].QuoteMode, views[1].QuoteMode, err)
	}
	if _, err := checkQuote(s.db, &s.author, other.ID, nil); err != nil {
		t.Errorf("accepted reverse follow: %v", err)
	}
	if err := s.db.Delete(&follower).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&source).Update("state", model.FollowStateActive).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatalf("active follower: %d", code)
	}
	var status model.FederatedStatus
	if err := s.db.Take(&status).Error; err != nil {
		t.Fatal(err)
	}
	id := statusObjectID(status.ID)
	read := func(user string, want int) {
		t.Helper()
		req := httptest.NewRequest("GET", id, nil)
		if user != "" {
			if err := activitypub.Sign(req, nil, f.actor(user)+"#main-key", f.keys[user][1]); err != nil {
				t.Fatal(err)
			}
		}
		code, body := s.do(t, req)
		if code != want || strings.Contains(string(body), form.Get("body")) != (want == 200) {
			t.Errorf("read as %q: %d want %d: %s", user, code, want, body)
		}
	}
	read("", 404)
	read("carol", 404)
	read("bob", 200)
	// Both activities go to Bob. Waiting for quote approval must not hold
	// up delivery of the member's own post to the very same inbox.
	reschedule := func(at time.Time) {
		t.Helper()
		q := s.db.Model(&model.FediverseDelivery{}).Where("object_id=? AND activity='QuoteRequest'", id).Update("next_attempt_at", at)
		if q.Error != nil || q.RowsAffected != 1 {
			t.Fatalf("reschedule quote request: %d %v", q.RowsAffected, q.Error)
		}
	}
	reschedule(time.Now().Add(time.Hour))
	deliverDueActivities()
	if len(f.received("QuoteRequest")) != 0 || len(f.received("Create")) != 1 {
		t.Fatal("delayed quote request blocked or overtook the post")
	}
	reschedule(time.Now())
	deliverDueActivities()
	creates := f.received("Create")
	if len(creates) != 1 || !addressesCollection(creates[0].Embedded("object"), bob.ID) || creates[0].IsPublic() || len(f.received("QuoteRequest")) != 1 {
		t.Errorf("original author must receive exactly one limited post and one request: %+v", creates)
	}
	if err := handleActivity(t.Context(), activitypub.Object{"type": "Reject", "actor": bob.ID, "object": id + "/quote"}, bob, &s.author); err != nil {
		t.Fatal(err)
	}
	read("bob", 404)
	// A pending or rejected quote draft must remain private.
	for _, rejected := range []bool{false, true} {
		draft := model.FederatedStatus{ID: uuid.NewString(), AccountID: s.author.ID, Body: "withheld", Audience: model.AudienceUnlisted, OutgoingQuote: model.OutgoingQuote{Quote: post.ObjectID, QuoteAuthor: bob.ID, Rejected: rejected}}
		if err := s.db.Create(&draft).Error; err != nil {
			t.Fatal(err)
		}
		if code, b, _ := s.get(t, "/ap/statuses/"+draft.ID, activitypub.ContentType); code != 404 || strings.Contains(string(b), draft.Body) {
			t.Fatalf("leaked draft: %d %s", code, b)
		}
	}
}

func TestPostgresPublicQuoteLifecycle(t *testing.T) {
	s, save := editorSite(t)
	read := outboxReader(t, s.fediverseTestSite)
	f := newFollowableServer(t)
	bob, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	note := f.note("bob", "cited", "remote sentence", true)
	note["cc"] = []string{actorID(s.author.ID)}
	note["interactionPolicy"] = map[string]any{"canQuote": map[string]any{"manualApproval": []string{activitypub.PublicAudience}}}
	if err := storePublicMentions(note, bob); err != nil {
		t.Fatal(err)
	}
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"action": {"publish_status"}, "audience": {"public"}, "body": {"my public sentence\n\n```access:private\nforbidden\n```"}, "quote": {post.ID}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatalf("public quote: %d", code)
	}
	var article model.Article
	if err := s.db.Take(&article, "content=?", form.Get("body")).Error; err != nil {
		t.Fatal(err)
	}
	id := articleObjectIDOf(&article)
	ids := activitypub.IDs(read(read(actorID(s.author.ID) + "/outbox").String("first"))["orderedItems"])
	if !slices.Contains(ids, id+"/activity") {
		t.Fatalf("pending quote missing from outbox: %v", ids)
	}
	obj := read(id + "/activity").Embedded("object")
	if !obj.IsPublic() || obj.String("quote") != post.ObjectID || obj["quoteAuthorization"] != nil || !strings.Contains(obj.String("content"), "my public sentence") || strings.Contains(obj.String("content"), post.ObjectID) || strings.Contains(obj.String("content"), "remote sentence") || strings.Contains(obj.String("content"), "forbidden") {
		t.Fatalf("public Create: %v", obj)
	}
	edit := func(visibility model.ArticleVisibility, text string) {
		t.Helper()
		article.Content = text
		if code := save(articleForm(article, visibility, "Note")); code != 200 {
			t.Fatalf("edit %s: %d", visibility, code)
		}
	}
	edit(model.VisibilityPublic, "revised opinion")
	deliverDueActivities()
	requests := f.received("QuoteRequest")
	if len(requests) != 1 || !strings.Contains(requests[0].Embedded("instrument").String("content"), "revised opinion") {
		t.Fatalf("stale request: %v", requests)
	}
	if creates, updates := f.received("Create"), f.received("Update"); len(creates) != 1 || len(updates) != 1 || updates[0].Embedded("object").String("id") != id || !strings.Contains(updates[0].Embedded("object").String("content"), "revised opinion") {
		t.Errorf("original author needs the post and its edit exactly once: %v %v", creates, updates)
	}
	stamp := f.server.URL + "/notes/stamp"
	f.mu.Lock()
	f.notes[stamp] = map[string]any{"id": stamp, "type": "QuoteAuthorization", "attributedTo": bob.ID, "interactingObject": id, "interactionTarget": post.ObjectID}
	f.mu.Unlock()
	accept := activitypub.Object{"type": "Accept", "actor": bob.ID, "object": id + "/quote", "result": stamp}
	approve := func() error { return handleActivity(t.Context(), accept, bob, &s.author) }
	var before, after int64
	count := func(dst *int64) {
		t.Helper()
		if err := s.db.Model(&model.FediverseDelivery{}).Where("object_id=? AND activity='Update Note'", id).Count(dst).Error; err != nil {
			t.Fatal(err)
		}
	}
	count(&before)
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- approve() }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	count(&after)
	// The follower inbox and Bob's inbox each need one update.
	if after != before+2 {
		t.Errorf("duplicate accepts scheduled %d updates, want one per inbox", after-before)
	}
	deliverDueActivities()
	if updates := f.received("Update"); len(updates) != 2 || updates[1].Embedded("object").String("quoteAuthorization") != stamp {
		t.Errorf("authorization missing from the original author's copy: %v", updates)
	}
	edit(model.VisibilityPublic, "edited after approval")
	approved := read(id)
	if approved.String("quote") != post.ObjectID || approved.String("quoteAuthorization") != stamp || !strings.Contains(approved.String("content"), "edited after approval") || strings.Contains(approved.String("content"), post.ObjectID) {
		t.Fatalf("unexpected quote on edit: %v", approved)
	}
	if err := handleActivity(t.Context(), activitypub.Object{"type": "Delete", "actor": bob.ID, "object": stamp}, bob, &s.author); err != nil {
		t.Fatal(err)
	}
	if obj := read(id); obj.Embedded("quote").Type() != "Tombstone" || obj["quoteAuthorization"] != nil || obj.String("content") != approved.String("content") {
		t.Errorf("revoked quote: %v", obj)
	}
	var stale int64
	if err := s.db.Model(&model.FediverseDelivery{}).Where("object_id=? AND (payload LIKE ? OR payload LIKE ? OR activity LIKE 'Delete%')", id, "%"+stamp+"%", "%"+post.ObjectID+"%").Count(&stale).Error; err != nil || stale != 0 {
		t.Fatalf("stale outgoing quote copies: %d %v", stale, err)
	}
	edit(model.VisibilityPrivate, "no longer public")
	deliverDueActivities()
	if deletes := f.received("Delete"); len(deletes) != 1 || activitypub.ID(deletes[0]["object"]) != id {
		t.Errorf("original author missing withdrawal: %v", deletes)
	}
	edit(model.VisibilityPublic, "new publication")
	if err := approve(); err != nil {
		t.Fatal(err)
	}
	var current model.Article
	if err := s.db.Take(&current, "id=?", article.ID).Error; err != nil || articleObjectIDOf(&current) == id || current.Quote != "" || current.QuoteAuthorization != "" {
		t.Fatalf("republication inherited consent %v %+v", err, current.OutgoingQuote)
	}
}
