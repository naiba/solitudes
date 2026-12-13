package router

import (
	"strings"
	"testing"
)

func fencedBlock(language, body string) string {
	fence := strings.Repeat(string(rune(96)), 3)
	return fence + language + "\n" + body + "\n" + fence
}

// The site footer hands these blocks to Vditor's browser renderers, which turn
// their text back into DOM: links on diagram nodes, HTML in chart tooltips,
// error messages written with innerHTML. Escaping on the server does not reach
// that layer, so for an editor they are privileged content like raw HTML.
func TestEditorContentAllowed_BrowserRenderedBlocksArePrivileged(t *testing.T) {
	adminDiagram := fencedBlock("mermaid", "graph TD\nA-->B")
	for _, tc := range []struct {
		name, original, proposed string
		allowed                  bool
	}{
		{"new mermaid diagram", "", fencedBlock("mermaid", "graph TD\nA-->B\nclick A href \"javascript:alert(1)\""), false},
		{"new chart", "", fencedBlock("echarts", "{\"tooltip\":{\"formatter\":\"<img src=x onerror=alert(1)>\"}}"), false},
		{"new graphviz diagram", "", fencedBlock("graphviz", "digraph { a [URL=\"javascript:alert(1)\"] }"), false},
		{"new diagram with capitalised language", "", fencedBlock("Mermaid", "graph TD\nA-->B"), false},
		{"new math block", "", "$$\n\\unknown{<img src=x onerror=alert(1)>}\n$$", false},
		{"new math fence", "", fencedBlock("math", "x^2"), false},
		{"ordinary code block", "", fencedBlock("go", "func main() {}"), true},
		{"code block that only mentions a diagram language", "", fencedBlock("text", "mermaid echarts math"), true},
		{"admin diagram preserved", adminDiagram, "edited text\n\n" + adminDiagram, true},
		{"admin diagram changed", adminDiagram, fencedBlock("mermaid", "graph TD\nA-->C"), false},
		{"admin diagram removed", adminDiagram, "edited text", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := editorContentAllowed(tc.original, tc.proposed); got != tc.allowed {
				t.Errorf("editorContentAllowed = %t, want %t\nrendered: %s", got, tc.allowed, mdRender("editor-permissions", tc.proposed))
			}
		})
	}
}
