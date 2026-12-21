package router

import (
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

// A Markdown pattern in a code sample or a comment isn't an image.
// Read the same rendered src as a browser, excluding captions and keeping
// reference links, balanced parentheses and inline HTML in document order.
func mdFirstImage(markdown string) string {
	if !strings.Contains(markdown, "![") && !strings.Contains(markdown, "<") {
		return ""
	}
	return firstRenderedImage(mdRender("", markdown))
}

func firstRenderedImage(rendered string) string {
	tokens := html.NewTokenizer(strings.NewReader(rendered))
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken, html.SelfClosingTagToken:
			name, more := tokens.TagName()
			if string(name) != "img" {
				continue
			}
			for more {
				key, value, next := tokens.TagAttr()
				if string(key) == "src" {
					if src := strings.TrimSpace(string(value)); src != "" {
						return src
					}
					break
				}
				more = next
			}
		}
	}
}

// articleMarkdown enhances standalone images only; comments, feeds and inline
// icons retain the regular Markdown renderer and links keep their destinations.
func articleMarkdown(id, raw string) string {
	return enhanceArticleImages(mdRender(id, raw))
}

func enhanceArticleImages(rendered string) string {
	if !strings.Contains(rendered, "<img") {
		return rendered
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rendered))
	if err != nil {
		return rendered
	}
	doc.Find("p").Each(func(_ int, paragraph *goquery.Selection) {
		images := paragraph.Find("img")
		if images.Length() != 1 {
			return
		}
		standalone := paragraph.Clone()
		standalone.Find("img").Remove()
		if strings.TrimSpace(standalone.Text()) != "" || standalone.Find("br, code, video, iframe").Length() != 0 {
			return
		}
		// A figure inside a paragraph is invalid HTML: replace the paragraph itself
		// so crawlers and browsers see the same image/caption association without JS.
		paragraph.Get(0).Data = "figure"
		paragraph.Get(0).DataAtom = 0
		paragraph.AddClass("article-image")
		if caption := strings.TrimSpace(images.AttrOr("title", "")); caption != "" {
			node := &html.Node{Type: html.ElementNode, Data: "figcaption"}
			node.AppendChild(&html.Node{Type: html.TextNode, Data: caption})
			paragraph.AppendNodes(node)
		}
	})
	result, err := doc.Find("body").Html()
	if err != nil {
		return rendered
	}
	return result
}
