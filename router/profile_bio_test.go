package router

import (
	"bytes"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	html "github.com/gofiber/template/html/v2"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"

	"github.com/PuerkitoBio/goquery"
)

func TestProfileBioLinks(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		urls       []string
		labels     []string
	}{
		{"plain", "A writer & reader", nil, nil},
		{"multiple", "Blog: https://example.com/posts?a=1&b=2 and http://example.org", []string{"https://example.com/posts?a=1&b=2", "http://example.org"}, []string{"example.com/posts?a=1&b=2", "example.org"}},
		{"punctuation", "主页：https://example.com。 (https://example.org/path).", []string{"https://example.com", "https://example.org/path"}, []string{"example.com", "example.org/path"}},
		{"balanced parentheses", "https://example.com/wiki/Go_(language)", []string{"https://example.com/wiki/Go_(language)"}, []string{"example.com/wiki/Go_(language)"}},
		{"HTML stays text", `<img src=x onerror=alert(1)> <script>alert(1)</script> https://example.com/`, []string{"https://example.com/"}, []string{"example.com"}},
		{"unsafe schemes", "javascript:alert(1) data:text/html,hello ftp://example.com", nil, nil},
		{"invalid HTTP", "https:// http:///path https://user:secret@example.com", nil, nil},
		{"uppercase", "HTTPS://EXAMPLE.COM/path#anchor", []string{"HTTPS://EXAMPLE.COM/path#anchor"}, []string{"EXAMPLE.COM/path#anchor"}},
		{"unicode", "https://例子.测试/文章，欢迎", []string{"https://例子.测试/文章"}, []string{"例子.测试/文章"}},
		{"punycode and www", "Podcast https://xn--9p9h.fm and https://www.example.com/a", []string{"https://xn--9p9h.fm", "https://www.example.com/a"}, []string{"🤡.fm", "example.com/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(profileBio(tc.text))))
			if err != nil {
				t.Fatal(err)
			}
			wantText := tc.text
			for i := range tc.urls {
				wantText = strings.Replace(wantText, tc.urls[i], tc.labels[i], 1)
			}
			if doc.Find("body").Text() != wantText {
				t.Fatalf("changed description: %q", doc.Find("body").Text())
			}
			if doc.Find("script,img,iframe,svg").Length() != 0 {
				t.Fatal("description became executable HTML")
			}
			links := doc.Find("a")
			if links.Length() != len(tc.urls) {
				t.Fatalf("links=%d want %d: %s", links.Length(), len(tc.urls), profileBio(tc.text))
			}
			links.Each(func(i int, a *goquery.Selection) {
				parsed, err := url.Parse(a.AttrOr("href", ""))
				if err != nil {
					t.Fatal(err)
				}
				if parsed.Path != "/r/go" || parsed.Host != "" {
					t.Fatalf("bypassed redirect: %s", parsed)
				}
				decoded, err := base64.URLEncoding.DecodeString(parsed.Query().Get("url"))
				if err != nil || string(decoded) != tc.urls[i] {
					t.Fatalf("redirect destination %q: %v", decoded, err)
				}
				if a.Text() != tc.labels[i] || a.AttrOr("rel", "") != "nofollow ugc noopener noreferrer" {
					t.Fatalf("label %q, want %q, or missing untrusted-link protection", a.Text(), tc.labels[i])
				}
			})
		})
	}
}

