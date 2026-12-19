package router

import (
	"bytes"
	"net/url"
	"strings"
	"testing"
	"time"

	html "github.com/gofiber/template/html/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
	"github.com/naiba/solitudes/pkg/webmention"
)

// Every site theme marks an article up as an h-entry: a site we send a
// Webmention to reads the author, the text and the date from our page. Cactus
// and Folio had no microformats, so receivers showed a bare mention.
func TestThemeArticlesAreReadableByWebmentionReceivers(t *testing.T) {
	t.Chdir("..")
	previous := translator.Trans
	t.Cleanup(func() { translator.Trans = previous })
	previousSystem := solitudes.System
	t.Cleanup(func() { solitudes.System = previousSystem })
	const target = "https://other.example/their-post"
	username := "ada"
	author := model.Account{ID: "8d1c5e0a-1111-4222-8333-944455556666", Nickname: "Ada", Username: &username, Role: model.RoleAdmin}
	published := time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)
	story := &model.Article{ID: "story", Slug: "replying-elsewhere", Title: "Replying elsewhere", Version: 1,
		Content: "I read [their post](" + target + ") and agree.", Author: author, AuthorID: &author.ID, RawTags: "web"}
	story.CreatedAt, story.UpdatedAt = published, published
	story.SibilingArticle = &model.SibilingArticle{}
	articleURL := "https://example.test/replying-elsewhere"
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			translator.Reload(theme, "default")
			catalog, _ := translator.Trans.GetTranslator("en")
			tr := &translator.Translator{Translator: catalog, Trans: catalog}
			engine := html.New("resource/themes/site/"+theme+"/templates", ".html")
			setFuncMap(engine)
			if err := engine.Load(); err != nil {
				t.Fatal(err)
			}
			conf := &model.Config{}
			conf.Site.Domain = "example.test"
			solitudes.System = (&solitudes.SysVariable{}).WithConfig(conf)
			queries := articleLinkQueries{article: story, topic: story, comment: &model.Comment{ID: "comment", Article: story}}
			data := viewData{"article": story, "preview_content": story.ContentFor(nil, nil), "navigation": pageNavigation{}, "comment_navigation": pageNavigation{}}
			binding := viewData{"Tr": tr, "Conf": conf, "Theme": viewData{}, "Path": "/replying-elsewhere", "Data": data,
				"Queries": queries, "article": story, "tr": tr, "OgType": "article"}
			var page bytes.Buffer
			if err := engine.Render(&page, "site/article", binding); err != nil {
				t.Fatal(err)
			}
			source, _ := url.Parse(articleURL)
			mention := webmention.Inspect(page.Bytes(), source, target)
			if mention == nil {
				t.Fatal("the page does not link to the target")
			}
			if mention.AuthorName != "Ada" || mention.AuthorURL != "https://example.test/@ada" {
				t.Errorf("author %q %q", mention.AuthorName, mention.AuthorURL)
			}
			if !strings.Contains(mention.Content, "agree") || strings.Contains(mention.Content, "Replying elsewhere") {
				t.Errorf("content %q", mention.Content)
			}
			if mention.Published == nil || !mention.Published.Equal(published) {
				t.Errorf("published %v", mention.Published)
			}
			if mention.URL != articleURL {
				t.Errorf("url %q", mention.URL)
			}
		})
	}
}
