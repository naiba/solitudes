//go:build postgres_test

package router

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Exercise the actual list queries as well as the templates: a remote comment
// without its object tags would otherwise borrow the local fox.
func TestPostgresPublicCommentExcerptEmoji(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			initializeTestEmojis(t)
			s.pages.Get("/", index)
			s.pages.Get("/readers/", readerCircle)
			note := model.Article{Slug: "beep", ObjectType: "Note", TemplateID: solitudes.ArticleTemplateID, AuthorID: &s.author.ID, Content: "A note"}
			if err := s.db.Create(&note).Error; err != nil {
				t.Fatal(err)
			}
			const fox, shark = ":blobfoxnompizza:", ":blobhaj_ghostie_boo:"
			local := model.Comment{ArticleID: &note.ID, AccountID: &s.reader.ID, Markdown: true,
				Content: "**测试下表情** " + fox + " " + shark + " `" + fox + "` [" + shark + "](https://example.com) <b>文字</b>"}
			remote := model.Comment{ArticleID: &note.ID, Nickname: "Remote", Source: "activitypub", Content: fox + " " + shark,
				RemoteEmojis: `{":blobfoxnompizza:":"https://remote.example/fox.png"}`}
			if err := s.db.Create([]*model.Comment{&local, &remote}).Error; err != nil {
				t.Fatal(err)
			}
			checkLocal := func(label string, row *goquery.Selection) {
				t.Helper()
				if row.Length() != 1 || row.Find("*").Length() != 2 || row.Find("img.custom-emoji").Length() != 2 ||
					strings.Join(strings.Fields(row.Text()), " ") != "测试下表情 "+fox+" "+shark+" <b>文字</b>" {
					t.Errorf("%s: expected two images and literal code, link and HTML, got %q (%d images)", label, row.Text(), row.Find("img").Length())
					return
				}
				for i, code := range []string{fox, shark} {
					e, ok := solitudes.System.Emojis.Lookup()(strings.Trim(code, ":"))
					img := row.Find("img").Eq(i)
					if !ok || img.AttrOr("alt", "") != code || img.AttrOr("src", "") != emojiPath(e.ID) {
						t.Errorf("%s: wrong local image for %s", label, code)
					}
				}
			}
			home := s.excerptPage(t, "/", "")
			for _, link := range []string{"home-comment-link", "note-comment-link"} {
				rows := home.Find(`[data-testid="` + link + `"]`)
				checkLocal(link, rows.Filter(`[href="/beep#comment-`+local.ID+`"]`))
				other := rows.Filter(`[href$="#comment-` + remote.ID + `"]`)
				img := other.Find("img.custom-emoji")
				if other.Length() != 1 || strings.TrimSpace(other.Text()) != shark || img.Length() != 1 || img.AttrOr("alt", "") != fox ||
					img.AttrOr("src", "") != proxiedImageURL("https://remote.example/fox.png") {
					t.Errorf("%s did not use only the remote object's emoji: %q (%d images)", link, other.Text(), img.Length())
				}
			}
			checkLocal("profile", s.excerptPage(t, "/@morgan", "").Find(`[data-testid="public-profile-comment"]`))
			// The feed also contains article excerpts. Assert this comment by its permalink.
			circleComment := s.excerptPage(t, "/readers/", "").Find(`[href="/beep#comment-` + local.ID + `"]`).Closest(".circle-feed-item")
			checkLocal("reader circle", circleComment.Find(".circle-feed-excerpt"))
		})
	}
}

