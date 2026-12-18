package usercontent

import (
	"net/url"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
)

func parse(t *testing.T, rendered string) *goquery.Selection {
	t.Helper()
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + rendered + "</body>"))
	if err != nil {
		t.Fatal(err)
	}
	return document.Find("body")
}

// Readers write comments and introductions, so nothing they write may run
// script, load a resource from elsewhere, or style the page. Each input is
// rendered by both renderers.
func TestReaderMarkdownCannotRunScriptOrLoadResources(t *testing.T) {
	inputs := []string{
		"<script>alert(1)</script>",
		"<img src=x onerror=alert(1)>",
		"[a](javascript:alert(1))",
		"[a](JaVaScRiPt:alert(1))",
		"[a](javascript&#58;alert(1))",
		"<a href=\"javascript:alert(1)\">a</a>",
		"<javascript:alert(1)>",
		"![i](javascript:alert(1))",
		"![i](data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=)",
		"![pixel](https://tracker.example/p.gif)",
		"<svg onload=alert(1)>",
		"<iframe src=\"https://evil.example\"></iframe>",
		"<style>body{display:none}</style>",
		"<details open ontoggle=alert(1)>x</details>",
		"<form action=\"https://evil.example\"><input name=p></form>",
		"<meta http-equiv=refresh content=\"0;url=https://evil.example\">",
		"<base href=\"https://evil.example/\">",
		"<div style=\"position:fixed;inset:0\">cover</div>",
		"\x60\x60\x60go\" onmouseover=\"alert(1)\ncode\n\x60\x60\x60",
		"[x](https://ok.example \"t\\\" onmouseover=\\\"alert(1)\")",
	}
	proxy := func(raw string) string {
		if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
			return ""
		}
		return "/r/img?u=" + url.QueryEscape(raw)
	}
	renderers := map[string]func(string) string{
		"comment":                 func(md string) string { return CommentHTML(md, nil) },
		"introduction":            func(md string) string { return IntroductionHTML(md, nil) },
		"comment with proxy":      func(md string) string { return CommentHTML(md, proxy) },
		"introduction with proxy": func(md string) string { return IntroductionHTML(md, proxy) },
	}
	for name, render := range renderers {
		for _, input := range inputs {
			body := parse(t, render(input))
			if body.Find("script, svg, iframe, style, form, input, meta, base, details").Length() != 0 {
				t.Errorf("%s %q kept a dangerous element: %s", name, input, render(input))
			}
			body.Find("img").Each(func(_ int, img *goquery.Selection) {
				if !strings.HasSuffix(name, "with proxy") || !strings.HasPrefix(img.AttrOr("src", ""), "/r/img?u=") {
					t.Errorf("%s %q kept an image that does not go through the proxy: %s", name, input, render(input))
				}
			})
			body.Find("*").Each(func(_ int, element *goquery.Selection) {
				for _, attribute := range element.Nodes[0].Attr {
					if strings.HasPrefix(attribute.Key, "on") || attribute.Key == "style" || attribute.Key == "class" {
						t.Errorf("%s %q kept attribute %s", name, input, attribute.Key)
					}
					if attribute.Key == "src" && !strings.HasPrefix(attribute.Val, "/r/img?u=") {
						t.Errorf("%s %q kept image source %q", name, input, attribute.Val)
					}
					if attribute.Key == "href" && !strings.HasPrefix(attribute.Val, "https://") && !strings.HasPrefix(attribute.Val, "#") {
						t.Errorf("%s %q kept link %q", name, input, attribute.Val)
					}
				}
			})
		}
	}
}

// With an image source, a reader's image loads through the site's proxy
// and never straight from the other site. Addresses the source refuses
// fall back to links.
func TestReaderMarkdownImagesLoadThroughTheImageSource(t *testing.T) {
	var asked []string
	source := func(raw string) string {
		asked = append(asked, raw)
		if raw == "https://example.com/refused.png" {
			return ""
		}
		return "/r/img?u=" + url.QueryEscape(raw)
	}
	for name, render := range map[string]func(string, ImageSource) string{"comment": CommentHTML, "introduction": IntroductionHTML} {
		asked = nil
		rendered := render("![a cat](https://example.com/cat.png) ![no](https://example.com/refused.png)", source)
		body := parse(t, rendered)
		images := body.Find("img")
		if images.Length() != 1 {
			t.Fatalf("%s: want one image, got %s", name, rendered)
		}
		if src := images.AttrOr("src", ""); src != "/r/img?u="+url.QueryEscape("https://example.com/cat.png") {
			t.Errorf("%s: image src %q", name, src)
		}
		if images.AttrOr("alt", "") != "a cat" || images.AttrOr("loading", "") != "lazy" || images.AttrOr("referrerpolicy", "") != "no-referrer" {
			t.Errorf("%s: image attributes %s", name, rendered)
		}
		refused := body.Find("a[href='https://example.com/refused.png']")
		if refused.Length() != 1 || refused.Text() != "no" {
			t.Errorf("%s: a refused image should become a link: %s", name, rendered)
		}
		if len(asked) != 2 || asked[0] != "https://example.com/cat.png" || asked[1] != "https://example.com/refused.png" {
			t.Errorf("%s: image source was asked for %v", name, asked)
		}
	}
}

