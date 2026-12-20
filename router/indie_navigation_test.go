package router

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/PuerkitoBio/goquery"
	html "github.com/gofiber/template/html/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

func TestIndieNavigationMarksOnePageOrParentSection(t *testing.T) {
	t.Chdir("..")
	previous := translator.Trans
	t.Cleanup(func() { translator.Trans = previous })
	translator.Reload("indie", "default")
	catalog, _ := translator.Trans.GetTranslator("en")
	tr := &translator.Translator{Translator: catalog, Trans: catalog}
	engine := html.New("resource/themes/site/indie/templates", ".html")
	setFuncMap(engine)
	if err := engine.Load(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("resource/themes/site/indie/metadata.json")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct{ Config viewData }
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	menu := meta.Config["indie.headermenus"].([]any)
	story := &model.Article{TemplateID: solitudes.ArticleTemplateID, Slug: "writing"}
	note := &model.Article{TemplateID: solitudes.ArticleTemplateID, RawTags: "Topic"}
	for _, tc := range []struct {
		path, extra string
		data        viewData
		href, state string
	}{
		{"/", "", nil, "/", "page"},
		{"/posts/", "", viewData{"archive_base": "/posts/"}, "/posts/", "page"},
		{"/posts/2/", "", viewData{"archive_base": "/posts/"}, "/posts/", "location"},
		{"/writing", "", viewData{"article": story}, "/posts/", "location"},
		{"/writing/v1", "", viewData{"article": story}, "/posts/", "location"},
		{"/writing/compare/v1...v2", "", viewData{"article": *story, "comparison": true}, "/posts/", "location"},
		{"/writing", "/posts/", viewData{"article": story}, "/posts/", "location"},
		{"/posts/", "/posts/", viewData{"archive_base": "/posts/"}, "/posts/", "page"},
		{"/writing", "/writing", viewData{"article": story}, "/writing", "page"},
		{"/writing", "https://example.com/writing", viewData{"article": story}, "/posts/", "location"},
		{"/series", "", viewData{"article": &model.Article{IsBook: true}}, "/books/", "location"},
		{"/chapter", "", viewData{"article": &model.Article{Book: story}}, "/books/", "location"},
		{"/unlisted-parent", "", viewData{"article": &model.Article{BookRefer: &story.ID}}, "/posts/", "location"},
		{"/books/3/", "", viewData{"archive_base": "/books/"}, "/books/", "location"},
		{"/tags/Go%2FWeb/", "", viewData{"archive_base": "/tags/Go%2FWeb/"}, "/tags/", "location"},
		{"/tags/Topic/", "/tags/Topic", viewData{"archive_base": "/tags/Topic/"}, "/tags/Topic", "page"},
		{"/tags/Topic/2/", "/tags/Topic", viewData{"archive_base": "/tags/Topic/"}, "/tags/Topic", "location"},
		{"/note", "/tags/Topic/", viewData{"article": note}, "/tags/Topic/", "location"},
		{"/note", "", viewData{"article": note}, "/tags/", "location"},
		{"/@author", "", viewData{"profile": model.Account{ID: "author"}}, "/readers/", "location"},
		{"/account/oidc/clients", "", nil, "/account", "location"},
		{"/accounting", "", nil, "", ""},
		{"/about", "", viewData{"article": &model.Article{TemplateID: solitudes.PageTemplateID}}, "", ""},
		{"/missing", "", nil, "", ""},
	} {
		t.Run(tc.path+" "+tc.extra, func(t *testing.T) {
			links := menu
			if tc.extra != "" {
				links = append(links, viewData{"link": tc.extra, "name": "Custom"})
			}
			binding := viewData{"Tr": tr, "Conf": &model.Config{}, "Theme": viewData{"indie.headermenus": links},
				"Path": tc.path, "Data": tc.data, "Account": &model.Account{ID: "reader"}}
			var out bytes.Buffer
			if err := engine.Render(&out, "site/menu", binding); err != nil {
				t.Fatal(err)
			}
			doc, err := goquery.NewDocumentFromReader(&out)
			if err != nil {
				t.Fatal(err)
			}
			current := doc.Find(".site-nav a[aria-current]")
			if tc.state == "" {
				if current.Length() != 0 {
					t.Fatalf("unrelated page selected %q", current.Text())
				}
				return
			}
			if current.Length() != 1 || current.AttrOr("href", "") != tc.href || current.AttrOr("aria-current", "") != tc.state {
				t.Errorf("got %d selected links, first %q (%s), want only %q (%s)", current.Length(),
					current.AttrOr("href", ""), current.AttrOr("aria-current", ""), tc.href, tc.state)
			}
		})
	}
}
