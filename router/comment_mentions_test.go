package router

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/internal/model"
)

func TestCommentHandles(t *testing.T) {
	for _, test := range []struct {
		content string
		want    []string
	}{
		{"", nil},
		{"Hi,@one;@two!@three: @four", []string{"@one", "@two", "@three", "@four"}},
		{"谢谢@Alice， **@b_ob** (@Alice) @c@social.example @d@remote.example:8443", []string{"@alice", "@b_ob", "@c@social.example", "@d@remote.example:8443"}},
		{"@person@mastodon.social @Ada@example.com", []string{"@person@mastodon.social", "@ada@example.com"}},
		{"email@domain.org /@no @@invalid @wrong@ @user@notahost @user/slug @user-name @user.net @user@domain.org/path https://example.org/@no", nil},
		{"`@code` [@label](https://example.org/@url)\n\n```\n@fenced\n```\n\n    @indented\n\n> @quoted", []string{"@quoted"}},
	} {
		cm := model.Comment{Content: test.content, Markdown: true}
		if got := commentHandles(&cm); !slices.Equal(got, test.want) {
			t.Errorf("%q: %q, want %q; rendered %q", test.content, got, test.want, fediverseCommentContent(&cm))
		}
		cm.Source = "activitypub"
		if got := commentHandles(&cm); len(got) != 0 {
			t.Errorf("remote text attempted to address %q", got)
		}
	}
	var content strings.Builder
	for i := range maxArticleMentions + 2 {
		fmt.Fprintf(&content, "@member%d @MEMBER%d ", i, i)
	}
	if got := commentHandles(&model.Comment{Content: content.String(), Markdown: true}); len(got) != maxArticleMentions || got[len(got)-1] != fmt.Sprintf("@member%d", maxArticleMentions-1) {
		t.Errorf("unique mention limit: %q", got)
	}
}

func TestInlineCommentNamesAndParent(t *testing.T) {
	parent := "original"
	cm := model.Comment{Article: &model.Article{Slug: "a b"}, ReplyTo: &parent, ReplyAccountID: "writer", ReplyAuthor: "木野", ReplyHandle: "@woods", Markdown: true,
		MentionTargets:  map[string]string{"@woods": "writer", "@other": "someone"},
		MentionProfiles: map[string]model.CommentMention{"@woods": {Name: "木野", URL: "/@woods"}, "@other": {Name: "木野", URL: "/@other"}},
	}
	for _, tc := range []struct{ body, want string }{
		{"@woods hello", "@木野 hello"},
		{"谢谢@woods，@other", "谢谢@木野，@木野"},
		{"@other hello", "@木野 @木野 hello"},
		{"@木野 hello", "@木野 @木野 hello"},
		{"hello", "@木野 hello"},
		{"`@woods`", "@木野 @woods"},
	} {
		cm.Content = tc.body
		rendered := string(displayedArticleComment(cm, ""))
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(rendered))
		if err != nil {
			t.Fatal(err)
		}
		link := doc.Find("[data-testid=comment-parent-link]")
		if strings.TrimSpace(doc.Find("body").Text()) != tc.want || link.Length() != 1 || link.AttrOr("href", "") != "/a%20b#comment-original" || link.Text() != "@木野" || link.AttrOr("title", "") != "@woods" || doc.Find("code a").Length() != 0 {
			t.Errorf("%q => %s", tc.body, rendered)
		}
		if strings.Contains(tc.body, "@other") && doc.Find(`a[href="/@other"][title="@other"]`).Length() != 1 {
			t.Errorf("merged equal display names: %s", rendered)
		}
	}
	cm.ReplyTo = nil
	cm.MentionProfiles["@other"] = model.CommentMention{Name: `<b>姓名</b>`, URL: "/@other"}
	cm.Content = "@other [@other](https://example.org/) `@other`"
	rendered := string(displayedArticleComment(cm, ""))
	if strings.Contains(rendered, "<b>") || !strings.Contains(rendered, "@&lt;b&gt;姓名&lt;/b&gt;") || strings.Count(rendered, `class="mention"`) != 1 || !strings.Contains(rendered, "<code>@other</code>") {
		t.Fatalf("unsanitized or repeated name: %s", rendered)
	}
}
