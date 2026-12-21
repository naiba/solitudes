package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

func TestFolioEditorialRendersLeadSixRecentAndIndependentRecommendations(t *testing.T) {
	t.Chdir("..")
	previousSystem, previousEngine, previousTranslations := solitudes.System, globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() {
		solitudes.System, globalDynamicEngine.engine, translator.Trans = previousSystem, previousEngine, previousTranslations
	})
	config := &model.Config{}
	config.Site.Theme, config.Admin.Theme = "folio", "default"
	config.Site.SpaceName, config.Site.Domain = "Test Journal", "example.test"
	intro, err := os.ReadFile("e2e/fixtures/custom-home-introduction.html")
	if err != nil {
		t.Fatal(err)
	}
	config.Site.ThemeConfig = map[string]interface{}{"folio.hometopcontent": string(intro)}
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
	if err := LoadTemplates(); err != nil {
		t.Fatal(err)
	}
	app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
	var articles []*model.Article
	app.Use(trans)
	app.Get("/", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		var recommendations []*model.Article
		if len(articles) > 1 {
			recommendations = articles[1:min(3, len(articles))]
		}
		binding := injectSiteData(writer, httpRequest, viewData{})
		binding["Queries"] = editorialFixtureQueries{articles: articles, pool: recommendations}
		return renderPage(writer, httpRequest, http.StatusOK, "site/index", binding)
	})
	for _, count := range []int{0, 1, 2, 3, 4, 5, 6, 8, 9} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			articles = nil
			for i := 0; i < count; i++ {
				articles = append(articles, &model.Article{Slug: fmt.Sprintf("story-%d", i), Title: fmt.Sprintf("Story %d", i)})
			}
			resp, err := testRequest(app, httptest.NewRequest("GET", "/", nil))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != 200 {
				t.Fatalf("render: %d %s", resp.StatusCode, body)
			}
			html := string(body)
			masthead, custom, stories := strings.Index(html, `data-testid="folio-masthead"`), strings.Index(html, `data-testid="home-top-content"`), strings.Index(html, `data-testid="folio-frontpage"`)
			if masthead < 0 || custom <= masthead || (count > 0 && stories <= custom) {
				t.Error("expected masthead, custom introduction, then stories")
			}
			if !strings.Contains(html, "beds.reduce(") || !strings.Contains(html, `href="https://garden.example/guide"`) {
				t.Error("custom script/link should render unchanged")
			}
			if got := strings.Count(html, `data-testid="folio-story"`); got != min(7, count) {
				t.Fatalf("rendered %d chronological stories, want %d", got, min(7, count))
			}
			for i, article := range articles {
				want := 0
				if i < 7 {
					want++
				}
				if i > 0 && i < 3 {
					want++
				}
				if strings.Count(html, `data-story-slug="`+article.Slug+`"`) != want {
					t.Errorf("%s occurrence count, want %d", article.Slug, want)
				}
			}
			if got := strings.Count(html, `data-testid="folio-recommendation"`); got != max(0, min(2, count-1)) {
				t.Errorf("recommendation count = %d", got)
			}
			if count == 0 && strings.Contains(html, `data-testid="folio-frontpage"`) {
				t.Error("empty front page should not reserve columns")
			}
			if count == 1 && !strings.Contains(html, "journal-front-single") {
				t.Error("single story should span the front page")
			}
		})
	}
}

