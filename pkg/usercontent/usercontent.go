// Package usercontent renders Markdown written by readers: comments and
// profile introductions. Unlike article Markdown, written by trusted
// editors, it is rendered with a reduced feature set and then sanitized
// with an allowlist, so nothing a reader writes can run script, load a
// resource from another site, style the page, or take over page element IDs.
package usercontent

import (
	"html"
	"regexp"
	"strings"

	"github.com/88250/lute"
	"github.com/88250/lute/ast"
	"github.com/PuerkitoBio/goquery"
	"github.com/microcosm-cc/bluemonday"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// IntroductionIDPrefix starts every element ID in an introduction. Headings
// get IDs for in-page links; unprefixed, "# comments" produced id="comments"
// and collided with the page's own elements.
const IntroductionIDPrefix = "intro-"

var (
	commentEngine      = newEngine(false)
	introductionEngine = newEngine(true)
	commentPolicy      = newPolicy(false)
	introductionPolicy = newPolicy(true)
)

// newEngine builds a renderer for reader Markdown. Images are shown only
// through the site's image proxy (see finish), raw HTML is shown as the
// text that was typed, and features meant for editors are off.
// Comments also turn every line break into a break, as typed, and render
// headings as plain paragraphs.
func newEngine(introduction bool) *lute.Lute {
	engine := lute.New()
	engine.SetGFMTable(introduction)
	engine.SetGFMTaskListItem(false)
	engine.SetFootnotes(false)
	engine.SetEmoji(false)
	engine.SetInlineMath(false)
	engine.SetYamlFrontMatter(false)
	engine.SetToC(false)
	engine.SetAutoSpace(false)
	engine.SetFixTermTypo(false)
	engine.SetCodeSyntaxHighlight(false)
	engine.SetHeadingAnchor(false)
	engine.SetHeadingID(introduction)
	engine.SetSub(false)
	engine.SetSup(false)
	engine.SetGFMAutoLink(true)
	engine.SetSoftBreak2HardBreak(!introduction)
	renderers := engine.Md2HTMLRendererFuncs
	renderers[ast.NodeImage] = renderImage
	renderers[ast.NodeInlineHTML] = renderLiteralInlineHTML
	renderers[ast.NodeHTMLBlock] = renderLiteralHTMLBlock
	// Lute copies a fence's info string into a class attribute unescaped.
	renderers[ast.NodeCodeBlockFenceInfoMarker] = func(n *ast.Node, entering bool) (string, ast.WalkStatus) {
		if entering {
			n.CodeBlockInfo = []byte(html.EscapeString(string(n.CodeBlockInfo)))
		}
		return "", ast.WalkContinue
	}
	if !introduction {
		renderers[ast.NodeHeading] = func(n *ast.Node, entering bool) (string, ast.WalkStatus) {
			if entering {
				return "<p>", ast.WalkContinue
			}
			return "</p>\n", ast.WalkContinue
		}
	}
	return engine
}

// renderImage emits an <img> with the written address; finish either points
// it at the site's image proxy or turns it into a link. A reader's image
// never loads from another site in a visitor's browser.
func renderImage(n *ast.Node, entering bool) (string, ast.WalkStatus) {
	if !entering {
		return "", ast.WalkSkipChildren
	}
	dest := n.ChildByType(ast.NodeLinkDest)
	if dest == nil {
		return html.EscapeString(n.Text()), ast.WalkSkipChildren
	}
	return `<img src="` + html.EscapeString(string(dest.Tokens)) + `" alt="` + html.EscapeString(strings.TrimSpace(n.Text())) + `">`, ast.WalkSkipChildren
}

func renderLiteralInlineHTML(n *ast.Node, entering bool) (string, ast.WalkStatus) {
	if !entering {
		return "", ast.WalkSkipChildren
	}
	return html.EscapeString(string(n.Tokens)), ast.WalkSkipChildren
}

func renderLiteralHTMLBlock(n *ast.Node, entering bool) (string, ast.WalkStatus) {
	if !entering {
		return "", ast.WalkSkipChildren
	}
	text := html.EscapeString(strings.TrimRight(string(n.Tokens), "\n"))
	return "<p>" + strings.ReplaceAll(text, "\n", "<br>") + "</p>\n", ast.WalkSkipChildren
}

// newPolicy is the allowlist after rendering. Comments keep text structure
// and links; introductions add headings (with IDs), rules and tables, and
// in-page links to their own headings.
func newPolicy(introduction bool) *bluemonday.Policy {
	policy := bluemonday.NewPolicy()
	policy.AllowElements("p", "br", "strong", "em", "del", "s", "code", "pre", "blockquote", "ul", "ol", "li")
	policy.AllowAttrs("start").Matching(bluemonday.Integer).OnElements("ol")
	policy.AllowAttrs("href").OnElements("a")
	policy.AllowAttrs("src", "alt").OnElements("img")
	policy.AllowURLSchemes("http", "https", "mailto")
	policy.RequireParseableURLs(true)
	policy.RequireNoFollowOnLinks(true)
	if introduction {
		policy.AllowElements("h1", "h2", "h3", "h4", "h5", "h6", "hr", "table", "thead", "tbody", "tr", "th", "td")
		policy.AllowAttrs("id").Matching(headingIDPattern).OnElements("h1", "h2", "h3", "h4", "h5", "h6")
		// Only in-page links ("#heading") are relative; anything else must
		// name its site.
		policy.AllowRelativeURLs(true)
	}
	return policy
}

var headingIDPattern = regexp.MustCompile(`^[^\s"'<>&]{1,200}$`)

// ImageSource maps an image address to the address that serves it (the
// site's signed image proxy), or "" to show the image as a link instead.
type ImageSource func(raw string) string

// CommentHTML renders a comment. Links keep their real address; callers
// that send readers through the site's redirect page rewrite them. With a
// nil image source, images are links.
func CommentHTML(markdown string, image ImageSource) string {
	return finish(commentPolicy.Sanitize(commentEngine.MarkdownStr("comment", markdown)), "", image, nil, true)
}

// ExternalLink maps the address of a link to another site to the address
// the page links to (the site's redirect page).
type ExternalLink func(raw string) string

// CommentHTMLWithLinks renders a comment for a page: links to other sites
// (http:// and https:// addresses) go through external and open in a new
// tab. Done here, in the one pass over the rendered comment; done after,
// every comment on a page was parsed and written once more.
func CommentHTMLWithLinks(markdown string, image ImageSource, external ExternalLink) string {
	return finish(commentPolicy.Sanitize(commentEngine.MarkdownStr("comment", markdown)), "", image, external, true)
}

// IntroductionHTML renders a profile introduction with prefixed IDs.
func IntroductionHTML(markdown string, image ImageSource) string {
	return introductionHTML(markdown, image, true)
}

func introductionHTML(markdown string, image ImageSource, shorten bool) string {
	return finish(introductionPolicy.Sanitize(introductionEngine.MarkdownStr("introduction", markdown)), IntroductionIDPrefix, image, nil, shorten)
}

// finish marks links as user content and, for introductions, prefixes
// element IDs and the in-page links that point at them. With external,
// links to other sites go through it.
func finish(sanitized, idPrefix string, image ImageSource, external ExternalLink, shorten bool) string {
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + sanitized + "</body>"))
	if err != nil {
		return ""
	}
	body := document.Find("body")
	// Reader Markdown and remote HTML bypass the article renderer. Label
	// plain URL anchors before redirects and image fallbacks change them.
	if shorten {
		body.Find("a[href]").Each(func(_ int, link *goquery.Selection) {
			if link.Children().Length() != 0 {
				return
			}
			href := link.AttrOr("href", "")
			text := link.Text()
			if text == "" || text == href || href == "http://"+text {
				if label := ReadableLinkText(href); label != href {
					link.SetText(label)
				}
			}
		})
	}
	body.Find("img").Each(func(_ int, img *goquery.Selection) {
		src, _ := img.Attr("src")
		alt, _ := img.Attr("alt")
		served := ""
		if image != nil && src != "" {
			served = image(src)
		}
		if served != "" {
			img.SetAttr("src", served)
			img.SetAttr("loading", "lazy")
			img.SetAttr("decoding", "async")
			img.SetAttr("referrerpolicy", "no-referrer")
			return
		}
		label := alt
		if label == "" {
			label = src
		}
		if strings.HasPrefix(src, "https://") || strings.HasPrefix(src, "http://") {
			img.ReplaceWithHtml(`<a href="` + html.EscapeString(src) + `">` + html.EscapeString(label) + "</a>")
		} else {
			img.ReplaceWithHtml(html.EscapeString(label))
		}
	})
	body.Find("a[href]").Each(func(_ int, link *goquery.Selection) {
		href, _ := link.Attr("href")
		// Only in-page anchors may be relative: the introduction policy
		// allows relative links for them, and let "//other.site" (which
		// looks local) and "/admin/..." through. Others keep their words.
		lower := strings.ToLower(href)
		if !strings.HasPrefix(href, "#") && !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "mailto:") {
			link.ReplaceWithSelection(link.Contents())
			return
		}
		link.SetAttr("rel", "nofollow ugc noopener noreferrer")
		if external != nil && (strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://")) {
			link.SetAttr("href", external(href))
			link.SetAttr("target", "_blank")
		}
		if !strings.HasPrefix(href, "#") {
			return
		}
		if idPrefix == "" {
			link.RemoveAttr("href")
			return
		}
		// IDs and in-page links are lowercased: Lute keeps the heading's
		// case ("What-I-read") while people link the way GitHub taught them
		// ("#what-i-read"), and the link went nowhere.
		link.SetAttr("href", "#"+idPrefix+strings.ToLower(strings.TrimPrefix(href, "#")))
	})
	body.Find("[id]").Each(func(_ int, element *goquery.Selection) {
		id, _ := element.Attr("id")
		element.SetAttr("id", idPrefix+strings.ToLower(id))
	})
	out, err := body.Html()
	if err != nil {
		return ""
	}
	return out
}

