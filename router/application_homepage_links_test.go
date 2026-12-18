package router

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	html "github.com/gofiber/template/html/v2"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

// An application's homepage is another site: it is left through /r/go
// like every other outbound link (AGENTS.md). It was linked directly on
// the consent and login pages, the account pages and the admin client
// page.
func TestApplicationHomepagesAreLeftThroughTheRedirectPage(t *testing.T) {
	t.Chdir("..")
	previous := translator.Trans
	t.Cleanup(func() { translator.Trans = previous })
	const homepage = "https://app.example/about"
	for _, theme := range []string{"cactus", "folio", "indie"} {
		translator.Reload(theme, "default")
		tr, _ := translator.Trans.GetTranslator("en")
		engine := html.New("resource/themes/site/"+theme+"/templates", ".html")
		setFuncMap(engine)
		if err := engine.Load(); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		data := viewData{"Tr": &translator.Translator{Translator: tr, Trans: tr}, "Conf": &model.Config{}, "Theme": viewData{},
			"Data": viewData{"oidc_client": viewData{"Name": "App", "HomepageURL": homepage}}}
		if err := engine.Render(&output, "site/oidc_application", data); err != nil {
			t.Fatal(err)
		}
		doc, err := goquery.NewDocumentFromReader(&output)
		if err != nil {
			t.Fatal(err)
		}
		if href := doc.Find(`[data-testid="oidc-application-homepage"]`).AttrOr("href", ""); href != externalLink(homepage) {
			t.Fatalf("%s: the homepage link is %q, want %q", theme, href, externalLink(homepage))
		}
	}
	// No template links a homepage any other way.
	direct := regexp.MustCompile(`href="{{s*.[A-Za-z.]*HomepageURL`)
	err := filepath.WalkDir("resource/themes", func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".html") {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if direct.Match(content) {
			t.Errorf("%s links an application's homepage directly", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