// One thing stands under the Folio nameplate: the owner's introduction when
// there is one, otherwise the site description. With both printed (the
// description under the name, the introduction in a band below the dateline)
// the front page opened with two greetings and the lead story half a screen down.
func TestFolioMastheadCarriesOneLineUnderTheNameplate(t *testing.T) {
	t.Chdir("..")
	previousSystem, previousEngine, previousTranslations := solitudes.System, globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() {
		solitudes.System, globalDynamicEngine.engine, translator.Trans = previousSystem, previousEngine, previousTranslations
	})
	const description = "Notes on software and remote work"
	const introduction = `<div id="owner-introduction">Hi, I am the owner.</div>`
	for name, tc := range map[string]struct {
		introduction                interface{}
		wantIntroduction, wantMotto int
	}{
		"an introduction replaces the description":   {introduction, 1, 0},
		"without one the description is the motto":   {"", 0, 1},
		"a blank introduction counts as none at all": {"  \n", 0, 1},
		"a setting that was never saved":             {nil, 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			config := &model.Config{}
			config.Site.Theme, config.Admin.Theme = "folio", "default"
			config.Site.SpaceName, config.Site.SpaceDesc, config.Site.Domain = "Test Journal", description, "example.test"
			config.Site.ThemeConfig = map[string]interface{}{}
			if tc.introduction != nil {
				config.Site.ThemeConfig["folio.hometopcontent"] = tc.introduction
			}
			solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
			if err := LoadTemplates(); err != nil {
				t.Fatal(err)
			}
			app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
			app.Use(trans)
			app.Get("/", func(writer http.ResponseWriter, httpRequest *http.Request) error {
				binding := injectSiteData(writer, httpRequest, viewData{})
				if tc.introduction == nil {
					binding["Theme"] = viewData{}
				}
				binding["Queries"] = editorialFixtureQueries{articles: []*model.Article{{Slug: "story", Title: "Story"}}}
				return renderPage(writer, httpRequest, http.StatusOK, "site/index", binding)
			})
			resp, err := testRequest(app, httptest.NewRequest("GET", "/", nil))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			doc, err := goquery.NewDocumentFromReader(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			masthead := doc.Find(`[data-testid="folio-masthead"]`)
			if masthead.Length() != 1 {
				t.Fatalf("%d mastheads", masthead.Length())
			}
			if text := masthead.Text(); strings.Contains(text, "%!") || strings.Contains(text, "<nil>") {
				t.Errorf("the masthead prints a formatting slip: %q", text)
			}
			// The introduction stands inside the masthead, straight after the name.
			if got := masthead.Find(`h1 + [data-testid="home-top-content"] #owner-introduction`).Length(); got != tc.wantIntroduction {
				t.Errorf("%d introductions under the nameplate, want %d", got, tc.wantIntroduction)
			}
			if got := doc.Find(`[data-testid="home-top-content"]`).Length(); got != tc.wantIntroduction {
				t.Errorf("%d introductions on the page, want %d", got, tc.wantIntroduction)
			}
			motto := masthead.Find("h1 + p")
			if motto.Length() != tc.wantMotto {
				t.Errorf("%d mottoes under the nameplate, want %d", motto.Length(), tc.wantMotto)
			}
			if tc.wantMotto == 1 && strings.TrimSpace(motto.Text()) != description {
				t.Errorf("motto %q, want the site description", motto.Text())
			}
			// The description is still there for search engines, and nowhere else in the page.
			if got := doc.Find(`meta[name="description"]`).AttrOr("content", ""); got != description {
				t.Errorf("meta description %q", got)
			}
			if got := strings.Count(doc.Find("#main-content").Text(), description); got != tc.wantMotto {
				t.Errorf("the description is printed %d times in the page, want %d", got, tc.wantMotto)
			}
		})
	}
}

type editorialFixtureQueries struct{ articles, pool []*model.Article }

// The lead story is the newest piece; it carries the same view and comment
// counts as every listed story in both themes.
func TestHomeLeadStoryShowsViewAndCommentCounts(t *testing.T) {
	t.Chdir("..")
	previousSystem, previousEngine, previousTranslations := solitudes.System, globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() {
		solitudes.System, globalDynamicEngine.engine, translator.Trans = previousSystem, previousEngine, previousTranslations
	})
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			config := &model.Config{}
			config.Site.Theme, config.Admin.Theme = theme, "default"
			config.Site.SpaceName, config.Site.Domain = "Test Journal", "example.test"
			solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
			if err := LoadTemplates(); err != nil {
				t.Fatal(err)
			}
			app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
			app.Use(trans)
			lead := &model.Article{Slug: "lead-story", Title: "Lead story", ReadNum: 4321, CommentNum: 87}
			app.Get("/", func(writer http.ResponseWriter, httpRequest *http.Request) error {
				binding := injectSiteData(writer, httpRequest, viewData{})
				binding["Queries"] = editorialFixtureQueries{articles: []*model.Article{lead}}
				return renderPage(writer, httpRequest, http.StatusOK, "site/index", binding)
			})
			resp, err := testRequest(app, httptest.NewRequest("GET", "/", nil))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			doc, err := goquery.NewDocumentFromReader(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if theme == "indie" {
				// Indie has no lead story: every entry of the stream carries its
				// counts on the line of facts above the title.
				facts := doc.Find(".stream-entry .entry-meta").First()
				views, comments := facts.Find(`[aria-label="Views"]`), facts.Find(`[aria-label="Comments"]`)
				if views.Length() != 1 || comments.Length() != 1 || !strings.Contains(views.Text(), "4321") || !strings.Contains(comments.Text(), "87") {
					t.Fatalf("entry facts = %q, want labelled views 4321 and comments 87", strings.Join(strings.Fields(facts.Text()), " "))
				}
				return
			}
			stats := doc.Find(`[data-testid="home-lead-stats"]`)
			if theme == "cactus" {
				stats = doc.Find(".home-articles-section .post-item:first-child .post-title-row small")
			}
			if stats.Length() != 1 {
				t.Fatalf("lead stats count = %d, want 1", stats.Length())
			}
			text := strings.Join(strings.Fields(stats.Text()), " ")
			if !strings.Contains(text, "4321") || !strings.Contains(text, "87") {
				t.Fatalf("lead stats text = %q, want views 4321 and comments 87", text)
			}
			if stats.Find(".fa-eye").Length() != 1 || stats.Find(".fa-comment-dots").Length() != 1 {
				t.Fatal("lead stats should mark views and comments with their icons")
			}
		})
	}
}

