package router

import (
	"encoding/json"
	"html"
	"html/template"
	"regexp"
	"strings"

	htmlparser "golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// Keep shortcode ownership on the actor or the object. Two instances may
// legitimately publish different images under the same name.
var remoteShortcode = regexp.MustCompile(`:[A-Za-z0-9_]{1,64}:`)

func emojiTags(doc activitypub.Object) string {
	tags, ok := doc["tag"].([]any)
	if !ok {
		tags = []any{doc["tag"]}
	}
	icons := map[string]string{}
	for _, tag := range tags {
		e := activitypub.Object{"tag": tag}.Embedded("tag")
		name := e.String("name")
		if e.Type() != "Emoji" || name == "" || remoteShortcode.FindString(name) != name {
			continue
		}
		icon := e.Embedded("icon")
		raw := activitypub.ID(icon["url"])
		if icon.Type() != "Image" || len(raw) > 2048 || validateFetchURL(raw) != nil {
			continue
		}
		icons[name] = raw
		if len(icons) == 32 {
			break
		}
	}
	if len(icons) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(icons)
	return string(encoded)
}

func emojiText(s, tags string) template.HTML {
	return emojiHTML(template.HTML(html.EscapeString(s)), tags)
}

// The input has already passed the HTML allowlist or plain text escaping.
// Only replace text nodes. Shortcodes in attributes, links and code stay
// literal. Bound the expansion of repeated shortcodes in a single post.
func emojiHTML(s template.HTML, tags string) template.HTML {
	if tags == "" || !strings.Contains(string(s), ":") {
		return s
	}
	return renderEmoji(s, remoteEmojiURL(tags))
}

func remoteEmojiURL(tags string) func(string) string {
	var icons map[string]string
	if json.Unmarshal([]byte(tags), &icons) != nil {
		return nil
	}
	return func(code string) string { return proxiedImageURL(icons[code]) }
}

// Match whole URLs before shortcodes, including in plain-text notes where
// there is no anchor for the HTML tokenizer to skip.
var emojiOrURL = regexp.MustCompile(`(?i:https?)://[^[:space:]<>]+|:[A-Za-z0-9_]{1,64}:`)

func localEmojiText(s string) template.HTML {
	return localEmojiHTML(html.EscapeString(s))
}

func localEmojiHTML(s string) template.HTML {
	return renderEmoji(template.HTML(s), localEmojiURL())
}

func localEmojiURL() func(string) string {
	if solitudes.System == nil || len(solitudes.System.Emojis.Entries()) == 0 {
		return nil
	}
	lookup := solitudes.System.Emojis.Lookup()
	return func(code string) string {
		e, ok := lookup(code[1 : len(code)-1])
		if !ok {
			return ""
		}
		return emojiPath(e.ID)
	}
}

// Only an object's final, audience-filtered body may supply Emoji tags.
// Preserve the text itself and any Mention and Hashtag tags.
func addEmojiTags(obj map[string]any) {
	body, _ := obj["content"].(string)
	if solitudes.System == nil || len(solitudes.System.Emojis.Entries()) == 0 || !strings.Contains(body, ":") {
		return
	}
	lookup := solitudes.System.Emojis.Lookup()
	seen := make(map[string]bool)
	tags, _ := obj["tag"].([]any)
	walkEmoji(template.HTML(body), nil, func(code string) string {
		if len(seen) >= 32 || seen[code] {
			return ""
		}
		e, ok := lookup(code[1 : len(code)-1])
		if !ok {
			return ""
		}
		seen[code] = true
		src := publicBaseURL() + emojiPath(e.ID)
		tags = append(tags, map[string]any{"type": "Emoji", "name": code, "id": src + "#emoji", "icon": map[string]any{"type": "Image", "url": src, "mediaType": e.MediaType}})
		return ""
	})
	if len(seen) > 0 {
		obj["tag"] = tags
	}
}

func renderEmoji(s template.HTML, lookup func(string) string) template.HTML {
	if lookup == nil || !strings.Contains(string(s), ":") {
		return s
	}
	var out strings.Builder
	walkEmoji(s, &out, lookup)
	return template.HTML(out.String())
}

func walkEmoji(s template.HTML, out *strings.Builder, lookup func(string) string) {
	z := htmlparser.NewTokenizer(strings.NewReader(string(s)))
	skip := 0
	replace := emojiReplacer(lookup)
	for {
		kind := z.Next()
		if kind == htmlparser.ErrorToken {
			break
		}
		raw := string(z.Raw())
		switch kind {
		case htmlparser.StartTagToken, htmlparser.EndTagToken:
			name, _ := z.TagName()
			switch atom.Lookup(name) {
			case atom.A, atom.Pre, atom.Code, atom.Script, atom.Style, atom.Textarea, atom.Template, atom.Svg, atom.Math, atom.Title:
				if kind == htmlparser.StartTagToken {
					skip++
				} else if skip > 0 {
					skip--
				}
			}
		case htmlparser.TextToken:
			if skip == 0 {
				raw = emojiOrURL.ReplaceAllStringFunc(raw, replace)
			}
		}
		if out != nil {
			out.WriteString(raw)
		}
	}
}

func emojiReplacer(lookup func(string) string) func(string) string {
	budget := 100
	return func(code string) string {
		if code[0] != ':' || budget == 0 {
			return code
		}
		src := lookup(code)
		if src == "" {
			return code
		}
		budget--
		return `<img class="custom-emoji" alt="` + code + `" src="` + html.EscapeString(src) + `" width="20" height="20" loading="lazy" referrerpolicy="no-referrer">`
	}
}