func TestProfileBioThemeRendering(t *testing.T) {
	t.Chdir("..")
	previous := translator.Trans
	t.Cleanup(func() { translator.Trans = previous })
	for _, theme := range []string{"cactus", "folio", "indie"} {
		translator.Reload(theme, "default")
		tr, _ := translator.Trans.GetTranslator("en")
		engine := html.New("resource/themes/site/"+theme+"/templates", ".html")
		setFuncMap(engine)
		if err := engine.Load(); err != nil {
			t.Fatal(err)
		}
		bio := `<img src=x onerror=alert(1)> Homepage: https://example.com/?a=1&b=2`
		profile := model.Account{ID: "reader", Nickname: "Reader", Bio: bio, Role: model.RoleUser}
		reader := viewData{"ID": profile.ID, "Nickname": profile.Nickname, "Role": profile.Role, "Bio": bio, "CreatedAt": profile.CreatedAt, "CommentCount": int64(1), "PostCount": int64(0), "Latest": profile.CreatedAt, "TotalPosts": int64(0), "TotalComments": int64(1)}
		for _, view := range []string{"site/user_profile", "site/reader_circle"} {
			t.Run(theme+"/"+view, func(t *testing.T) {
				var output bytes.Buffer
				data := viewData{"Tr": &translator.Translator{Translator: tr, Trans: tr}, "Conf": &model.Config{}, "Path": "/readers/", "Theme": viewData{}, "Data": viewData{"profile": profile, "introduction_html": profileIntroductionHTML(&profile), "reader_count": int64(1), "active": []viewData{reader}, "latest": []viewData{reader}, "page": 1, "navigation": pageNavigation{Page: 1}, "articles_navigation": pageNavigation{Page: 1}, "comments_navigation": pageNavigation{Page: 1}}}
				if err := engine.Render(&output, view, data); err != nil {
					t.Fatal(err)
				}
				doc, err := goquery.NewDocumentFromReader(&output)
				if err != nil {
					t.Fatal(err)
				}
				// The profile page shows the whole introduction rendered from
				// Markdown; the reader circle its first paragraph as text with
				// linked addresses, sent through the redirect page.
				if view == "site/user_profile" {
					full := doc.Find(`[data-testid="public-profile-bio"]`)
					if full.Length() != 1 || !strings.Contains(full.Text(), "<img src=x onerror=alert(1)>") || full.Find("img,script").Length() != 0 {
						t.Fatalf("unsafe or missing introduction: %s", full.Text())
					}
					if link := full.Find("a"); link.Length() != 1 || link.AttrOr("href", "") != "https://example.com/?a=1&b=2" {
						t.Fatalf("introduction link: %d %q", link.Length(), link.AttrOr("href", ""))
					}
					return
				}
				bios := doc.Find(`[data-testid="reader-circle-bio"]`)
				if bios.Length() != 2 {
					t.Fatalf("bios=%d want 2", bios.Length())
				}
				bios.Each(func(_ int, s *goquery.Selection) {
					if s.Text() != `<img src=x onerror=alert(1)> Homepage: example.com/?a=1&b=2` || s.Find("img,script").Length() != 0 || s.Find("a").Length() != 1 {
						t.Fatalf("unsafe or missing bio: %s", s.Text())
					}
					if s.Find("a").AttrOr("href", "") != externalLink("https://example.com/?a=1&b=2") {
						t.Fatal("bio bypassed redirect")
					}
				})
			})
		}
	}
}

func TestProfileIntroductionLinksAreDirectAndNofollow(t *testing.T) {
	rendered := string(profileIntroductionHTML(&model.Account{ID: "reader", Bio: "See [my site](https://reader.example/) <script>alert(1)</script>"}))
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rendered))
	if err != nil {
		t.Fatal(err)
	}
	link := doc.Find("a")
	if link.Length() != 1 || link.AttrOr("href", "") != "https://reader.example/" || !strings.Contains(link.AttrOr("rel", ""), "nofollow") {
		t.Fatalf("introduction link: %s", rendered)
	}
	if doc.Find("script").Length() != 0 {
		t.Fatalf("introduction kept a script: %s", rendered)
	}
}

func TestProfileLinkLabelReadsAsHostAndPath(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/example":        "github.com/example",
		"https://mastodon.social/@example/": "mastodon.social/@example",
		"http://example.com/":               "example.com",
		"https://example.com/search?q=go":   "example.com/search?q=go",
		"not a url":                         "not a url",
	} {
		if got := profileLinkLabel(raw); got != want {
			t.Errorf("profileLinkLabel(%q) = %q, want %q", raw, got, want)
		}
	}
}