func (q editorialFixtureQueries) Articles(order string, count int, filters ...string) []*model.Article {
	if len(filters) > 0 && filters[0] == "tag" {
		return nil
	}
	if order == "reads" {
		return q.pool
	}
	return q.articles[:min(count, len(q.articles))]
}

func (q editorialFixtureQueries) Users(_ string, _ int) []readerCircleMember { return nil }
func (q editorialFixtureQueries) RecentComments(_ int) []publicComment       { return nil }

func TestTOCHeadingCount(t *testing.T) {
	root := &model.ArticleTOC{Title: "Root"}
	child := &model.ArticleTOC{Title: "Child", Parent: root}
	root.SubTitles = []*model.ArticleTOC{nil, child}
	child.SubTitles = []*model.ArticleTOC{{Title: "Grandchild", Parent: child}}
	if got := tocHeadingCount([]*model.ArticleTOC{nil, root}); got != 3 {
		t.Fatalf("nested headings including parent pointers = %d, want 3", got)
	}
	tree := []*model.ArticleTOC{nil, root}
	limited := tocThroughDepth(tree, 2)
	if len(limited) != 1 || len(limited[0].SubTitles) != 1 || limited[0].SubTitles[0].Title != "Child" || tocHeadingCount(limited) != 2 {
		t.Fatalf("unexpected outline at depth two: %+v", limited)
	}
	if tocHeadingCount(tree) != 3 || tocHeadingCount(tocThroughDepth(tree, 0)) != 0 || tocHeadingCount(tocThroughDepth(nil, 3)) != 0 {
		t.Fatal("truncation changed the original tree or included headings at zero depth")
	}
	if got := tocHeadingCount(nil); got != 0 {
		t.Fatalf("empty headings = %d, want 0", got)
	}
}

// Authors often number their own headings ("1. 工作台", "二、设计"). The
// outline then read "2.1. 1. 工作台": its own counter in front of theirs.
func TestTOCSelfNumbered(t *testing.T) {
	outline := func(titles ...string) []*model.ArticleTOC {
		root := &model.ArticleTOC{Title: titles[0]}
		for _, title := range titles[1:] {
			root.SubTitles = append(root.SubTitles, &model.ArticleTOC{Title: title, Parent: root})
		}
		return []*model.ArticleTOC{nil, root}
	}
	for name, tc := range map[string]struct {
		titles []string
		want   bool
	}{
		"arabic numbers on nested headings":  {[]string{"设计理念", "1. 工作台", "2. workflow"}, true},
		"chinese ordinals":                   {[]string{"一、背景", "方案"}, true},
		"bracketed ordinals":                 {[]string{"概述", "（二）实现", "(3) 测试"}, true},
		"chapter ordinals":                   {[]string{"第一章 开始", "后记"}, true},
		"enumeration with a pause mark":      {[]string{"1、安装", "2、配置"}, true},
		"plain headings":                     {[]string{"v0 到 v1", "设计理念", "总结"}, false},
		"a year is not a number of order":    {[]string{"2000 年观测记录", "3D 打印", "1.2 版本更新", "10x engineers"}, false},
		"a decimal is not a number of order": {[]string{"Results", "0.12.0 新增的图表"}, false},
	} {
		if got := tocSelfNumbered(outline(tc.titles...)); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if tocSelfNumbered(nil) {
		t.Error("an empty outline is not self-numbered")
	}
}
