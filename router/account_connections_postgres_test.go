//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func newConnectionSite(t *testing.T) (*followingTestSite, *followableServer, model.FediverseFollower) {
	t.Helper()
	s, remote := newGroupMessageSite(t)
	actor := remote.actor("bob")
	follower := model.FediverseFollower{AccountID: s.reader.ID, ActorID: actor, Inbox: actor + "/inbox", FollowID: actor + "#incoming"}
	if err := s.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	return s, remote, follower
}

// Read the same identity and follow generations a browser would submit.
func (s *followingTestSite) connectionForm(t *testing.T, path, action string, mutual bool) url.Values {
	t.Helper()
	status, body, _ := s.page(t, http.MethodGet, path, "reader-session", nil)
	if status != 200 {
		t.Fatalf("GET %s: %d", path, status)
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	form := doc.Find("form[action='/account/connections']")
	if form.Length() != 1 || form.Find("button[value='"+action+"']").Length() != 1 ||
		(form.Find("[data-testid=connection-mutual]").Length() == 1) != mutual {
		t.Fatalf("wrong actions for %s (want %s, mutual=%t): %s", path, action, mutual, form.Text())
	}
	values := url.Values{"action": {action}}
	form.Find("input[type=hidden]").Each(func(_ int, input *goquery.Selection) {
		values.Set(input.AttrOr("name", ""), input.AttrOr("value", ""))
	})
	return values
}

func (s *followingTestSite) applyConnection(t *testing.T, form url.Values, wantLocation string) {
	t.Helper()
	status, _, location := s.page(t, http.MethodPost, "/account/connections", "reader-session", form)
	if status != http.StatusSeeOther || location != wantLocation {
		t.Fatalf("%s: got %d %q, want redirect to %q", form.Get("action"), status, location, wantLocation)
	}
}

func (s *followingTestSite) checkConnections(t *testing.T, actor string, incoming bool, outgoing string) {
	t.Helper()
	var accepted int64
	if err := acceptedFollowers(s.db, s.reader.ID).Where("actor_id=?", actor).Count(&accepted).Error; err != nil {
		t.Fatal(err)
	}
	var states []string
	if err := s.db.Model(&model.FollowedSource{}).Where("account_id=? AND target=? AND kind='fediverse'", s.reader.ID, actor).Pluck("state", &states).Error; err != nil {
		t.Fatal(err)
	}
	if (accepted == 1) != incoming || (outgoing == "" && len(states) != 0) || (outgoing != "" && !slices.Equal(states, []string{outgoing})) {
		t.Fatalf("got incoming=%d outgoing=%v, want %t %q", accepted, states, incoming, outgoing)
	}
}

func TestPostgresConnectionFollowBack(t *testing.T) {
	s, remote, incoming := newConnectionSite(t)
	const followers = "/account/followers"
	const following = "/following/sources?group=ungrouped"
	form := s.connectionForm(t, followers, "follow_back", false)
	// Two tabs and a later replay must all refer to one outgoing Follow.
	start := make(chan struct{})
	results := make(chan bool, 2)
	for range 2 {
		go func() {
			<-start
			status, _, location := s.page(t, http.MethodPost, "/account/connections", "reader-session", form)
			results <- status == 303 && location == followers+"?notice=follow_requested"
		}()
	}
	close(start)
	for range 2 {
		if !<-results {
			t.Error("concurrent follow-back failed")
		}
	}
	pending := s.connectionForm(t, followers, "unfollow", false)
	request := pending.Get("source_follow")
	s.applyConnection(t, form, followers+"?notice=follow_requested")
	s.checkConnections(t, incoming.ActorID, true, model.FollowStatePending)
	var charges []model.OutgoingCharge
	if err := s.db.Where("account_id=?", s.reader.ID).Find(&charges).Error; err != nil {
		t.Fatal(err)
	}
	follows := queuedPayloads(t, s.db, "Follow", incoming.ActorID)
	if len(charges) != 1 || charges[0].Units != 1 || len(follows) != 1 || request == "" || follows[0]["id"] != request ||
		follows[0]["actor"] != actorID(s.reader.ID) || follows[0]["object"] != incoming.ActorID {
		t.Fatalf("repeated or replaced Follow: %v charges=%v", follows, charges)
	}

	s.inbox(t, remote, "bob", map[string]any{"type": "Accept", "actor": incoming.ActorID, "id": incoming.ActorID + "/accept", "object": follows[0]})
	s.checkConnections(t, incoming.ActorID, true, model.FollowStateActive)
	s.applyConnection(t, s.connectionForm(t, following, "mute", true), following+"&notice=connection_muted")
	s.applyConnection(t, s.connectionForm(t, followers, "unmute", true), followers+"?notice=connection_unmuted")
	s.checkConnections(t, incoming.ActorID, true, model.FollowStateActive)
	s.connectionForm(t, following, "mute", true)
	s.applyConnection(t, s.connectionForm(t, followers, "unfollow", true), followers+"?notice=unfollowed")
	s.checkConnections(t, incoming.ActorID, true, "")
	undo := queuedPayloads(t, s.db, "Undo", incoming.ActorID)
	if len(undo) != 1 || activitypub.Object(undo[0]).Embedded("object").String("id") != request {
		t.Fatalf("Undo of the wrong Follow: %v", undo)
	}
	s.applyConnection(t, s.connectionForm(t, followers, "follow_back", false), followers+"?notice=follow_requested")
	withdraw := s.connectionForm(t, following, "unfollow", false)
	if withdraw.Get("source_follow") == request {
		t.Fatal("new request reused the cancelled Follow")
	}
	s.applyConnection(t, withdraw, following+"&notice=connection_withdrawn")
	s.checkConnections(t, incoming.ActorID, true, "")
}

func TestPostgresConnectionRemoveFollowerAndBlock(t *testing.T) {
	s, remote, incoming := newConnectionSite(t)
	followBob(t, s, remote)
	feed := model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFeed, Target: incoming.ActorID, Name: "Separate RSS", State: model.FollowStateActive}
	if err := s.db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	const followers = "/account/followers"
	const following = "/following/sources?group=all"
	form := s.connectionForm(t, followers, "remove_follower", true)
	t.Run("failed rejection leaves both directions intact", func(t *testing.T) {
		failInserts(t, s.db, "fediverse_deliveries")
		s.applyConnection(t, form, followers+"?notice="+errNotSentNotice)
		s.checkConnections(t, incoming.ActorID, true, model.FollowStateActive)
	})
	s.applyConnection(t, form, followers+"?notice=follower_removed")
	s.checkConnections(t, incoming.ActorID, false, model.FollowStateActive)
	reject := queuedPayloads(t, s.db, "Reject", incoming.FollowID)
	if len(reject) != 1 || activitypub.Object(reject[0]).Embedded("object").String("actor") != incoming.ActorID ||
		activitypub.Object(reject[0]).Embedded("object").String("object") != actorID(s.reader.ID) {
		t.Fatalf("incorrect rejection: %v", reject)
	}
	s.connectionForm(t, following, "unfollow", false)
	incoming.FollowID += "-again"
	if err := s.db.Create(&incoming).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, _ := s.page(t, "POST", "/account/connections", "reader-session", form); status != 409 {
		t.Fatalf("removed a newer follow: %d", status)
	}
	s.applyConnection(t, s.connectionForm(t, following, "block", true), following+"&notice=connection_blocked")
	s.checkConnections(t, incoming.ActorID, false, "")
	var account model.Account
	if err := s.db.Take(&account, "id=?", s.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(account.BlockedActors, []string{incoming.ActorID}) {
		t.Fatalf("blocked actors: %v", account.BlockedActors)
	}
	if err := s.db.Take(&model.FollowedSource{}, "id=? AND kind='feed'", feed.ID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresConnectionActionScope(t *testing.T) {
	s, remote, incoming := newConnectionSite(t)
	const followers = "/account/followers"
	form := s.connectionForm(t, followers, "follow_back", false)
	post := func(values url.Values, token string, want int) {
		t.Helper()
		if status, _, _ := s.page(t, "POST", "/account/connections", token, values); status != want {
			t.Fatalf("%v: got %d, want %d", values, status, want)
		}
	}
	post(form, "author-session", 404)
	for key, value := range map[string]string{"action": "", "actor": "", "list": "unexpected", "page": "1001"} {
		invalid, err := url.ParseQuery(form.Encode())
		if err != nil {
			t.Fatal(err)
		}
		invalid.Set(key, value)
		post(invalid, "reader-session", 400)
	}
	t.Run("queue failure rolls back request and charge", func(t *testing.T) {
		failInserts(t, s.db, "fediverse_deliveries")
		s.applyConnection(t, form, followers+"?notice="+errNotSentNotice)
		s.checkConnections(t, incoming.ActorID, true, "")
	})
	if err := s.db.Model(&incoming).Update("pending", true).Error; err != nil {
		t.Fatal(err)
	}
	post(form, "reader-session", 404)
	// An earlier lookup must fail its final check if approval has changed.
	incoming.Pending = false
	if _, err := followBack(t.Context(), &s.reader, &incoming); err == nil {
		t.Fatal("follow-back survived a change to pending")
	} else if key, ok := noticeFor(err); !ok || key != errNotSentNotice {
		t.Fatalf("unexpected follow-back error: %v", err)
	}
	s.checkConnections(t, incoming.ActorID, false, "")
	var charges int64
	if err := s.db.Model(&model.OutgoingCharge{}).Count(&charges).Error; err != nil || charges != 0 {
		t.Fatalf("charges=%d, err=%v", charges, err)
	}
	source := followBob(t, s, remote)
	feed := model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFeed, Target: incoming.ActorID, State: model.FollowStateActive}
	if err := s.db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	post(url.Values{"list": {"following"}, "actor": {incoming.ActorID}, "source": {feed.ID}, "action": {"block"}}, "reader-session", 404)
	out := s.connectionForm(t, "/following/sources?group=all", "unfollow", false)
	post(out, "author-session", 404)
	out.Set("source_follow", source.FollowActivityID+"-obsolete")
	post(out, "reader-session", 409)
	if err := s.db.Model(&s.reader).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	post(form, "reader-session", 403)
	s.checkConnections(t, incoming.ActorID, false, model.FollowStateActive)
}
