package webmention

import (
	"bytes"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"willnorris.com/go/microformats"
)

// Response types follow the IndieWeb post-type discovery vocabulary.
const (
	TypeReply    = "reply"
	TypeLike     = "like"
	TypeRepost   = "repost"
	TypeBookmark = "bookmark"
	TypeMention  = "mention"
)

// MaxContentRunes bounds the plain text kept from a source post; the full post
// stays on the source site and is linked from the mention.
const MaxContentRunes = 1000

// Mention is what a verified source document says about one target.
type Mention struct {
	Type        string
	AuthorName  string
	AuthorURL   string
	AuthorPhoto string
	URL         string
	Content     string
	Published   *time.Time
}

// Inspect verifies that an HTML source document links to target and reads its
// microformats2 markup. It returns nil when the document does not link to the
// target: per the specification such a mention must be rejected or removed.
// The receiver may name other addresses of the same document as aliases (its
// http:// address next to its https:// one); a link to any of them counts.
func Inspect(body []byte, source *url.URL, target string, aliases ...string) *Mention {
	return InspectLinks(body, source, append([]string{target}, aliases...), SameDocument)
}

type backlinkTargets struct {
	urls []string
	same func(string, string) bool
	base *url.URL
}

// InspectLinks uses the receiver's URL identity for both the backlink and
// its response type. External document and migration keys stay unchanged.
func InspectLinks(body []byte, source *url.URL, urls []string, same func(string, string) bool) *Mention {
	document, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	base := source
	if href, ok := document.Find("base[href]").First().Attr("href"); ok {
		if resolved, err := source.Parse(strings.TrimSpace(href)); err == nil {
			base = resolved
		}
	}
	targets := backlinkTargets{urls: urls, same: same, base: base}
	if !documentLinksTo(document, base, targets) {
		return nil
	}
	data := microformats.Parse(bytes.NewReader(body), source)
	entry := responseEntry(data.Items, targets)
	mention := &Mention{Type: TypeMention, URL: source.String()}
	if entry == nil {
		mention.AuthorName = source.Hostname()
		mention.AuthorURL = source.Scheme + "://" + source.Host + "/"
		return mention
	}
	mention.Type = responseType(entry, targets)
	if link := webURL(firstString(entry.Properties["url"])); link != "" {
		mention.URL = link
	}
	readAuthor(mention, entry, data.Items)
	if mention.AuthorName == "" {
		mention.AuthorName = source.Hostname()
	}
	if mention.AuthorURL == "" {
		mention.AuthorURL = source.Scheme + "://" + source.Host + "/"
	}
	if mention.Type == TypeReply || mention.Type == TypeMention {
		mention.Content = plainContent(entry)
	}
	if published, ok := parseTime(firstString(entry.Properties["published"])); ok {
		mention.Published = &published
	}
	return mention
}

// The specification asks receivers to look for the target in elements that
// reference other documents, not in arbitrary text.
var linkingAttributes = []struct{ selector, attribute string }{
	{"a[href]", "href"}, {"area[href]", "href"}, {"link[href]", "href"},
	{"img[src]", "src"}, {"video[src]", "src"}, {"audio[src]", "src"}, {"source[src]", "src"},
}

