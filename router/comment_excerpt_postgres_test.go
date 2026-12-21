//go:build postgres_test

package router

import (
	"strings"
	"testing"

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
			load := func(path string) *goquery.Document {
				t.Helper()
				status, body, _ := s.page(t, "GET", path, "", nil)
				doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
				if status != 200 || err != nil {
					t.Fatalf("%s returned %d: %v", path, status, err)
				}
				return doc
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
			home := load("/")
			for _, link := range []string{"home-comment-link", "note-comment-link"} {
				rows := home.Find(`[data-testid="` + link + `"]`)
				checkLocal(link, rows.Filter(`[href="/beep?thread=`+local.ID+`#comment-`+local.ID+`"]`))
				other := rows.Filter(`[href$="#comment-` + remote.ID + `"]`)
				img := other.Find("img.custom-emoji")
				if other.Length() != 1 || strings.TrimSpace(other.Text()) != shark || img.Length() != 1 || img.AttrOr("alt", "") != fox ||
					img.AttrOr("src", "") != proxiedImageURL("https://remote.example/fox.png") {
					t.Errorf("%s did not use only the remote object's emoji: %q (%d images)", link, other.Text(), img.Length())
				}
			}
			checkLocal("profile", load("/@morgan").Find(`[data-testid="public-profile-comment"]`))
			// The feed also contains article excerpts. Assert this comment by its permalink.
			circleComment := load("/readers/").Find(`[href="/beep?thread=` + local.ID + `#comment-` + local.ID + `"]`).Closest(".circle-feed-item")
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
		if got := string(commentExcerpt(tc.content, true, "", "", tc.limit)); got != tc.want {
			t.Errorf("excerpt of %.50q with limit %d = %.160q, want %.160q", tc.content, tc.limit, got, tc.want)
		}
	}
	for _, tags := range []string{"", "{", `{":blobfox:":"invalid"}`} {
		if got := commentExcerpt(code, false, "activitypub", tags, 10); got != code {
			t.Errorf("invalid remote tags %q rendered %q", tags, got)
		}
	}
	if err := solitudes.System.Emojis.Update(s.db, func(tx *gorm.DB) error {
		return tx.Model(&model.InstanceEmoji{}).Where("code = ?", "blobfox").Update("disabled", true).Error
	}); err != nil {
		t.Fatal(err)
	}
	if got := commentExcerpt(code, true, "", "", 10); got != code {
		t.Errorf("disabled emoji rendered in excerpt: %s", got)
	}
}
