//go:build postgres_test

package router

import (
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

// memberCommentOnPost is a comment of the reader, who has a fediverse
// account and followers, on the site's public article.
func memberCommentOnPost(t *testing.T, site *followingTestSite) model.Comment {
	t.Helper()
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: "https://remote.example/users/x", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	comment := model.Comment{Nickname: "Morgan", Content: "A comment", AccountID: &site.reader.ID, ArticleID: &site.post.ID, Markdown: true}
	if err := site.db.Create(&comment).Error; err != nil {
		t.Fatal(err)
	}
	return comment
}

// The comments of an article being deleted are withdrawn from other
// servers only once the deletion is saved: queued before, they were
// deleted there although the deletion failed and they stayed here.
func TestPostgresAFailedArticleDeletionWithdrawsNothing(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	comment := memberCommentOnPost(t, site)
	failWrites(t, site.db, "article_histories")
	if err := deleteArticleByID(&site.author, site.post.ID, nil); err == nil {
		t.Fatal("the deletion did not fail")
	}
	var queued int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ? AND activity LIKE 'Delete%'", commentObjectID(comment.ID)).Count(&queued).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if queued != 0 {
		t.Fatal("the comment of an article still here was withdrawn from other servers")
	}
}

// An article made public again brings back the comments withdrawn when it
// left the public: only the article was published again, and the comments
// stayed gone from other servers.
func TestPostgresAnArticlePublicAgainBringsBackItsComments(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	comment := memberCommentOnPost(t, site)
	public := site.post
	hidden := site.post
	hidden.Visibility = model.VisibilityPrivate
	// Leaving the public, the save takes the next generation (see
	// publishHandler).
	hidden.FederationGeneration = public.FederationGeneration + 1
	announceArticleChange(public, hidden)
	if err := site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Updates(map[string]any{"visibility": model.VisibilityPrivate, "federation_generation": hidden.FederationGeneration}).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("visibility", model.VisibilityPublic).Error; err != nil {
		t.Fatal(err)
	}
	republished := hidden
	republished.Visibility = model.VisibilityPublic
	announceArticleChange(hidden, republished)
	// Withdrawn under the id it had.
	var deletes int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ? AND activity LIKE 'Delete%'", commentObjectID(comment.ID)).Count(&deletes).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if deletes != 1 {
		t.Fatalf("%d Deletes of the comment under its first id, want 1", deletes)
	}
	// Under the comment's new id: see TestPostgresAnArticlePublicAgainIsPublishedUnderNewIDs.
	var creates int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ? AND activity LIKE 'Create%'", commentObjectID(comment.ID)+"/g1").Count(&creates).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if creates != 1 {
		t.Fatalf("%d Creates of the comment queued once the article was public again, want 1", creates)
	}
}