func TestCommentMarkdownKeepsTextStructureOnly(t *testing.T) {
	body := parse(t, CommentHTML("**bold** *em* ~~gone~~ \x60code\x60\nnext line\n\n> quote\n\n- one\n- two\n\n# not a heading\n\n| a | b |\n|---|---|\n| 1 | 2 |", nil))
	for _, selector := range []string{"strong", "em", "del", "code", "br", "blockquote", "ul > li"} {
		if body.Find(selector).Length() == 0 {
			t.Errorf("missing %s in %s", selector, body.Text())
		}
	}
	if body.Find("h1, h2, h3, h4, h5, h6, table, [id]").Length() != 0 {
		t.Error("a comment rendered a heading, a table or an element ID")
	}
	if !strings.Contains(body.Text(), "not a heading") || !strings.Contains(body.Text(), "| a | b |") {
		t.Error("heading or table text was lost instead of shown as text")
	}
}

// Without an image source (federated copies), images become links, so
// nothing loads from another site while the reader still reaches the
// picture. Raw HTML shows as typed.
func TestReaderMarkdownTurnsImagesIntoLinksAndShowsHTMLAsText(t *testing.T) {
	body := parse(t, CommentHTML("![a cat](https://example.com/cat.png) ![](https://example.com/dog.png) <b>bold?</b>", nil))
	links := body.Find("a")
	if links.Length() != 2 || links.First().AttrOr("href", "") != "https://example.com/cat.png" || links.First().Text() != "a cat" ||
		links.Last().Text() != "https://example.com/dog.png" {
		t.Fatalf("images as links: %s", CommentHTML("![a cat](https://example.com/cat.png) ![](https://example.com/dog.png)", nil))
	}
	if body.Find("b").Length() != 0 || !strings.Contains(body.Text(), "<b>bold?</b>") {
		t.Error("raw HTML was interpreted instead of shown as text")
	}
	links.Each(func(_ int, link *goquery.Selection) {
		if link.AttrOr("rel", "") != "nofollow ugc noopener noreferrer" {
			t.Errorf("link rel %q", link.AttrOr("rel", ""))
		}
	})
}

// "# comments" in an introduction produced id="comments" and collided with
// the page's own elements. IDs are prefixed, lowercased like the links that
// point at them, and comments get no in-page links at all.
func TestIntroductionIDsAreNamespacedAndLinksFollowThem(t *testing.T) {
	body := parse(t, IntroductionHTML("## Comments\n\nJump to [comments](#comments) or [Comments](#Comments).", nil))
	if id := body.Find("h2").AttrOr("id", ""); id != IntroductionIDPrefix+"comments" {
		t.Fatalf("heading id %q", id)
	}
	body.Find("a").Each(func(_ int, link *goquery.Selection) {
		if href := link.AttrOr("href", ""); href != "#"+IntroductionIDPrefix+"comments" {
			t.Errorf("in-page link %q", href)
		}
	})
	if parse(t, CommentHTML("[top](#top)", nil)).Find("a[href]").Length() != 0 {
		t.Error("a comment kept an in-page link")
	}
}

func TestCommentTextIsOneLineWithoutFormatting(t *testing.T) {
	got := CommentText("**Hello** *there*\n\n> quoted\n\n- one\n- two\n\n[link](https://example.com) <i>x</i>")
	if want := "Hello there quoted one two link <i>x</i>"; got != want {
		t.Fatalf("CommentText = %q, want %q", got, want)
	}
}

// An image in a one-line excerpt is marked as one: its description alone read
// as part of the sentence, and an image without one showed its address.
func TestCommentTextMarksImages(t *testing.T) {
	got := CommentText("Look ![a puppy](https://img.example/p.png) and ![](https://img.example/q.png) end")
	if want := "Look 🖼 a puppy and 🖼 end"; got != want {
		t.Fatalf("CommentText = %q, want %q", got, want)
	}
}

// Only in-page anchors may be relative. "//host" looks like a path on this
// site but leads to another, and "/admin/..." dresses a link as part of this
// site; the introduction policy allowed relative links for its anchors and
// let both through.
func TestReaderMarkdownLinksNameTheirSite(t *testing.T) {
	source := "[a](//evil.example/x) [b](/admin/settings) [c](notes.html) [d](mailto:me@example.com) [e](https://ok.example/) [f](#reading)\n\n## Reading"
	for name, rendered := range map[string]string{"comment": CommentHTML(source, nil), "introduction": IntroductionHTML(source, nil)} {
		body := parse(t, rendered)
		var hrefs []string
		body.Find("a").Each(func(_ int, link *goquery.Selection) {
			href, ok := link.Attr("href")
			if !ok {
				t.Errorf("%s: a link without an address survived: %s", name, rendered)
			}
			hrefs = append(hrefs, href)
		})
		want := "mailto:me@example.com https://ok.example/"
		if name == "introduction" {
			want += " #" + IntroductionIDPrefix + "reading"
		}
		if got := strings.Join(hrefs, " "); got != want {
			t.Errorf("%s links %q, want %q", name, got, want)
		}
		if text := body.Text(); !strings.Contains(text, "a b c") {
			t.Errorf("%s lost the words of dropped links: %q", name, text)
		}
	}
}
