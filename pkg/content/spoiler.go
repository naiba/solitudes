package content

import (
	"errors"
	"strings"

	"github.com/88250/lute"
	"github.com/88250/lute/ast"
	"github.com/88250/lute/parse"
	"github.com/88250/lute/render"
)

var ErrSpoiler = errors.New("use a closed, nonempty spoiler fence; place access rules outside spoilers")

// Only a fenced block with this exact language is a spoiler. Examples inside
// other code blocks and inline code must stay literal.
func IsSpoiler(n *ast.Node) bool {
	return n.Type == ast.NodeCodeBlock && n.IsFencedCodeBlock && strings.TrimSpace(string(n.CodeBlockInfo)) == "spoiler"
}

func ValidateSpoilers(markdown string) error {
	if !strings.Contains(markdown, "spoiler") {
		return nil
	}
	// Validate even fragments visible only to the author. A permission fence
	// hidden inside a code block would otherwise bypass the access filter.
	expanded, err := Filter(markdown, func(string) bool { return true }, nil)
	if err != nil {
		return err
	}
	engine := lute.New()
	tree := parse.Block("", []byte(expanded), engine.ParseOptions)
	ast.Walk(tree.Root, func(n *ast.Node, entering bool) ast.WalkStatus {
		if entering && IsSpoiler(n) {
			// Block parsing preserves the real close marker and stores the body on the block.
			body := string(n.Tokens)
			// The word "access:" in prose does not create an access fence.
			if len(n.CodeBlockCloseFence) == 0 || strings.TrimSpace(body) == "" || Public(body) != body {
				err = ErrSpoiler
				return ast.WalkStop
			}
		}
		return ast.WalkContinue
	})
	return err
}

// WithoutSpoilers is for previews that cannot offer a reveal control.
// The caller must apply access restrictions first.
func WithoutSpoilers(markdown string) string {
	if !strings.Contains(markdown, "spoiler") {
		return markdown
	}
	engine := lute.New()
	tree := parse.Parse("", []byte(markdown), engine.ParseOptions)
	var blocks []*ast.Node
	ast.Walk(tree.Root, func(n *ast.Node, entering bool) ast.WalkStatus {
		if entering && IsSpoiler(n) {
			blocks = append(blocks, n)
		}
		return ast.WalkContinue
	})
	if len(blocks) == 0 {
		return markdown
	}
	for _, block := range blocks {
		block.Unlink()
	}
	return string(render.NewFormatRenderer(tree, engine.RenderOptions, engine.ParseOptions).Render())
}
