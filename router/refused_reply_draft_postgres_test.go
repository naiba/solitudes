//go:build postgres_test

package router

import (
	"github.com/PuerkitoBio/goquery"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// A reply refused for the hour's limit comes back on its page with the
// text kept, on each form a member answers from. Sent back to the page
// with a notice only, the reply written was lost.
func TestPostgresAReplyOverTheLimitKeepsItsText(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	bob := "https://social.example/users/bob"
	rememberActor(t, site, bob, "Bob")
	post := model.RemotePost{ObjectID: "https://social.example/notes/limit", Kind: model.FollowKindFediverse, AuthorID: bob, AuthorName: "Bob",
		Content: "<p>Public</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFediverse, Target: bob, Name: "Bob",
		State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RemotePostOrigin{PostID: post.ID, Source: bob, ReceivedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	first := model.Comment{Nickname: site.reader.Nickname, AccountID: &site.reader.ID, Content: "First answer", Markdown: true, RemotePostID: &post.ID}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&first).Error; err != nil {
		t.Fatal(err)
	}
	message := receivePrivate(t, site, model.RemotePost{ObjectID: "https://social.example/notes/limit-message", AuthorID: bob, AuthorName: "Bob",
		Content: "<p>Psst</p>"}, &site.reader)
	conversation := "/following/private/c/p-" + message.ID
	_, page, _ := site.page(t, http.MethodGet, conversation, "reader-session", nil)
	answer := conversationAnswer.FindStringSubmatch(page)
	if answer == nil {
		t.Fatalf("the conversation names no message: %s", page)
	}
	child := receivePrivate(t, site, model.RemotePost{ThreadRootID: &post.ID, ObjectID: bob + "/child", AuthorID: bob, AuthorName: "Bob", Content: "child"}, &site.reader)
	if status, body, _ := site.page(t, http.MethodGet, "/following/posts/"+post.ID+"?reply_post="+site.reader.ID, "reader-session", nil); status != 200 || strings.Contains(body, `data-testid="following-reply-form"`) {
		t.Errorf("missing private target fell back to root: %d", status)
	}
	// The hour's share is used up.
	if err := site.db.Create(&model.OutgoingCharge{AccountID: site.reader.ID, Units: outgoingPerHour}).Error; err != nil {
		t.Fatal(err)
	}
	for _, form := range []struct {
		name, path string
		values     map[string][]string
	}{
		{"child in discussion", "/following/posts/" + child.ID + "/reply", map[string][]string{"content": {"Kept child"}, "discussion": {post.ID}}},
		{"child", "/following/posts/" + child.ID + "/reply", map[string][]string{"content": {"Kept child"}}},
		{"the post's page", "/following/posts/" + post.ID + "/reply", map[string][]string{"content": {"Kept <i>text</i> one"}}},
		{"a reply page", "/following/posts/" + post.ID + "/reply", map[string][]string{"content": {"Kept <i>text</i> two"}, "reply_to": {first.ID}}},
		{"a conversation", conversation + "/reply", map[string][]string{"content": {"Kept <i>text</i> three"}, "answer": {answer[1]}}},
	} {
		status, body, _ := site.page(t, http.MethodPost, form.path, "reader-session", form.values)
		kept := strings.ReplaceAll(strings.ReplaceAll(form.values["content"][0], "<", "&lt;"), ">", "&gt;") + "</textarea>"
		if status != http.StatusOK || !strings.Contains(body, kept) || !strings.Contains(body, "following-notice") {
			t.Errorf("%s over the limit: %d, want the page with the text kept", form.name, status)
		}
		if form.name == "the post's page" {
			doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			path := "/following/posts/" + post.ID
			back, ok := doc.Find(`form[action="` + path + `/react"] input[name="return_to"]`).First().Attr("value")
			if !ok || strings.Split(back, "?")[0] != path {
				t.Errorf("draft returns to %s", back)
			}
			code, _, location := site.page(t, "POST", path+"/react", "reader-session", url.Values{"kind": {"like"}, "return_to": {back}})
			if got, _, _ := site.page(t, "GET", location, "reader-session", nil); code != 303 || got != 200 {
				t.Errorf("draft reaction %d %s -> %d", code, location, got)
			}
			for _, undo := range []string{"", "1"} {
				code, _, location = site.page(t, "POST", path+"/react", "reader-session", url.Values{"kind": {"like"}, "undo": {undo}, "return_to": {"/following?page=2&notice=following_error_local#post"}})
				address, err := url.Parse(location)
				if err != nil {
					t.Fatal(err)
				}
				q := address.Query()
				if code != 303 || q.Get("page") != "2" || address.Fragment != "post" || undo == "" && (len(q["notice"]) != 1 || q.Get("notice") != errOutgoingLimit.Key) || undo != "" && q.Has("notice") {
					t.Error(undo, code, location)
				}
			}
		}
	}
	var sent int64
	if err := site.db.Model(&model.Comment{}).Where("content LIKE ?", "Kept%").Count(&sent).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if sent != 0 {
		t.Fatalf("%d replies over the limit were sent", sent)
	}
}

func TestPostgresFilteredReplyTotals(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	p := model.RemotePost{ObjectID: "feed:entry", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	for _, c := range []model.Comment{{AccountID: &s.reader.ID, RemotePostID: &p.ID, Content: "ReaderAnswer"}, {AccountID: &s.author.ID, RemotePostID: &p.ID, Content: "AuthorAnswer"}, {AccountID: &s.author.ID, RemotePostID: &p.ID, Content: "HiddenAnswer", IsSpam: true}, {AccountID: &s.reader.ID, ArticleID: &s.post.ID, Content: "ArticleAnswer"}} {
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ status, total, answer string }{{"all", "1", "ReaderAnswer"}, {"visible", "1", "ReaderAnswer"}, {"spam", "0", ""}} {
		code, body, _ := s.page(t, "GET", "/admin/comments?account="+s.reader.ID+"&status="+tc.status, "author-session", nil)
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if code != 200 || err != nil {
			t.Fatal(code, err)
		}
		filter := doc.Find("[data-testid=admin-comments-replies-filter]")
		if got := filter.Find("span").Text(); got != tc.total {
			t.Errorf("%s total %s want %s", tc.status, got, tc.total)
		}
		href, ok := filter.Attr("href")
		if !ok {
			t.Fatal("no filter link")
		}
		code, body, _ = s.page(t, "GET", "/admin/comments"+href, "author-session", nil)
		if code != 200 || strings.Contains(body, "ReaderAnswer") != (tc.answer != "") || strings.Contains(body, "AuthorAnswer") || strings.Contains(body, "HiddenAnswer") || strings.Contains(body, "ArticleAnswer") {
			t.Error(href, code)
		}
	}
}
