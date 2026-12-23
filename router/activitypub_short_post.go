package router

import (
	"html"
	"path"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// maxShortPostImages is what Mastodon shows of a post's attachments.
const maxShortPostImages = 4

// shortPostObject describes a short post as a Note or a Question. Mastodon shows a Note
// whole but turns an Article into its title, summary and a link, and the
// title of a short post is often only a timestamp. Its pictures become
// attachments, as servers drop images inside a post's text.
func shortPostObject(article *model.Article, content string) map[string]any {
	author := actorID(*article.AuthorID)
	rendered, spoiler := renderNote(article.GetIndexID(), content, "")
	body, images := shortPostBody(model.ResolveHTMLLinks(enhanceArticleImages(rendered), articleReference(article), "", ""))
	warning := warningSummary(article.ContentWarning, spoiler)
	object := map[string]any{
		"id": articleObjectIDOf(article), "replies": articleObjectIDOf(article) + "/replies",
		"type":         article.ObjectType,
		"attributedTo": author,
		"content":      body,
		"mediaType":    "text/html",
		"url":          publicBaseURL() + articleVersionPath(article),
		"published":    article.CreatedAt.UTC().Format(time.RFC3339Nano),
		"to":           []string{activitypub.PublicAudience},
		"cc":           []string{author + "/followers"},
	}
	if warning != "" || article.UpdatedAt.After(article.CreatedAt) {
		object["summary"], object["sensitive"] = warning, warning != ""
	}
	// A fetch must carry the same revision as an Update, even in the first second.
	if article.ObjectType == model.ObjectQuestion && article.NotePoll != nil {
		addPollToObject(object, article.NotePoll)
	}
	if edited := articleActivityTime(article); edited.After(article.CreatedAt) {
		object["updated"] = edited.UTC().Format(activityEditTime)
	}
	if tags := articleHashtags(article); tags != nil {
		object["tag"] = tags
	}
	if images != nil {
		object["attachment"] = images
	}
	return object
}

// shortPostBody takes the pictures out of a rendered post: the text, and
// the pictures as attachments. A link, paragraph or figure left empty goes
// too.
func shortPostBody(rendered string) (string, []any) {
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + rendered + "</body>"))
	if err != nil {
		return rendered, nil
	}
	body := document.Find("body")
	var images []any
	body.Find("img").Each(func(_ int, image *goquery.Selection) {
		address := absoluteSiteURL(image.AttrOr("src", ""))
		if address != "" && len(images) < maxShortPostImages {
			attachment := map[string]any{"type": "Document", "url": address}
			if kind := imageMediaType(address); kind != "" {
				attachment["mediaType"] = kind
			} else {
				// A generic Document without a MIME type is unreadable to peers.
				// The source img tells us the category, even for extensionless URLs.
				attachment["type"] = "Image"
			}
			if alt := strings.TrimSpace(image.AttrOr("alt", "")); alt != "" {
				attachment["name"] = alt
			}
			images = append(images, attachment)
		}
		image.Remove()
	})
	// A linked picture left its link behind with nothing to click on.
	body.Find("a").Each(func(_ int, link *goquery.Selection) {
		if strings.TrimSpace(link.Text()) == "" && link.Children().Length() == 0 {
			link.Remove()
		}
	})
	body.Find("figure, p").Each(func(_ int, block *goquery.Selection) {
		if strings.TrimSpace(block.Text()) == "" && block.Children().Length() == 0 {
			block.Remove()
		}
	})
	body.Find("figure").Each(func(_ int, figure *goquery.Selection) {
		if figure.Find("img, video").Length() == 0 {
			// A caption without its picture reads as a paragraph. Text()
			// is decoded, so it is escaped again: unescaped, a caption that
			// shows "<b>" as text turned into real markup.
			figure.ReplaceWithHtml("<p>" + html.EscapeString(figure.Text()) + "</p>")
		}
	})
	out, err := body.Html()
	if err != nil {
		return rendered, images
	}
	return strings.TrimSpace(out), images
}

// imageMediaType names a picture's type from its address, when it says.
func imageMediaType(address string) string {
	extension := strings.ToLower(path.Ext(strings.SplitN(address, "?", 2)[0]))
	switch extension {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".avif":
		return "image/avif"
	}
	return ""
}
