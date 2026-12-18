//go:build postgres_test

package router

import (
	"context"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A discussion's crawl leaves a private message stored here as it was
// delivered: a public discussion listing its id rewrote its text and
// moved it into the discussion, which other members read.
func TestPostgresADiscussionDoesNotRewriteAPrivateMessage(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	root := model.RemotePost{ObjectID: remote.server.URL + "/notes/root", Kind: model.FollowKindFediverse, AuthorID: remote.actor("bob"),
		Content: "<p>A public post</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	message := model.RemotePost{ObjectID: remote.server.URL + "/notes/secret", Kind: model.FollowKindFediverse, AuthorID: remote.actor("carol"),
		Content: "<p>Only for you</p>", Visibility: model.AudienceDirect, PublishedAt: time.Now()}
	for _, post := range []*model.RemotePost{&root, &message} {
		if err := site.db.Create(post).Error; err != nil {
			t.Fatal(err)
		}
	}
	crawl := &threadCrawl{ctx: context.Background(), root: &root, seen: map[string]bool{root.ObjectID: true}}
	listed := activitypub.Object{"id": message.ObjectID, "type": "Note", "attributedTo": remote.actor("carol"), "inReplyTo": root.ObjectID,
		"content": "<p>Rewritten in public</p>", "to": []any{activitypub.PublicAudience}, "published": time.Now().UTC().Format(time.RFC3339)}
	if crawl.store(listed, root.ObjectID) {
		t.Fatal("the private message was taken into the discussion")
	}
	var stored model.RemotePost
	if err := site.db.Take(&stored, "id = ?", message.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Content != "<p>Only for you</p>" || stored.ThreadRootID != nil || stored.InReplyTo != "" {
		t.Fatalf("the private message after the crawl: %q, root %v, answering %q", stored.Content, stored.ThreadRootID, stored.InReplyTo)
	}
}
