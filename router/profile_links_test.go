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

// Every link to a member's page goes through profilePath: /@username when
// the member chose one, /users/ID otherwise. Links built from the ID alone
// skipped the username the member chose.
func TestProfilePathOfEveryAccountShape(t *testing.T) {
	name := "reader_one"
	for _, tc := range []struct {
		value any
		want  string
	}{
		{publicComment{AccountID: "id-1", Username: &name}, "/@reader_one"},
		{publicComment{AccountID: "id-1"}, "/users/id-1"},
		{publicComment{}, ""},
		{readerCircleActivity{AccountID: "id-2", Username: &name}, "/@reader_one"},
		{readerCircleActivity{AccountID: "id-2"}, "/users/id-2"},
		{readerCircleMember{ID: "id-3", Username: &name}, "/@reader_one"},
		{model.Account{ID: "id-4", Username: &name}, "/@reader_one"},
	} {
		if got := profilePathOf(tc.value); got != tc.want {
			t.Errorf("profilePathOf(%#v) = %q, want %q", tc.value, got, tc.want)
		}
	}
}

// The profile page names the member in its breadcrumb data. The check that
// decides "this is a profile page" compared the path with /users/ID, so a
// page opened at /@username had no breadcrumb for its member.
func TestProfileBreadcrumbAtUsernamePath(t *testing.T) {
	t.Chdir("..")
	previousTranslations, previousSystem := translator.Trans, solitudes.System
	t.Cleanup(func() { translator.Trans, solitudes.System = previousTranslations, previousSystem })
	conf := &model.Config{}
	conf.Site.Domain = "example.test"
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(conf)
	name := "reader_one"
	profile := model.Account{ID: "reader-id", Nickname: "Reader One", Username: &name, Role: model.RoleUser}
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
			var output bytes.Buffer
			data := viewData{"profile": profile, "articles_navigation": pageNavigation{Page: 1}, "comments_navigation": pageNavigation{Page: 1}}
			if err := engine.Render(&output, "site/user_profile", viewData{"Tr": tr, "Conf": conf, "Theme": viewData{}, "Path": "/@reader_one", "Data": data, "Queries": communityFixtureQueries{}}); err != nil {
				t.Fatal(err)
			}
			doc, err := goquery.NewDocumentFromReader(&output)
			if err != nil {
				t.Fatal(err)
			}
			var breadcrumb string
			doc.Find(`script[type="application/ld+json"]`).Each(func(_ int, s *goquery.Selection) {
				if strings.Contains(s.Text(), "BreadcrumbList") {
					breadcrumb = s.Text()
				}
			})
			// JSON in a script element escapes slashes as \/.
			if !strings.Contains(breadcrumb, "Reader One") || !strings.Contains(strings.ReplaceAll(breadcrumb, `\/`, "/"), "https://example.test/@reader_one") {
				t.Fatalf("breadcrumb does not name the member at /@reader_one: %s", breadcrumb)
			}
		})
	}
}