func TestPostgresCommentExcerptEmojiBoundaries(t *testing.T) {
	s, _ := discoveryApplication(t)
	initializeTestEmojis(t)
	const code = ":blobfox:"
	fox := string(localEmojiText(code))
	if !strings.HasPrefix(fox, "<img ") {
		t.Fatal("built-in emoji not available")
	}
	for _, tc := range []struct {
		content string
		limit   int
		want    string
	}{
		{"", 0, ""},
		{code, 1, fox},
		{code + "字", 1, "…"},
		{"猫" + code + "尾", 3, "猫" + fox + "尾"},
		{"猫" + code + "尾巴", 3, "猫" + fox + "…"},
		{"猫 " + code + "尾巴", 3, "猫…"},
		{"  " + code + "\n  " + code + " ", 3, fox + " " + fox},
		{"<i>" + code + "</i>", 0, "&lt;i&gt;" + fox + "&lt;/i&gt;"},
		{"https://example.com/" + code + " :missing:", 0, "https://example.com/" + code + " :missing:"},
		{"![" + code + "](https://example.com/p.png)", 0, "🖼 " + code},
		{strings.Repeat(code, 101), 0, strings.Repeat(fox, 100) + code},
	} {
		if got := string(commentExcerpt(tc.content, true, "", "", tc.limit, nil)); got != tc.want {
			t.Errorf("excerpt of %.50q with limit %d = %.160q, want %.160q", tc.content, tc.limit, got, tc.want)
		}
	}
	for _, tags := range []string{"", "{", `{":blobfox:":"invalid"}`} {
		if got := commentExcerpt(code, false, "activitypub", tags, 10, nil); got != code {
			t.Errorf("invalid remote tags %q rendered %q", tags, got)
		}
	}
	if err := solitudes.System.Emojis.Update(s.db, func(tx *gorm.DB) error {
		return tx.Model(&model.InstanceEmoji{}).Where("code = ?", "blobfox").Update("disabled", true).Error
	}); err != nil {
		t.Fatal(err)
	}
	if got := commentExcerpt(code, true, "", "", 10, nil); got != code {
		t.Errorf("disabled emoji rendered in excerpt: %s", got)
	}
}

func (s *followingTestSite) excerptPage(t *testing.T, path, token string) *goquery.Document {
	t.Helper()
	status, body, _ := s.page(t, "GET", path, token, nil)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if status != 200 || err != nil {
		t.Fatalf("%s returned %d: %v", path, status, err)
	}
	return doc
}

