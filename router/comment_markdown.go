package router

import (
	"html"
	"html/template"
	"net/http"
	"strings"
	"unicode/utf8"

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
