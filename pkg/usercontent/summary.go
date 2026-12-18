package usercontent

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
)

// A profile has one Markdown introduction ("个人简介"). Places with room for a
// line or two (author cards, the reader circle, the page description for
// search engines) show its first paragraph as plain text; other servers get
// it as HTML (ActivityStreams defines the profile summary as HTML, never
// Markdown). The profile used to have a separate one-line bio as well,
// which people had to keep in step by hand.

// IntroductionSummary is the first paragraph of an introduction as plain
// text on one line, cut at maxRunes with an ellipsis. Headings and other
// blocks are skipped; without any paragraph the whole text is used.
func IntroductionSummary(markdown string, maxRunes int) string {
	// Summary cards identify and link addresses after clipping, so keep the full URL here.
	body := parseBody(introductionHTML(markdown, nil, false))
	if body == nil {
		return ""
	}
	text := ""
	body.Find("p").EachWithBreak(func(_ int, paragraph *goquery.Selection) bool {
		text = oneLine(paragraph)
		return text == ""
	})
	if text == "" {
		text = oneLine(body)
	}
	return clipRunes(text, maxRunes)
}

// FediverseIntroductionHTML is an introduction for another server's profile
// page, sent whole: rendered and sanitized like the site's copy, with images
// as links (other servers do not load them through this site), and without
// element IDs or in-page links, which mean nothing there. Its length is the
// author's to judge; the settings page says it is shown in full.
func FediverseIntroductionHTML(markdown string) string {
	body := parseBody(IntroductionHTML(markdown, nil))
	if body == nil {
		return ""
	}
	body.Find("[id]").RemoveAttr("id")
	body.Find("a[href^='#']").Each(func(_ int, link *goquery.Selection) {
		link.ReplaceWithSelection(link.Contents())
	})
	out, err := body.Html()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func parseBody(rendered string) *goquery.Selection {
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + rendered + "</body>"))
	if err != nil {
		return nil
	}
	return document.Find("body")
}

func oneLine(selection *goquery.Selection) string {
	clone := selection.Clone()
	clone.Find("br").ReplaceWithHtml(" ")
	clone.Find("p, li, pre, blockquote, h1, h2, h3, h4, h5, h6, td, th").AppendHtml(" ")
	return strings.Join(strings.Fields(clone.Text()), " ")
}

func clipRunes(text string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	runes := []rune(text)
	kept := string(runes[:maxRunes-1])
	// A web address the cut falls in goes whole: cut inside it, the summary
	// showed (and linked) its first half, "https://exa…".
	if spans := summaryAddress.FindAllStringIndex(text, -1); len(spans) > 0 {
		for _, span := range spans {
			if span[0] < len(kept) && span[1] > len(kept) {
				kept = kept[:span[0]]
				break
			}
		}
	}
	cut := strings.TrimRight(kept, " ,.;:，。；：、")
	return cut + "…"
}

// summaryAddress finds web addresses in summary text, as profile pages
// link them.
var summaryAddress = regexp.MustCompile(`(?i)https?://[^\s<>"'，。；！？、（）【】「」]+`)
