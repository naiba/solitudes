package router

import (
	"bytes"
	"encoding/json"
	htmlstd "html"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	html "github.com/gofiber/template/html/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

// Links in Markdown comments go through the redirect page like other links
// readers write; comments from before Markdown stay plain text.
func TestCommentHTMLRoutesLinksAndKeepsOldCommentsPlain(t *testing.T) {
	document, err := goquery.NewDocumentFromReader(strings.NewReader(string(commentHTML("See [this](https://example.com/a) and **that**.", true))))
	if err != nil {
		t.Fatal(err)
	}
	link := document.Find("a")
	if link.AttrOr("href", "") != externalLink("https://example.com/a") || link.AttrOr("target", "") != "_blank" ||
		link.AttrOr("rel", "") != "nofollow ugc noopener noreferrer" || document.Find("strong").Length() != 1 {
		t.Fatalf("markdown comment: %s", commentHTML("See [this](https://example.com/a) and **that**.", true))
	}
	if plain := string(commentHTML("**not bold** <b>x</b>\nnext", false)); plain != "<p>**not bold** &lt;b&gt;x&lt;/b&gt;<br>next</p>" {
		t.Fatalf("plain comment: %s", plain)
	}
	if got := commentText("**Hi**  there", true); got != "Hi there" {
		t.Fatalf("commentText markdown = %q", got)
	}
	if got := commentText("**Hi**\n there", false); got != "**Hi** there" {
		t.Fatalf("commentText plain = %q", got)
	}
}

func TestCommentPreviewNeedsAnAccountAndRendersLikeTheComment(t *testing.T) {
	var account *model.Account
	app := newTestRouter()
	app.Use(func(writer http.ResponseWriter, httpRequest *http.Request) error {
		if account != nil {
			requestValue(httpRequest, solitudes.CtxAccount, account)
		}
		return nil
	})
	app.Post("/api/comment/preview", commentPreview)
	post := func(body string) (int, string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/api/comment/preview", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response, err := testRequest(app, request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(raw)
	}
	if status, _ := post(`{"content":"**x**"}`); status != http.StatusUnauthorized {
		t.Fatalf("preview without an account: %d, want 401", status)
	}
	account = &model.Account{ID: "reader", Nickname: "Reader", Role: model.RoleUser}
	status, body := post(`{"content":"**x** <script>alert(1)</script> ![p](https://tracker.example/p.gif)"}`)
	var result struct{ HTML string }
	if status != http.StatusOK || json.Unmarshal([]byte(body), &result) != nil {
		t.Fatalf("preview: %d %s", status, body)
	}
	if want := string(commentHTML("**x** <script>alert(1)</script> ![p](https://tracker.example/p.gif)", true)); result.HTML != want ||
		strings.Contains(result.HTML, "<script") || !strings.Contains(result.HTML, "<strong>x</strong>") {
		t.Fatalf("preview html %q", result.HTML)
	}
	// The image is shown, but only through the site's signed image proxy:
	// the visitor's browser never contacts tracker.example.
	if want := `<img src="` + htmlstd.EscapeString(proxiedImageURL("https://tracker.example/p.gif")) + `"`; !strings.Contains(result.HTML, want) || strings.Contains(result.HTML, `src="https://tracker.example`) {
		t.Fatalf("preview image does not go through the proxy: %q", result.HTML)
	}
	if status, _ := post(`{"content":"` + strings.Repeat("a", maxCommentPreviewRunes+1) + `"}`); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized preview: %d, want 413", status)
	}
}

// Every theme shows Markdown comments rendered and older comments as typed,
// and offers the same formatting and preview controls in both languages.
func TestThemesRenderMarkdownCommentsAndOldCommentsAsTyped(t *testing.T) {
	t.Chdir("..")
	previous := translator.Trans
	t.Cleanup(func() { translator.Trans = previous })
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			translator.Reload(theme, "default")
			tr, _ := translator.Trans.GetTranslator("en")
			engine := html.New("resource/themes/site/"+theme+"/templates", ".html")
			setFuncMap(engine)
			if err := engine.Load(); err != nil {
				t.Fatal(err)
			}
			article := &model.Article{Slug: "article"}
			markdown := &model.Comment{ID: "markdown-comment", Nickname: "New", Content: "**bold** [link](https://example.com)", Markdown: true, Article: article}
			plain := &model.Comment{ID: "plain-comment", Nickname: "Old", Content: "**kept** as typed", Article: article}
			translated := &translator.Translator{Translator: tr, Trans: tr}
			var output bytes.Buffer
			if err := engine.Render(&output, "site/comments_entry", viewData{"Tr": translated, "tr": translated, "Conf": &model.Config{}, "comments": []*model.Comment{markdown, plain}}); err != nil {
				t.Fatal(err)
			}
			document, err := goquery.NewDocumentFromReader(&output)
			if err != nil {
				t.Fatal(err)
			}
			rendered := document.Find(`#comment-markdown-comment [data-testid="comment-markdown"]`)
			if rendered.Find("strong").Text() != "bold" || rendered.Find("a").AttrOr("href", "") != externalLink("https://example.com") {
				t.Errorf("markdown comment not rendered: %s", rendered.Text())
			}
			// Look at the comment's words only: Folio sets the author's name
			// in <strong>, which is not the comment being reinterpreted.
			old := document.Find("#comment-plain-comment")
			body := old.Find(`[data-testid="comment-plain"]`)
			if old.Find(`[data-testid="comment-markdown"]`).Length() != 0 || body.Length() != 1 || body.Children().Length() != 0 || strings.TrimSpace(body.Text()) != "**kept** as typed" {
				t.Errorf("an older comment was reinterpreted: %s", old.Text())
			}

			for _, language := range []string{"zh", "en"} {
				tr, _ := translator.Trans.GetTranslator(language)
				output.Reset()
				data := viewData{"Tr": &translator.Translator{Translator: tr, Trans: tr}}
				for _, section := range []string{"site/comment_markdown_tools", "site/comment_preview"} {
					if err := engine.Render(&output, section, data); err != nil {
						t.Fatal(err)
					}
				}
				form, err := goquery.NewDocumentFromReader(&output)
				if err != nil {
					t.Fatal(err)
				}
				// The preview and all formatting controls must still be usable
				// when the administrator has disabled the entire emoji catalog.
				for _, action := range []string{"bold", "quote", "link", "italic", "strike", "unordered", "ordered", "code", "block", "image"} {
					button := form.Find(`button[type="button"][data-format="` + action + `"]`)
					if button.Length() != 1 || strings.TrimSpace(button.Text()) == "" {
						t.Errorf("%s readers have no labelled %s action", language, action)
					}
				}
				more := form.Find(`button[type="button"][aria-expanded="false"][aria-controls="comment-extra-formats"]`)
				if more.Length() != 1 || form.Find("#comment-extra-formats[hidden]").Length() != 1 {
					t.Errorf("%s readers cannot expand additional formats", language)
				}
				if form.Find("#comment-format-hint, .comment-format-help, [data-emoji-example]").Length() != 0 {
					t.Errorf("%s toolbar still includes duplicate syntax or shortcode help", language)
				}
				toggle := form.Find(`button[data-testid="comment-preview-toggle"][aria-controls="comment-preview"][aria-expanded="false"]`)
				if toggle.Length() != 1 || strings.TrimSpace(toggle.Text()) == "" || form.Find("#comment-preview[hidden][aria-live=polite]").Length() != 1 {
					t.Errorf("%s readers cannot preview the draft", language)
				}
			}
		})
	}
}
