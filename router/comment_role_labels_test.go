package router

import (
	"bytes"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	html "github.com/gofiber/template/html/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

// roleLabelQueries serves one fediverse reply and one comment left by a
// guest before guest commenting was removed.
type roleLabelQueries struct{ communityFixtureQueries }

func (roleLabelQueries) RecentComments(_ int) []publicComment {
	return []publicComment{
		{ID: "remote", Nickname: "Remote", Role: "fediverse", Content: "From afar", ArticleSlug: "story", ArticleTitle: "Story"},
		{ID: "visitor", Nickname: "Visitor", Role: "guest", Content: "Long ago", ArticleSlug: "story", ArticleTitle: "Story"},
	}
}

func (roleLabelQueries) Comments(_ string, _ int) []*model.Comment {
	return []*model.Comment{
		{ID: "remote", Nickname: "Remote", Source: "activitypub", Content: "From afar"},
		{ID: "visitor", Nickname: "Visitor", Content: "Long ago"},
	}
}

// A reply from the fediverse is labelled as one wherever comments are
// listed. The home page and the topic previews offered only "admin",
// "editor" or "guest", so fediverse replies read as guests.
func TestCommentListsLabelFediverseReplies(t *testing.T) {
	t.Chdir("..")
	previousTranslations, previousSystem := translator.Trans, solitudes.System
	t.Cleanup(func() { translator.Trans, solitudes.System = previousTranslations, previousSystem })
	conf := &model.Config{}
	conf.Site.Domain = "example.test"
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(conf)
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
			render := func(view string, binding viewData) *goquery.Document {
				t.Helper()
				var output bytes.Buffer
				if err := engine.Render(&output, view, binding); err != nil {
					t.Fatal(err)
				}
				doc, err := goquery.NewDocumentFromReader(&output)
				if err != nil {
					t.Fatal(err)
				}
				return doc
			}
			want := map[string]string{"Remote": tr.T("role_fediverse"), "Visitor": tr.T("role_guest")}
			check := func(where string, entries *goquery.Selection) {
				t.Helper()
				if entries.Length() != 2 {
					t.Fatalf("%s: %d comments, want 2", where, entries.Length())
				}
				entries.Each(func(_ int, entry *goquery.Selection) {
					name := "Visitor"
					if strings.Contains(entry.Text(), "Remote") {
						name = "Remote"
					}
					if label := strings.TrimSpace(entry.Find(".comment-role").Text()); label != want[name] {
						t.Errorf("%s: %s labelled %q, want %q", where, name, label, want[name])
					}
				})
			}
			home := render("site/index", viewData{"Tr": tr, "tr": tr, "Conf": conf, "Theme": viewData{}, "Path": "/", "Data": viewData{}, "Queries": roleLabelQueries{}})
			check("home", home.Find(`[data-testid="home-recent-comment"]`))
			topic := &model.Article{ID: "topic", Slug: "topic", Content: "A note", RawTags: "Topic"}
			list := render("site/article_list_entry", viewData{"article": topic, "tr": tr, "Conf": conf, "Queries": roleLabelQueries{}})
			check("topic preview", list.Find(`[data-testid="topic-comment"]`))
		})
	}
}