func TestPostgresCommentExcerptIdentityIsolation(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	comments := []publicComment{
		{Content: "@member", MentionTargets: map[string]string{"@member": s.author.ID}},
		{Content: "@member", MentionTargets: map[string]string{"@member": s.reader.ID}},
		{Content: "@member"},
	}
	if err := loadPublicExcerptMentions(s.db, comments); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"@Ada", "@Morgan", "@member"} {
		c := comments[i]
		if got := commentSummaryText(c.Content, c.Markdown, c.MentionProfiles); got != want {
			t.Errorf("comment %d = %q, want %q", i, got, want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	db := s.db.WithContext(ctx)
	if err := loadPublicExcerptMentions(db, comments[2:]); err != nil {
		t.Errorf("an unbound handle should not trigger a lookup: %v", err)
	}
	if err := loadPublicExcerptMentions(db, comments[:1]); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled identity lookup returned %v", err)
	}
}

func TestPostgresPublicCommentExcerptMentions(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			initializeTestEmojis(t)
			s.pages.Get("/", index)
			s.pages.Get("/readers/", readerCircle)
			note := model.Article{Slug: "garden", ObjectType: "Note", TemplateID: solitudes.ArticleTemplateID, AuthorID: &s.author.ID, Content: "Seedlings"}
			actor := model.RemoteActor{ID: "https://social.example/users/rain", PreferredUsername: "rain", Name: "听雨"}
			for _, row := range []any{&note, &actor} {
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			c := model.Comment{ArticleID: &note.ID, AccountID: &s.reader.ID, Markdown: true,
				Content:        "@ada 和 @rain@social.example :blobfox: `@ada`",
				MentionTargets: map[string]string{"@ada": s.author.ID, "@rain@social.example": actor.ID}}
			if err := s.db.Create(&c).Error; err != nil {
				t.Fatal(err)
			}
			// Reusing the old username must never transfer the saved mention.
			if err := s.db.Model(&s.author).Updates(map[string]any{"username": "gardener", "nickname": "小满 <b>"}).Error; err != nil {
				t.Fatal(err)
			}
			now, username := time.Now(), "ada"
			if err := s.db.Create(&model.Account{Username: &username, Nickname: "Another user", Email: "new@example.test", EmailVerifiedAt: &now, Role: model.RoleUser}).Error; err != nil {
				t.Fatal(err)
			}
			check := func(name string, row *goquery.Selection) {
				t.Helper()
				mentions := row.Find(".excerpt-mention")
				if row.Length() != 1 || mentions.Length() != 2 || mentions.First().Text() != "@小满 <b>" ||
					mentions.First().AttrOr("title", "") != "@ada" || mentions.Last().Text() != "@听雨" ||
					mentions.Last().AttrOr("title", "") != "@rain@social.example" ||
					row.Find("a,b").Length() != 0 || row.Find("img.custom-emoji").Length() != 1 || !strings.HasSuffix(strings.TrimSpace(row.Text()), " @ada") {
					markup, _ := goquery.OuterHtml(row)
					t.Errorf("%s: incorrect mention, literal or emoji: %s", name, markup)
				}
			}
			link := `[href="/garden#comment-` + c.ID + `"]`
			home := s.excerptPage(t, "/", "")
			for _, id := range []string{"home-comment-link", "note-comment-link"} {
				check(id, home.Find(`[data-testid="`+id+`"]`+link))
			}
			check("profile", s.excerptPage(t, "/@morgan", "").Find(`[data-testid="public-profile-comment"]`))
			check("reader circle", s.excerptPage(t, "/readers/", "").Find(link).Closest(".circle-feed-item").Find(".circle-feed-excerpt"))
			if err := s.db.Create(&model.CommentReaction{AccountID: &s.author.ID, CommentID: c.ID, Kind: "save"}).Error; err != nil {
				t.Fatal(err)
			}
			check("saved", s.excerptPage(t, savedPostsPath, "author-session").Find(`[data-testid="saved-comment"] a`+link))
			if err := s.db.Model(&s.author).Update("directory_hidden", true).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: actor.ID}).Error; err != nil {
				t.Fatal(err)
			}
			row := s.excerptPage(t, "/", "").Find(`[data-testid="home-comment-link"]` + link)
			if row.Length() != 1 || row.Find(".excerpt-mention").Length() != 0 || !strings.Contains(row.Text(), "@ada 和 @rain@social.example") {
				t.Errorf("hidden or blocked identities visible: %q", row.Text())
			}
		})
	}
}

func TestPostgresCommentExcerptSearchAndSubscription(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Markdown: true, Content: "@old_name **orchard**", MentionTargets: map[string]string{"@old_name": s.author.ID}}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		terms []string
		want  string
	}{
		{[]string{"orchard"}, "@Ada <mark>orchard</mark>"},
		{[]string{"old_name"}, "@<mark>old_name</mark> orchard"},
		{[]string{"old_name", "orchard"}, "@<mark>old_name</mark> <mark>orchard</mark>"},
	} {
		var page searchPage
		if err := newCommentSearch(t.Context(), tc.terms).appendNewer(&page, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if len(page.items) != 1 || page.items[0].CommentID != c.ID || string(page.items[0].Content) != tc.want {
			t.Errorf("search %v: %+v", tc.terms, page.items)
		}
	}
	result, err := (subscription{Scope: "comments", Target: s.post.ID, Format: "json"}).generate()
	if err != nil {
		t.Fatal(err)
	}
	var feed struct {
		Items []struct {
			Title string
			Body  string `json:"content_html"`
		}
	}
	if err := json.Unmarshal([]byte(result.(*feedOutput).body), &feed); err != nil {
		t.Fatal(err)
	}
	if len(feed.Items) != 1 || feed.Items[0].Title != "@Ada orchard" || !strings.Contains(feed.Items[0].Body, "@old_name") {
		t.Errorf("expected display title and original body: %+v", feed.Items)
	}
}