func documentLinksTo(document *goquery.Document, base *url.URL, targets backlinkTargets) bool {
	for _, linking := range linkingAttributes {
		found := false
		document.Find(linking.selector).EachWithBreak(func(_ int, element *goquery.Selection) bool {
			raw, _ := element.Attr(linking.attribute)
			resolved, err := base.Parse(strings.TrimSpace(raw))
			found = err == nil && sameAsAny(resolved.String(), targets)
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

// sameAsAny reports whether an address is the same document as any target.
func sameAsAny(address string, targets backlinkTargets) bool {
	for _, target := range targets.urls {
		if targets.same(address, target) {
			return true
		}
	}
	return false
}

// SameDocument compares two absolute URLs as documents: the fragment, the
// host's letter case and an explicit default port do not change the document.
func SameDocument(a, b string) bool {
	left, err := url.Parse(a)
	if err != nil {
		return false
	}
	right, err := url.Parse(b)
	if err != nil {
		return false
	}
	return DocumentKey(left) == DocumentKey(right)
}

// DocumentHost keeps intake and backlink verification in agreement about
// default ports, while distinguishing non-default endpoints.
func DocumentHost(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	// Hostname strips IPv6 brackets. Keep the port separate from the
	// last address segment when comparing document keys and backlinks.
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return host
}

// DocumentKey preserves the escaped path for external documents and migration keys.
func DocumentKey(u *url.URL) string {
	host := DocumentHost(u)
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	return strings.ToLower(u.Scheme) + "://" + host + path + "?" + u.RawQuery
}

var responseProperties = []struct{ property, kind string }{
	{"in-reply-to", TypeReply}, {"like-of", TypeLike}, {"repost-of", TypeRepost}, {"bookmark-of", TypeBookmark},
}

// responseEntry picks the h-entry (or h-cite) that refers to the target. A
// page may hold a feed of entries; the first entry is the fallback for a
// permalink page that mentions the target only inside its content.
func responseEntry(items []*microformats.Microformat, targets backlinkTargets) *microformats.Microformat {
	var first *microformats.Microformat
	var visit func([]*microformats.Microformat) *microformats.Microformat
	visit = func(list []*microformats.Microformat) *microformats.Microformat {
		for _, item := range list {
			if hasType(item, "h-entry") || hasType(item, "h-cite") {
				if first == nil {
					first = item
				}
				if entryRefersTo(item, targets) {
					return item
				}
			}
			if found := visit(item.Children); found != nil {
				return found
			}
			for _, values := range item.Properties {
				for _, value := range values {
					if nested, ok := value.(*microformats.Microformat); ok {
						if found := visit([]*microformats.Microformat{nested}); found != nil {
							return found
						}
					}
				}
			}
		}
		return nil
	}
	if found := visit(items); found != nil {
		return found
	}
	return first
}

func entryRefersTo(entry *microformats.Microformat, targets backlinkTargets) bool {
	if responseType(entry, targets) != TypeMention {
		return true
	}
	for _, value := range entry.Properties["content"] {
		content, ok := value.(map[string]string)
		if !ok {
			continue
		}
		// Use the actual links, including relative and encoded paths. A
		// substring can select a different entry on a multi-entry page.
		if fragment, err := goquery.NewDocumentFromReader(strings.NewReader(content["html"])); err == nil && documentLinksTo(fragment, targets.base, targets) {
			return true
		}
	}
	return false
}

func responseType(entry *microformats.Microformat, targets backlinkTargets) string {
	for _, response := range responseProperties {
		for _, value := range entry.Properties[response.property] {
			if sameAsAny(propertyURL(value), targets) {
				return response.kind
			}
		}
	}
	return TypeMention
}

func readAuthor(mention *Mention, entry *microformats.Microformat, items []*microformats.Microformat) {
	for _, value := range entry.Properties["author"] {
		switch author := value.(type) {
		case *microformats.Microformat:
			mention.AuthorName = clip(firstString(author.Properties["name"]), 100)
			mention.AuthorURL = webURL(firstString(author.Properties["url"]))
			mention.AuthorPhoto = webURL(firstString(author.Properties["photo"]))
			if mention.AuthorName == "" {
				mention.AuthorName = clip(author.Value, 100)
			}
			return
		case string:
			if link := webURL(author); link != "" {
				mention.AuthorURL = link
			} else {
				mention.AuthorName = clip(author, 100)
			}
			return
		}
	}
	// A page-level h-card stands for the author when the entry names none.
	for _, item := range items {
		if hasType(item, "h-card") {
			mention.AuthorName = clip(firstString(item.Properties["name"]), 100)
			mention.AuthorURL = webURL(firstString(item.Properties["url"]))
			mention.AuthorPhoto = webURL(firstString(item.Properties["photo"]))
			return
		}
	}
}

func plainContent(entry *microformats.Microformat) string {
	for _, property := range []string{"content", "summary", "name"} {
		if text := strings.Join(strings.Fields(firstString(entry.Properties[property])), " "); text != "" {
			return clip(text, MaxContentRunes)
		}
	}
	return ""
}

func propertyURL(value any) string {
	if nested, ok := value.(*microformats.Microformat); ok {
		if link := firstString(nested.Properties["url"]); link != "" {
			return link
		}
		return nested.Value
	}
	return firstString([]any{value})
}

func firstString(values []any) string {
	for _, value := range values {
		switch typed := value.(type) {
		case string:
			return strings.TrimSpace(typed)
		case map[string]string:
			return strings.TrimSpace(typed["value"])
		case *microformats.Microformat:
			return strings.TrimSpace(typed.Value)
		}
	}
	return ""
}

func hasType(item *microformats.Microformat, kind string) bool {
	for _, t := range item.Type {
		if t == kind {
			return true
		}
	}
	return false
}

// webURL keeps only absolute http(s) URLs: anything else (javascript:, data:)
// would become an active link or image on our page.
func webURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return ""
	}
	return u.String()
}

func clip(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit-1]) + "…"
}

func parseTime(raw string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05-0700", "2006-01-02 15:04:05-07:00", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}