// CommentText is a comment as plain text on one line, for excerpts,
// notifications and other places that cannot show formatting.
func CommentText(markdown string) string {
	var text strings.Builder
	WalkCommentText(markdown, func(s string, _ bool) { text.WriteString(s) })
	return strings.Join(strings.Fields(text.String()), " ")
}

// WalkCommentText strips formatting but keeps track of literal text. Once
// flattened, a shortcode in a link, code sample or image description would
// be indistinguishable from an emoji the author intended to display.
func WalkCommentText(markdown string, visit func(text string, literal bool)) {
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + commentPolicy.Sanitize(commentEngine.MarkdownStr("comment", markdown)) + "</body>"))
	if err != nil {
		return
	}
	var walk func(*xhtml.Node, bool)
	walk = func(n *xhtml.Node, literal bool) {
		if n.Type == xhtml.TextNode {
			visit(n.Data, literal)
			return
		}
		switch n.DataAtom {
		case atom.A, atom.Code, atom.Pre:
			literal = true
		case atom.Img:
			// Only the description belongs in a summary, never the image URL.
			alt := goquery.NewDocumentFromNode(n).AttrOr("alt", "")
			visit(strings.TrimSpace("🖼 "+strings.TrimSpace(alt)), true)
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child, literal)
		}
		switch n.DataAtom {
		case atom.Br, atom.P, atom.Li, atom.Pre, atom.Blockquote:
			visit(" ", true)
		}
	}
	walk(document.Find("body").Get(0), false)
}
