//go:build postgres_test

package router

import (
	"net/http"
	"regexp"
	"slices"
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

// A stale copy of a reply still names its deleted parent. Hiding and
// restoring it must count the current branch, not the caller's snapshot.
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
	if err := site.db.Model(&site.post).UpdateColumn("comment_num", 2).Error; err != nil {
		t.Fatal(err)
	}
	read := reply
	// Promotion changes the reply target, not whether the reply counts.
	if err := removeComment(parent, nil); err != nil {
		t.Fatal(err)
	}
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil || article.CommentNum != 1 {
		t.Fatalf("count after promotion %d: %v", article.CommentNum, err)
	}
	if changed, err := setCommentSpam(read, true, "", nil); err != nil || !changed {
		t.Fatalf("hiding: %v %v", changed, err)
	}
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

// Webmentions may address a specific local comment. They must follow the
// same ancestor visibility as the comment, even when it is on another page.
func TestPostgresUnifiedArticleDiscussion(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/{slug}", article)
	stamp := time.Unix(1700000000, 0)
	create := func(row any) {
		t.Helper()
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	root := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Content: "question", CreatedAt: stamp}
	create(&root)
	answer := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, ReplyTo: &root.ID, Content: "answer", CreatedAt: stamp.Add(time.Hour)}
	create(&answer)
	remote := model.Comment{ArticleID: &s.post.ID, Source: "activitypub", ReplyTo: &answer.ID, Content: "federated", CreatedAt: stamp.Add(3 * time.Hour)}
	create(&remote)
	published := stamp.Add(2 * time.Hour)
	blog := model.Webmention{ArticleID: s.post.ID, TargetCommentID: &answer.ID, Target: publicBaseURL() + "/replies/" + answer.ID,
		Type: "reply", Status: model.WebmentionVerified, Source: "https://writer.example/answer", AuthorName: "Writer", Content: "blog", PublishedAt: &published}
	create(&blog)
	local := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, WebmentionID: &blog.ID, Content: "thanks", CreatedAt: stamp.Add(4 * time.Hour)}
	create(&local)
	other := createWebmentionArticle(t, s.db, "unrelated", model.VisibilityPublic, false)
	for _, parent := range []model.Comment{{ArticleID: &other.ID}, {ArticleID: &s.post.ID, Private: true}, {ArticleID: &s.post.ID, HeldWhileClosed: true}} {
		create(&parent)
		create(&model.Comment{ArticleID: &s.post.ID, ReplyTo: &parent.ID, Content: "hidden child"})
	}
	if err := recountArticleComments(s.db, s.post.ID); err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) {
		t.Helper()
		var post model.Article
		if err := s.db.Take(&post, "id=?", s.post.ID).Error; err != nil || post.CommentNum != uint(len(want)) {
			t.Fatalf("stored count %d, want %d: %v", post.CommentNum, len(want), err)
		}
		q := TemplateQueries{db: s.db}
		preview, err := q.Comments(post.ID, 5)
		if err != nil || len(preview) != len(want) {
			t.Fatalf("preview size %d, want %d: %v", len(preview), len(want), err)
		}
		for i, id := range want {
			pg, err := discussionPage(s.db, &post, 1, 2, &id)
			if err != nil || pg.Page != i/2+1 || pg.TotalRecord != len(want) || len(post.Comments) != min(2, len(want)-2*(i/2)) || post.Comments[i%2].ID != id || preview[i].ID != id {
				t.Fatalf("position %d, expected %s in %v: %+v %v", i, id, want, pg, err)
			}
		}
		visible := slices.Contains(want, blog.ID)
		blogAuthor := preview[len(preview)-1].WebmentionAuthor
		if (blogAuthor == blog.AuthorName) != visible || visible && (preview[2].WebmentionReply == nil || preview[2].ReplyAuthor != s.reader.Nickname || derefOrEmpty(preview[2].ReplyTo) != answer.ID) {
			t.Fatalf("invalid blog context: %q", blogAuthor)
		}
		if !visible {
			if code, _, _ := s.page(t, http.MethodGet, articlePathOf(&post)+"?thread="+blog.ID, "author-session", nil); code != http.StatusNotFound {
				t.Fatalf("hidden blog reply permalink returned %d", code)
			}
		}
	}
	check(root.ID, answer.ID, blog.ID, remote.ID, local.ID)
	if changed, err := setCommentSpam(root, true, "", nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	check(local.ID)
	if changed, err := setCommentSpam(root, false, "", nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	check(root.ID, answer.ID, blog.ID, remote.ID, local.ID)
	if err := moderateWebmentionByID(blog.ID, "hide", nil); err != nil {
		t.Fatal(err)
	}
	check(root.ID, answer.ID, remote.ID, local.ID)
	if err := moderateWebmentionByID(blog.ID, "show", nil); err != nil {
		t.Fatal(err)
	}
	check(root.ID, answer.ID, blog.ID, remote.ID, local.ID)
	if err := removeComment(answer, nil); err != nil {
		t.Fatal(err)
	}
	check(root.ID, remote.ID, local.ID)
}
