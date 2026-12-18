package router

import (
	"encoding/base64"
	"html"
	"html/template"
	"net/url"
	"regexp"
	"strings"

	"github.com/naiba/solitudes/pkg/usercontent"
)

var profileURLPattern = regexp.MustCompile(`(?i)https?://[^\s<>"'，。；！？、（）【】「」]+`)

func externalLink(raw string) string {
	if raw == "" {
		return ""
	}
	return "/r/go?url=" + base64.URLEncoding.EncodeToString([]byte(raw))
}

// profileBio linkifies plain text, not Markdown or user HTML. Escape every
// segment before marking the generated markup safe; otherwise profile bios
// could inject HTML. Only HTTP(S) links with a host and no credentials qualify.
func profileBio(text string) template.HTML {
	return template.HTML(linkifyBio(text, externalLink))
}

// bioSummary is the first paragraph of a profile introduction for places
// with room for a line or two (author cards, the reader circle), with its
// web addresses linked.
func bioSummary(markdown string) template.HTML {
	return profileBio(usercontent.IntroductionSummary(markdown, 160))
}

func linkifyBio(text string, href func(string) string) string {
	var result strings.Builder
	cursor := 0
	for _, match := range profileURLPattern.FindAllStringIndex(text, -1) {
		start, end := match[0], match[1]
		candidate := strings.TrimRight(text[start:end], ".,;:!?")
		for _, pair := range [][2]string{{"(", ")"}, {"[", "]"}, {"{", "}"}} {
			for strings.HasSuffix(candidate, pair[1]) && strings.Count(candidate, pair[1]) > strings.Count(candidate, pair[0]) {
				candidate = strings.TrimSuffix(candidate, pair[1])
			}
		}
		candidate = strings.TrimRight(candidate, ".,;:!?")
		parsed, err := url.Parse(candidate)
		if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			continue
		}
		result.WriteString(html.EscapeString(text[cursor:start]))
		result.WriteString(`<a href="` + html.EscapeString(href(candidate)) + `" target="_blank" rel="nofollow ugc noopener noreferrer">`)
		// Bios are linkified here, outside the Markdown renderer, so they need
		// the same readable label as Markdown autolinks (no scheme, Unicode IDN).
		result.WriteString(html.EscapeString(readableLinkText(candidate)))
		result.WriteString(`</a>`)
		cursor = start + len(candidate)
	}
	result.WriteString(html.EscapeString(text[cursor:]))
	return result.String()
}

// profileLinkLabel is how a profile link reads: host and path, without the
// scheme or a trailing slash. A full "https://…" line read as raw data.
func profileLinkLabel(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return raw
	}
	label := parsed.Host + strings.TrimSuffix(parsed.EscapedPath(), "/")
	if parsed.RawQuery != "" {
		label += "?" + parsed.RawQuery
	}
	return label
}
