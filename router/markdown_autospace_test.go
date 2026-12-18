package router

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/88250/lute"
	"github.com/88250/lute/ast"
	"github.com/88250/lute/editor"
	"github.com/88250/lute/render"
)

// The linear autoSpace must space text exactly as Lute's quadratic Space0.
func TestAutoSpaceMatchesLute(t *testing.T) {
	pieces := []string{"中", "文", "字", "測", "試", "か", "カ", "ー", "한", "글", "a", "Z", "x", "1", "9", "0", " ", "\t", "\n",
		".", ",", "!", "?", "(", ")", "%", "@", "~", "=", "#", "-", "_", "/", "，", "。", "！", "（", "）", "Ａ", "１",
		"\uFE0F", "😀", "❤", "ing", "in", "g", "\u0007", "\u200b", string(editor.CaretRune), "é", "ß", "Ω"}
	cases := []string{"", "中文English中文", "打码ing", "中ing文", "1\uFE0F", "9\uFE0F中", "10\uFE0Fa", "a\uFE0F中", "使用Go语言",
		"100%中", "@用户a", "中文，English。", "Ｇｏ语言", "中" + string(editor.CaretRune) + "a"}
	random := rand.New(rand.NewSource(20261215))
	for i := 0; i < 20000; i++ {
		var text strings.Builder
		for n := random.Intn(24); n > 0; n-- {
			text.WriteString(pieces[random.Intn(len(pieces))])
		}
		cases = append(cases, text.String())
	}
	for _, text := range cases {
		if got, want := autoSpace(text), render.Space0(text); got != want {
			t.Fatalf("autoSpace(%q) = %q, Lute gives %q", text, got, want)
		}
	}
}

// The site's Markdown renders as it did with Lute's own text rendering.
func TestLinearAutoSpaceRendersMarkdownAsLute(t *testing.T) {
	if !luteEngine.RenderOptions.AutoSpace || luteEngine.RenderOptions.FixTermTypo {
		t.Fatal("renderAutoSpacedText stands for Lute's text rendering with AutoSpace on and FixTermTypo off only")
	}
	reference := lute.Lute{ParseOptions: luteEngine.ParseOptions, RenderOptions: luteEngine.RenderOptions,
		Md2HTMLRendererFuncs: map[ast.NodeType]render.ExtRendererFunc{}}
	for nodeType, renderer := range luteEngine.Md2HTMLRendererFuncs {
		if nodeType != ast.NodeText {
			reference.Md2HTMLRendererFuncs[nodeType] = renderer
		}
	}
	documents := []string{
		"# 标题Title\n\n使用Go语言写的博客，支持Markdown和**粗体bold**以及*斜体italic*。\n\n> 引用quote文字\n",
		"- 列表item一\n- 第二item\n\n1. 有序list\n2. 打码ing中\n",
		"链接[中文link](https://example.com/中文)和`code代码`，还有<https://example.org>。\n",
		"| 表头A | B列 |\n|---|---|\n| 中a | b文 |\n",
		"emoji 1\uFE0F⃣ 和 ❤\uFE0F 以及😀文字。H~2~O与x^2^\n",
		"```go\nfunc 中文() {}\n```\n\n段落<b>原样</b> & 转义<script>",
		strings.Repeat("长段落mixed中英文text内容。", 200),
	}
	for _, document := range documents {
		if got, want := luteEngine.MarkdownStr("", document), reference.MarkdownStr("", document); got != want {
			t.Fatalf("rendering %q changed:\n got %s\nwant %s", document, got, want)
		}
	}
}
