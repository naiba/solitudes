package router

import (
	"html"
	"strings"

	"github.com/88250/lute/ast"
	"github.com/88250/lute/parse"
	"github.com/88250/lute/render"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/content"
	"github.com/naiba/solitudes/pkg/usercontent"
)

// The site can fold one block. ActivityPub peers only understand a warning
// on the whole object. Use the same filtered Markdown for both presentations.
func renderNote(id, markdown, spoilerLabel string) (string, bool) {
	if !strings.Contains(markdown, "spoiler") {
		return mdRender(id, markdown), false
	}
	tree := parse.Parse(id, []byte(markdown), luteEngine.ParseOptions)
	found := false
	ast.Walk(tree.Root, func(n *ast.Node, entering bool) ast.WalkStatus {
		if !entering || !content.IsSpoiler(n) {
			return ast.WalkContinue
		}
		code := n.ChildByType(ast.NodeCodeBlockCode)
		if code == nil {
			return ast.WalkSkipChildren
		}
		found = true
		// An editor could have saved arbitrary HTML here when this was inert
		// example code. Render the inner Markdown with the untrusted-text policy.
		// The outer filter treats code as opaque. Never activate nested
		// restricted sections saved before spoiler validation existed.
		inner := usercontent.CommentHTML(content.Public(string(code.Tokens)), func(src string) string { return src })
		if spoilerLabel != "" {
			inner = `<details class="spoiler"><summary>` + html.EscapeString(spoilerLabel) + `</summary>` + inner + `</details>`
		}
		n.Type = ast.NodeHTMLBlock
		n.Tokens = []byte(inner)
		for n.FirstChild != nil {
			n.FirstChild.Unlink()
		}
		return ast.WalkSkipChildren
	})
	renderer := render.NewHtmlRenderer(tree, luteEngine.RenderOptions, luteEngine.ParseOptions)
	for typ, fn := range luteEngine.Md2HTMLRendererFuncs {
		renderer.ExtRendererFuncs[typ] = fn
	}
	return string(renderer.Render()), found
}

func noteHTML(a model.Article, label string) string {
	body, _ := renderNote(a.GetIndexID(), a.Content, label)
	return body
}

func publicationHTML(a model.Article, label string) string {
	if !a.IsShortPost() {
		return articleMarkdown(a.GetIndexID(), a.Content)
	}
	return enhanceArticleImages(noteHTML(a, label))
}

func warningSummary(warning string, spoiler bool) string {
	if warning == "" && spoiler {
		return "Spoiler"
	}
	return warning
}

func statusHTML(p *model.FederatedStatus, label string) (string, bool) {
	if p.Markdown {
		return renderNote(p.ID, p.Body, label)
	}
	return "<p>" + strings.ReplaceAll(html.EscapeString(p.Body), "\n", "<br>") + "</p>", false
}
