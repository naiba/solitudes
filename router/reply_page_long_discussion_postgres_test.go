//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// A reply page shows its reply however long the post's discussion is: the
// conversation was read as the post's first 500 comments, the reply was
// not among them under a busy post, and its page answered 404 (or failed
// on an answer without an account taken for the reply).
func TestPostgresAReplyPageUnderALongDiscussionShowsItsReply(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	post := model.RemotePost{ObjectID: "https://social.example/notes/busy", Kind: model.FollowKindFediverse, AuthorName: "Lin",
		Content: "<p>A busy post</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	earlier := time.Now().Add(-time.Hour)
	var others []model.Comment
	for i := 0; i <= maxConversationComments; i++ {
		remoteID := fmt.Sprintf("https://social.example/notes/answer-%d", i)
		others = append(others, model.Comment{Nickname: "Someone", Content: "Earlier", Source: "activitypub", RemoteID: &remoteID,
			RemotePostID: &post.ID, CreatedAt: earlier.Add(time.Duration(i) * time.Millisecond)})
	}
	if err := site.db.CreateInBatches(&others, 200).Error; err != nil {
		t.Fatal(err)
	}
	root := model.Comment{Nickname: "Morgan", Content: "My own reply", AccountID: &site.reader.ID, RemotePostID: &post.ID, Markdown: true}
	if err := site.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	answerID := "https://social.example/notes/answer-to-morgan"
	answer := model.Comment{Nickname: "Lin", Content: "An answer to Morgan", Source: "activitypub", RemoteID: &answerID,
		RemotePostID: &post.ID, ReplyTo: &root.ID}
	if err := site.db.Create(&answer).Error; err != nil {
		t.Fatal(err)
	}
	status, body, _ := site.page(t, http.MethodGet, "/replies/"+root.ID, "", nil)
	if status != http.StatusOK || !strings.Contains(body, "My own reply") || !strings.Contains(body, "An answer to Morgan") {
		t.Fatalf("the reply page under a long discussion: %d", status)
	}
}

func TestPostgresLongDiscussionTargets(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	now := time.Now().Add(-time.Hour)
	post := model.RemotePost{Kind: model.FollowKindFediverse, ObjectID: "https://remote.example/post", Content: "start", Visibility: model.AudiencePublic, PublishedAt: now}
	if err := s.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	root := model.Comment{AccountID: &s.reader.ID, RemotePostID: &post.ID, Content: "root"}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	var children []model.RemotePost
	var answers []model.Comment
	for i := 0; i <= maxConversationComments; i++ {
		when := now.Add(time.Duration(i) * time.Second)
		children = append(children, model.RemotePost{Kind: post.Kind, ObjectID: fmt.Sprintf("%s/%d", post.ObjectID, i), InReplyTo: post.ObjectID, ThreadRootID: &post.ID, Visibility: model.AudiencePublic, Content: "answer", PublishedAt: when})
		answers = append(answers, model.Comment{AccountID: &s.reader.ID, RemotePostID: &post.ID, ReplyTo: &root.ID, Content: fmt.Sprintf("answer-%d-end", i), CreatedAt: when})
	}
	if err := s.db.CreateInBatches(&answers, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.CreateInBatches(&children, 100).Error; err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{0, len(answers) - 1} {
		a := &answers[index]
		path, _, _ := strings.Cut(replyPagePath(a), "#")
		for _, target := range []string{path, "/replies/" + root.ID + "?reply_to=" + a.ID} {
			if code, body, _ := s.page(t, "GET", target, "reader-session", nil); code != 200 || !strings.Contains(body, a.Content) {
				t.Errorf("missing answer %d at %s: %d", index, target, code)
			}
		}
	}
	code, _, loc := s.page(t, "GET", "/following/posts/"+children[0].ID, "reader-session", nil)
	if code != 302 {
		t.Fatalf("child %d", code)
	}
	path, _, _ := strings.Cut(loc, "#")
	if code, body, _ := s.page(t, "GET", path, "reader-session", nil); code != 200 || !strings.Contains(body, "id=\"d-"+children[0].ID+"\"") {
		t.Errorf("missing child %s: %d", loc, code)
	}
}

func TestPostgresReplyPageAfterRootDeletion(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	p := model.RemotePost{ObjectID: "https://remote.example/notes/root", Kind: model.FollowKindFediverse, Visibility: model.AudiencePublic, Content: "post", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	root := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "deleted root"}
	id := p.ObjectID + "/answer"
	remote := model.Comment{RemotePostID: &p.ID, RemoteID: &id, ReplyTo: &root.ID, Source: "activitypub", Content: "remote"}
	local := model.Comment{RemotePostID: &p.ID, AccountID: &s.author.ID, ReplyTo: &remote.ID, Content: "surviving answer"}
	for _, c := range []*model.Comment{&root, &remote, &local} {
		if err := s.db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteCommentAndWithdraw(root, nil); err != nil {
		t.Fatal(err)
	}
	if code, page, loc := s.page(t, "GET", "/replies/"+local.ID, "", nil); code != 200 || !strings.Contains(page, local.Content) || strings.Contains(page, root.Content) {
		t.Errorf("after deletion %d %s", code, loc)
	}
	if code, _, loc := s.page(t, "POST", "/replies/"+local.ID+"/delete", "author-session", nil); code != 303 || !strings.HasPrefix(loc, "/following?") {
		t.Error(code, loc)
	}
}

func TestPostgresDeepConversationLink(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	p := model.RemotePost{Kind: "feed", ObjectID: "feed:deep", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	var first, last string
	for i := 0; i <= 65; i++ {
		c := model.Comment{Content: fmt.Sprintf("deep-%d-end", i), RemotePostID: &p.ID}
		if i > 0 {
			c.ReplyTo = &last
		}
		if i == 0 || i == 65 || i%2 == 0 {
			c.AccountID = &s.reader.ID
		} else {
			c.Source = "activitypub"
		}
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = c.ID
		}
		last = c.ID
	}
	status, _, loc := s.page(t, "GET", "/replies/"+last, "", nil)
	if status != 301 || loc != "/replies/"+first+"?focus="+last+"#comment-"+last {
		t.Fatalf("deep redirect %d %s", status, loc)
	}
	path, _, _ := strings.Cut(loc, "#")
	status, body, _ := s.page(t, "GET", path, "", nil)
	if status != 200 || !strings.Contains(body, "deep-65-end") {
		t.Fatalf("focus %d", status)
	}
}
