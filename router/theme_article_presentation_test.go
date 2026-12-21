package router

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	html "github.com/gofiber/template/html/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

// Renders the real article template of each site theme around one article.
func renderThemeArticle(t *testing.T, theme string, story *model.Article) *goquery.Document {
	t.Helper()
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
	if story.SibilingArticle == nil {
		story.SibilingArticle = &model.SibilingArticle{}
	}
	comment := &model.Comment{ID: "comment", Article: story, Version: 1, Content: "Comment text"}
	queries := articleLinkQueries{article: story, note: story, comment: comment}
	data := viewData{"article": story, "preview_content": story.ContentFor(nil, nil), "can_read_history": true, "navigation": pageNavigation{}, "comment_navigation": pageNavigation{}}
	binding := viewData{"Tr": tr, "Conf": conf, "Theme": viewData{}, "Path": "/" + story.Slug, "Data": data, "Queries": queries, "article": story, "tr": tr, "OgType": "article"}
	var output bytes.Buffer
	if err := engine.Render(&output, "site/article", binding); err != nil {
		t.Fatal(err)
	}
	doc, err := goquery.NewDocumentFromReader(&output)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestThemeArticlePresentation(t *testing.T) {
	t.Chdir("..")
	previous := translator.Trans
	t.Cleanup(func() { translator.Trans = previous })
	previousSystem := solitudes.System
	t.Cleanup(func() { solitudes.System = previousSystem })
	published := time.Date(2026, 2, 20, 9, 0, 0, 0, time.UTC)
	author := model.Account{ID: "author-account", Nickname: "Ada"}
	editor := model.Account{ID: "editor-account", Nickname: "Lin"}
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			// "By Ada, last edited by Ada" says nothing: only another hand is credited.
			t.Run("the last editor is named only when it is someone else", func(t *testing.T) {
				for name, tc := range map[string]struct {
					editor model.Account
					want   int
				}{"edited by its author": {author, 0}, "edited by another": {editor, 1}, "never edited": {model.Account{}, 0}} {
					story := &model.Article{ID: "story", Slug: "story", Title: "Story", Content: "Article text", Version: 2,
						Author: author, UpdatedBy: tc.editor, CreatedAt: published, UpdatedAt: published.Add(48 * time.Hour)}
					credit := renderThemeArticle(t, theme, story).Find(`[data-testid="article-updated-by"]`)
					if credit.Length() != tc.want {
						t.Errorf("%s: %d editor credits, want %d", name, credit.Length(), tc.want)
					}
					if tc.want == 1 && !strings.Contains(credit.Text(), "Lin") {
						t.Errorf("%s: credit %q does not name the editor", name, credit.Text())
					}
				}
			})
			// Indie shows the author's headings verbatim. Cactus and Folio
			// number plain headings but never add a second set of numbers.
			t.Run("the outline preserves titles and links with theme-specific numbering", func(t *testing.T) {
				for name, tc := range map[string]struct {
					headings   []string
					autoNumber bool
				}{
					"plain headings":   {[]string{"Why", "How", "What next"}, theme != "indie"},
					"numbered by hand": {[]string{"1. 工作台", "2. workflow", "3. 办公室"}, false},
				} {
					story := &model.Article{ID: "story", Slug: "story", Title: "Story", Content: "Article text", Version: 1, Author: author, CreatedAt: published, UpdatedAt: published}
					for i, heading := range tc.headings {
						story.Toc = append(story.Toc, &model.ArticleTOC{Title: heading, Slug: "section-" + strconv.Itoa(i+1), Level: 2})
					}
					// Cactus prints the outline twice: beside the article and in the phone menu.
					outlines := renderThemeArticle(t, theme, story).Find(`[data-testid="article-toc"]`)
					wantOutlines := 1
					if theme == "cactus" {
						wantOutlines = 2
					}
					if outlines.Length() != wantOutlines {
						t.Fatalf("%s: %d outlines, want %d", name, outlines.Length(), wantOutlines)
					}
					outlines.Each(func(_ int, outline *goquery.Selection) {
						links := outline.Find("a.toc-link")
						if links.Length() != len(tc.headings) {
							t.Fatalf("%s: %d links, want %d", name, links.Length(), len(tc.headings))
						}
						links.Each(func(i int, link *goquery.Selection) {
							want := story.Toc[i]
							if link.AttrOr("href", "") != "#"+want.Slug || link.Find(".toc-text").Text() != want.Title {
								t.Errorf("%s: link %d should point to #%s and preserve %q", name, i, want.Slug, want.Title)
							}
							counter := link.Find(".toc-number")
							if tc.autoNumber {
								if counter.Length() != 1 || counter.Text() != strconv.Itoa(i+1)+"." {
									t.Errorf("%s: unexpected counter %q on %q", name, counter.Text(), want.Title)
								}
							} else if counter.Length() != 0 || strings.TrimSpace(link.Text()) != want.Title {
								t.Errorf("%s: unexpected numbering on %q", name, link.Text())
							}
						})
					})
				}
			})
		})
	}
	// A note is a few lines; Folio sets it without the drop cap of a full piece.
	t.Run("folio marks a note", func(t *testing.T) {
		for name, tc := range map[string]struct {
			tags string
			want bool
		}{"a note": {"Note", true}, "an article": {"Article", false}} {
			story := &model.Article{ID: "story", Slug: "story", Title: "Story", Content: "Short text", Version: 1, Author: author, ObjectType: tc.tags, CreatedAt: published, UpdatedAt: published}
			if got := renderThemeArticle(t, "folio", story).Find(`[data-testid="site-article"]`).HasClass("folio-note"); got != tc.want {
				t.Errorf("%s: note class %v, want %v", name, got, tc.want)
			}
		}
	})
}
