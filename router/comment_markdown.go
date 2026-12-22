package router

import (
	"html"
	"html/template"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/usercontent"
)

// maxCommentPreviewRunes bounds what the preview renders per request.
const maxCommentPreviewRunes = 20000

// commentHTML shows a comment on the site. Markdown comments are rendered
// with the reader allowlist and their links go through the redirect page.
// Plain text retains its original line breaks.
func commentHTML(content string, markdown bool) template.HTML {
	if !markdown {
		return template.HTML("<p>" + strings.ReplaceAll(html.EscapeString(strings.TrimSpace(content)), "\n", "<br>") + "</p>")
	}
	return template.HTML(usercontent.CommentHTMLWithLinks(content, proxiedImageURL, externalLink))
}

// A remote shortcode has meaning only in the originating object. Even
// when a remote tag is missing it must not pick up our local artwork.
func displayedComment(content string, markdown bool, source, tags string) template.HTML {
	body := commentHTML(content, markdown)
	if source != "" {
		return emojiHTML(body, tags)
	}
	return localEmojiHTML(string(body))
}

func displayedPlainComment(content, source, tags string) template.HTML {
	if source != "" {
		return emojiText(content, tags)
	}
	return localEmojiText(content)
}

// commentText is a comment as one line of plain text, for excerpts.
func commentText(content string, markdown bool) string {
	if markdown {
		return usercontent.CommentText(content)
	}
	return strings.Join(strings.Fields(content), " ")
}

// Count emoji as one character and mentions by their displayed length.
// Note lists leave the length to CSS (limit 0). Older themes omit profiles.
func commentExcerpt(content string, markdown bool, source, tags string, limit int, mentions ...map[string]model.CommentMention) template.HTML {
	var profiles map[string]model.CommentMention
	if len(mentions) > 0 {
		profiles = mentions[0]
	}
	var lookup func(string) string
	if source == "" {
		lookup = localEmojiURL()
	} else if tags != "" {
		lookup = remoteEmojiURL(tags)
	}
	if len(profiles) == 0 && (lookup == nil || !remoteShortcode.MatchString(content)) {
		text := commentText(content, markdown)
		if limit > 0 {
			text = clipText(text, limit)
		}
		return template.HTML(html.EscapeString(text))
	}

	replace := emojiReplacer(lookup)
	var out strings.Builder
	var count, cut int
	var space bool
	var closeAtCut string
	// Keep a valid HTML boundary before the final visible character.
	// If one more character arrives, the ellipsis takes its place.
	flushSpace := func() {
		if space && count > 0 {
			count++
			out.WriteByte(' ')
		}
		space = false
	}
	write := func(escaped string) {
		flushSpace()
		count++
		out.WriteString(escaped)
		if count < limit {
			cut = out.Len()
		}
	}
	overflow := func() bool { return limit > 0 && count > limit }
	plain := func(s string) {
		for _, r := range s {
			if overflow() {
				break
			}
			if unicode.IsSpace(r) {
				space = true
			} else {
				write(html.EscapeString(string(r)))
			}
		}
	}
	prose := func(text string) {
		if overflow() || lookup == nil || !strings.Contains(text, ":") {
			plain(text)
			return
		}
		offset := 0
		for _, span := range emojiOrURL.FindAllStringIndex(text, -1) {
			code := text[span[0]:span[1]]
			if image := replace(code); image != code {
				plain(text[offset:span[0]])
				if overflow() {
					return
				}
				write(image)
				offset = span[1]
			}
		}
		plain(text[offset:])
	}
	mention := func(handle, label string) {
		if overflow() {
			return
		}
		flushSpace()
		start := out.Len()
		out.WriteString(`<span class="excerpt-mention" title="` + html.EscapeString(handle) + `">`)
		plain(label)
		out.WriteString("</span>")
		if count < limit {
			cut = out.Len()
		} else if cut > start {
			// A long display name may itself cross the truncation point.
			closeAtCut = "</span>"
		}
	}
	walkCommentExcerpt(content, markdown, profiles, plain, prose, mention)
	if overflow() {
		return template.HTML(out.String()[:cut] + closeAtCut + "…")
	}
	return template.HTML(out.String())
}

// commentPreview renders a draft the way it will be shown, so readers see
// what their Markdown does before posting. Only accounts can comment, so
// only accounts can preview.
func commentPreview(writer http.ResponseWriter, httpRequest *http.Request) error {
	if currentAccount(writer, httpRequest) == nil {
		return newHTTPError(http.StatusUnauthorized, "sign in to comment")
	}
	var draft struct {
		Content string `json:"content"`
	}
	if err := decodeRequestBody(httpRequest, &draft); err != nil {
		return newHTTPError(http.StatusBadRequest)
	}
	if utf8.RuneCountInString(draft.Content) > maxCommentPreviewRunes {
		return newHTTPError(http.StatusRequestEntityTooLarge)
	}
	return writeJSON(writer, http.StatusOK, viewData{"html": string(displayedComment(draft.Content, true, "", ""))})
}
