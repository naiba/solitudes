//go:build postgres_test

package router

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

var commentTabCounts = regexp.MustCompile(`class="comment-filter-link[^"]*"[^>]*>\s*(?:<i[^>]*></i>)?\s*[^<]*<span>(\d+)</span>`)

// The comment review counts its tabs: all, visible, spam and members'
// replies to other sites, also within that scope.
func TestPostgresCommentReviewCountsItsTabs(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	post := model.RemotePost{ObjectID: "https://remote.example/notes/1", Kind: model.FollowKindFediverse, AuthorID: "https://remote.example/users/bob",
		URL: "https://remote.example/@bob/1", Content: "<p>Hi</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	for _, comment := range []model.Comment{
		{Nickname: "a", AccountID: &site.reader.ID, ArticleID: &site.post.ID, Content: "one"},
		{Nickname: "a", AccountID: &site.reader.ID, ArticleID: &site.post.ID, Content: "two"},
		{Nickname: "a", AccountID: &site.reader.ID, ArticleID: &site.post.ID, Content: "spam", IsSpam: true},
		{Nickname: "a", AccountID: &site.reader.ID, RemotePostID: &post.ID, Content: "reply"},
		{Nickname: "a", AccountID: &site.reader.ID, RemotePostID: &post.ID, Content: "held reply", IsSpam: true},
		{Nickname: "a", AccountID: &site.reader.ID, DirectTo: "https://remote.example/users/bob", Private: true, Content: "message"},
	} {
		if err := site.db.Omit("Account", "Article", "RemotePost").Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
	}
	counts := func(path string) string {
		t.Helper()
		status, body, _ := site.page(t, http.MethodGet, path, "author-session", nil)
		if status != http.StatusOK {
			t.Fatalf("%s: %d", path, status)
		}
		var found []string
		for _, match := range commentTabCounts.FindAllStringSubmatch(body, -1) {
			found = append(found, match[1])
		}
		return strings.Join(found, " ")
	}
	// All, visible, spam, replies to other sites.
	if got := counts("/admin/comments"); got != "6 4 2 3" {
		t.Fatalf("tab counts: %s", got)
	}
	if got := counts("/admin/comments?scope=replies"); got != "3 2 1 3" {
		t.Fatalf("tab counts of the replies to other sites: %s", got)
	}
}

// Hiding a comment counts it as it is when hidden: a reply read before
// the comment it answered was removed is a root comment by then, and was
// left in the article's count.
func TestPostgresHidingACommentCountsItAsItIsNow(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	parent := model.Comment{Nickname: "a", AccountID: &site.reader.ID, ArticleID: &site.post.ID, Content: "parent"}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	reply := model.Comment{Nickname: "a", AccountID: &site.reader.ID, ArticleID: &site.post.ID, Content: "reply", ReplyTo: &parent.ID}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&reply).Error; err != nil {
		t.Fatal(err)
	}
	site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("comment_num", 1)
	read := reply
	// The parent goes, and the reply moves up: it counts now.
	if err := removeComment(parent, nil); err != nil {
		t.Fatal(err)
	}
	if changed, err := setCommentSpam(read, true, "", nil); err != nil || !changed {
		t.Fatalf("hiding: %v %v", changed, err)
	}
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if article.CommentNum != 0 {
		t.Fatalf("comment count %d, want 0", article.CommentNum)
	}
	if changed, err := setCommentSpam(model.Comment{ID: reply.ID, ArticleID: &site.post.ID, ReplyTo: &parent.ID, IsSpam: true}, false, "", nil); err != nil || !changed {
		t.Fatalf("restoring: %v %v", changed, err)
	}
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if article.CommentNum != 1 {
		t.Fatalf("comment count %d after restoring, want 1", article.CommentNum)
	}
}
