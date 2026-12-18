package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/pkg/webmention"
)

func FeedDigest(source string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(source))) }

func FeedHost(source string) string {
	u, err := url.Parse(source)
	if err != nil {
		return ""
	}
	return strings.TrimRight(strings.ToLower(u.Hostname()), ".")
}

// RemoteAttachment is one picture (or a video, shown as a link) of a post.
type RemoteAttachment struct {
	URL   string `json:"url"`
	Name  string `json:"name,omitempty"`
	Video bool   `json:"video,omitempty"`
}

func EncodeAttachments(attachments []RemoteAttachment) string {
	if len(attachments) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(attachments)
	return string(encoded)
}

// ResolveHTMLLinks resolves links and images against the publishing page.
// On feed import and redirects, also remove links to subscription documents.
func ResolveHTMLLinks(raw string, resolve func(string) string, source, final string) string {
	changed := false
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + raw + "</body>"))
	if err != nil {
		return ""
	}
	body := document.Find("body")
	for _, target := range []struct{ selector, attribute string }{{"a[href]", "href"}, {"img[src]", "src"}} {
		body.Find(target.selector).Each(func(_ int, element *goquery.Selection) {
			value, _ := element.Attr(target.attribute)
			if resolve != nil {
				if resolved := resolve(value); resolved != "" {
					value = resolved
					element.SetAttr(target.attribute, value)
				}
			}
			if source != "" && (webmention.SameDocument(value, source) || webmention.SameDocument(value, final)) {
				changed = true
				if target.attribute == "src" {
					element.Remove()
				} else {
					element.RemoveAttr("href")
				}
			}
		})
	}
	if resolve == nil && !changed {
		return raw
	}
	out, err := body.Html()
	if err != nil {
		return ""
	}
	return out
}

// SubscriptionRedactions applies the same document identity on subscription and polling.
func (p RemotePost) SubscriptionRedactions(source, final string) map[string]any {
	changes := map[string]any{}
	for field, address := range map[string]string{"url": p.URL, "author_url": p.AuthorURL, "author_icon": p.AuthorIcon} {
		if webmention.SameDocument(address, source) || webmention.SameDocument(address, final) {
			changes[field] = ""
		}
	}
	if clean := ResolveHTMLLinks(p.Content, nil, source, final); clean != p.Content {
		changes["content"] = clean
	}
	var attachments []RemoteAttachment
	if p.Attachments != "" && json.Unmarshal([]byte(p.Attachments), &attachments) == nil {
		kept := attachments[:0]
		for _, a := range attachments {
			if !webmention.SameDocument(a.URL, source) && !webmention.SameDocument(a.URL, final) {
				kept = append(kept, a)
			}
		}
		if len(kept) != len(attachments) {
			changes["attachments"] = EncodeAttachments(kept)
		}
	}
	return changes
}
