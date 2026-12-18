package usercontent

import (
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/microcosm-cc/bluemonday"
)

// remotePolicy is the allowlist for posts of followed sources (fediverse
// posts and feed entries): text structure, headings, links and pictures.
// Nothing can run script, style the page or take over element IDs.
var remotePolicy = newRemotePolicy()

func newRemotePolicy() *bluemonday.Policy {
	policy := bluemonday.NewPolicy()
	policy.AllowElements("p", "br", "strong", "b", "em", "i", "u", "del", "s", "code", "pre", "blockquote", "ul", "ol", "li",
		"h1", "h2", "h3", "h4", "h5", "h6", "hr", "figure", "figcaption", "sub", "sup")
	policy.AllowAttrs("start").Matching(bluemonday.Integer).OnElements("ol")
	policy.AllowAttrs("href").OnElements("a")
	policy.AllowAttrs("src", "alt").OnElements("img")
	policy.AllowURLSchemes("http", "https", "mailto")
	policy.RequireParseableURLs(true)
	policy.RequireNoFollowOnLinks(true)
	return policy
}

// RemoteHTML sanitizes the HTML of a remote post. Mastodon hides parts of
// long link texts in spans (class "invisible") and marks the cut with
// "ellipsis"; both are applied before the markup is dropped, so a link reads
// as it does there. Images go through the image source like readers'
// images; relative links and images are dropped (they named the other
// site's pages). Headings become at most third-level, so a post never
// outranks the page it is shown on.
func RemoteHTML(raw string, image ImageSource) string {
	// Storage and plain-text exports need the original link text.
	return finish(remotePolicy.Sanitize(prepareRemote(raw)), "", image, nil, false)
}

// RemoteHTMLWithLinks shortens bare URLs only when rendering a timeline
// or discussion, before replacing their destinations with redirect links.
func RemoteHTMLWithLinks(raw string, image ImageSource, external ExternalLink) string {
	return finish(remotePolicy.Sanitize(prepareRemote(raw)), "", image, external, true)
}

func prepareRemote(raw string) string {
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + raw + "</body>"))
	if err != nil {
		return ""
	}
	body := document.Find("body")
	body.Find("span.invisible").Remove()
	body.Find("span.ellipsis").Each(func(_ int, span *goquery.Selection) { span.AppendHtml("…") })
	body.Find("h1, h2").Each(func(_ int, heading *goquery.Selection) { heading.Get(0).Data = "h3" })
	prepared, err := body.Html()
	if err != nil {
		return ""
	}
	return prepared
}

// RemoteText is a remote post as plain text, for quotes and excerpts.
func RemoteText(raw string) string {
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + remotePolicy.Sanitize(prepareRemote(raw)) + "</body>"))
	if err != nil {
		return ""
	}
	body := document.Find("body")
	body.Find("img").Remove()
	body.Find("br").ReplaceWithHtml(" ")
	body.Find("p, li, pre, blockquote, h3, h4, h5, h6, figcaption").AppendHtml(" ")
	return strings.Join(strings.Fields(body.Text()), " ")
}
