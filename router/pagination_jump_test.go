package router

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	html "github.com/gofiber/template/html/v2"
	"github.com/naiba/solitudes/pkg/translator"
)

// Lists used to step one page at a time. A counted list now knows its last
// page and carries what a plain GET jump form needs: the other query
// parameters (so filters survive) and the list's fragment.
func TestCountedNavigationOffersAJumpThatKeepsFilters(t *testing.T) {
	app := newTestRouter()
	app.Get("/list", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		nav := countedNavigation(writer, httpRequest, "page", 2, 41, 20, "comments")
		if nav.TotalPage != 3 || nav.JumpKey != "page" || nav.JumpAction != "/list#comments" || nav.Next == "" || nav.Previous == "" {
			t.Errorf("navigation: %+v", nav)
		}
		var kept []string
		for _, field := range nav.JumpKeep {
			kept = append(kept, field.Name+"="+field.Value)
		}
		if strings.Join(kept, "&") != "q=a&b&status=active&tag=x&tag=y" {
			t.Errorf("kept fields %v, want every parameter except the page, in a stable order", kept)
		}
		if last := countedNavigation(writer, httpRequest, "page", 3, 41, 20, ""); last.Next != "" || last.TotalPage != 3 {
			t.Errorf("last page: %+v", last)
		}
		if huge := countedNavigation(writer, httpRequest, "page", 1, 1<<40, 10, ""); huge.TotalPage != 1000 {
			t.Errorf("total pages %d, want the 1000-page limit", huge.TotalPage)
		}
		if empty := countedNavigation(writer, httpRequest, "page", 2, 0, 20, ""); empty.Previous == "" || empty.Next != "" || empty.TotalPage != 0 {
			t.Errorf("a stale page of an empty list must still lead back: %+v", empty)
		}
		return nil
	})
	response, err := testRequest(app, httptest.NewRequest("GET", "/list?status=active&page=2&q=a%26b&tag=x&tag=y", nil))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
}

// Search results are checked for permission after matching, so the total is
// unknown: the jump is offered without claiming a last page.
func TestSearchNavigationJumpIsOpenEnded(t *testing.T) {
	app := newTestRouter()
	app.Get("/search", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		if nav := searchNavigation(writer, httpRequest, 1, false); nav.TotalPage != 0 {
			t.Errorf("a single page of results offers a jump: %+v", nav)
		}
		nav := searchNavigation(writer, httpRequest, 2, true)
		if !nav.OpenEnded || nav.TotalPage != 1000 || nav.JumpAction != "/search#search" || len(nav.JumpKeep) != 3 ||
			nav.JumpKeep[0] != (queryField{Name: "sort", Value: "newest"}) || nav.JumpKeep[1] != (queryField{Name: "type", Value: "note"}) || nav.JumpKeep[2] != (queryField{Name: "w", Value: "go & web"}) ||
			nav.Next != "/search?page=3&sort=newest&type=note&w=go+%26+web#search" || nav.Previous != "/search?page=1&sort=newest&type=note&w=go+%26+web#search" {
			t.Errorf("search navigation: %+v", nav)
		}
		return nil
	})
	response, err := testRequest(app, httptest.NewRequest("GET", "/search?w=go+%26+web&page=2&type=note&sort=newest", nil))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
}

func TestEveryThemeRendersThePageJump(t *testing.T) {
	t.Chdir("..")
	previous, previousAdmin := translator.Trans, translator.AdminTrans
	t.Cleanup(func() { translator.Trans, translator.AdminTrans = previous, previousAdmin })
	nav := pageNavigation{Page: 2, Previous: "/tags/?page=1#all", Next: "/tags/?page=3#all", TotalPage: 7,
		JumpAction: "/tags/#all", JumpKey: "page", JumpKeep: []queryField{{Name: "q", Value: "go & web"}}}
	views := []struct{ theme, dir, view string }{
		{"cactus", "resource/themes/site/cactus/templates", "site/pagination"},
		{"folio", "resource/themes/site/folio/templates", "site/pagination"},
		{"indie", "resource/themes/site/indie/templates", "site/pagination"},
		{"indie", "resource/themes/admin/default/templates", "admin/pagination"},
	}
	for _, tc := range views {
		t.Run(tc.dir, func(t *testing.T) {
			translator.Reload(tc.theme, "default")
			catalog := translator.Trans
			if tc.view == "admin/pagination" {
				catalog = translator.AdminTrans
			}
			tr, _ := catalog.GetTranslator("en")
			engine := html.New(tc.dir, ".html")
			setFuncMap(engine)
			if err := engine.Load(); err != nil {
				t.Fatal(err)
			}
			render := func(nav pageNavigation) *goquery.Document {
				var output bytes.Buffer
				if err := engine.Render(&output, tc.view, viewData{"nav": nav, "tr": &translator.Translator{Translator: tr, Trans: tr}}); err != nil {
					t.Fatal(err)
				}
				document, err := goquery.NewDocumentFromReader(&output)
				if err != nil {
					t.Fatal(err)
				}
				return document
			}
			document := render(nav)
			form := document.Find(`form[data-testid="pagination-jump"]`)
			if form.Length() != 1 || form.AttrOr("method", "") != "get" || form.AttrOr("action", "") != "/tags/#all" {
				t.Fatalf("jump form missing or wrong: %d %s", form.Length(), form.AttrOr("action", ""))
			}
			hidden := form.Find(`input[type="hidden"]`)
			if hidden.Length() != 1 || hidden.AttrOr("name", "") != "q" || hidden.AttrOr("value", "") != "go & web" {
				t.Fatalf("filters are not kept: %d", hidden.Length())
			}
			input := form.Find(`[data-testid="pagination-jump-input"]`)
			if input.AttrOr("name", "") != "page" || input.AttrOr("max", "") != "7" || input.AttrOr("value", "") != "2" || input.AttrOr("min", "") != "1" {
				t.Fatalf("page field: name=%q max=%q value=%q", input.AttrOr("name", ""), input.AttrOr("max", ""), input.AttrOr("value", ""))
			}
			if _, labelled := input.Attr("aria-label"); !labelled && document.Find(`label[for="`+input.AttrOr("id", "")+`"]`).Length() != 1 {
				t.Fatal("the page field has no label")
			}
			if text := document.Find(`[aria-current="page"]`).Text(); !strings.Contains(text, "2") || !strings.Contains(text, "7") {
				t.Fatalf("current page %q, want page 2 of 7", text)
			}
			// One page and no neighbours: no navigation at all.
			if single := render(pageNavigation{Page: 1, TotalPage: 1}); single.Find(`[data-testid="pagination"]`).Length() != 0 {
				t.Fatal("a single page renders a pager")
			}
			if tc.view == "site/pagination" {
				open := nav
				open.OpenEnded, open.TotalPage = true, 1000
				if text := render(open).Find(`[aria-current="page"]`).Text(); strings.Contains(text, "1000") {
					t.Fatalf("an open-ended list claims a last page: %q", text)
				}
			}
		})
	}
}
