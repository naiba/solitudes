package router

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestRemoteQuotePolicy(t *testing.T) {
	useShortPostTestSite(t)
	account := uuid.NewString()
	author := &model.RemoteActor{ID: "https://social.example/u/lin", Followers: "https://social.example/collections/readers", Following: "https://social.example/collections/writers"}
	p := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: author.ID, ObjectID: author.ID + "/posts/one", Visibility: model.AudienceUnlisted}
	for _, tc := range []struct {
		name   string
		rules  any
		follow bool
		want   string
	}{
		{"absent", nil, false, "unknown"},
		{"malformed", true, false, "unknown"},
		{"nobody", map[string]any{}, true, "denied"},
		{"owner only", map[string]any{"automaticApproval": author.ID}, true, "denied"},
		{"other account", map[string]any{"manualApproval": actorID(uuid.NewString())}, false, "denied"},
		{"specific actor", map[string]any{"manualApproval": map[string]any{"id": actorID(account)}}, false, "manual"},
		{"wrong collection", map[string]any{"automaticApproval": author.ID + "/followers"}, true, "denied"},
		{"wrong direction", map[string]any{"automaticApproval": author.Following}, true, "denied"},
		{"current follower", map[string]any{"automaticApproval": author.Followers, "manualApproval": "as:Public"}, true, "automatic"},
		{"not following", map[string]any{"automaticApproval": author.Followers, "manualApproval": "as:Public"}, false, "manual"},
		{"anyone", map[string]any{"automaticApproval": []any{author.ID, "Public"}}, false, "automatic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			post := p
			post.QuotePolicy = remoteQuotePolicy(activitypub.Object{"interactionPolicy": map[string]any{"canQuote": tc.rules}}, author)
			var rel quoteRelationships
			if tc.follow {
				rel.followedAuthors = []string{author.ID}
			}
			if got := quoteMode(&post, account, rel); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	p.QuotePolicy = remoteQuotePolicy(activitypub.Object{"interactionPolicy": map[string]any{"canQuote": map[string]any{"manualApproval": author.Following}}}, author)
	if got := quoteMode(&p, account, quoteRelationships{authorsFollowingMember: []string{author.ID}}); got != "manual" {
		t.Errorf("author's custom following collection: %q", got)
	}
	p.QuotePolicy = remoteQuotePolicy(activitypub.Object{"interactionPolicy": map[string]any{"canQuote": map[string]any{"automaticApproval": "Public"}}}, author)
	now := time.Now()
	for _, change := range []func(*model.RemotePost){
		func(p *model.RemotePost) { p.Visibility = model.AudienceFollowers },
		func(p *model.RemotePost) { p.Visibility = model.AudienceDirect },
		func(p *model.RemotePost) { p.Visibility = "" },
		func(p *model.RemotePost) { p.DeletedAt = &now },
		func(p *model.RemotePost) { p.AuthorID = "https://another.example/u/lin" },
		func(p *model.RemotePost) { p.Kind = model.FollowKindFeed },
	} {
		post := p
		change(&post)
		if got := quoteMode(&post, account, quoteRelationships{}); got != "" {
			t.Errorf("ineligible post has quote action %q: %+v", got, post)
		}
	}
}
