package router

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// openTags reads the elements still open at the end of a template text,
// innermost last; template actions inside a tag are kept as attributes.
var templateTag = regexp.MustCompile(`<(/?)([a-zA-Z][a-zA-Z0-9]*)((?:[^>{]|\{\{[^}]*\}\})*)>`)

var voidElements = map[string]bool{"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true,
	"input": true, "link": true, "meta": true, "source": true, "track": true, "wbr": true}

func openTags(text string) []string {
	var stack []string
	for _, match := range templateTag.FindAllStringSubmatch(text, -1) {
		name := strings.ToLower(match[2])
		switch {
		case match[1] == "/":
			for i := len(stack) - 1; i >= 0; i-- {
				if strings.HasPrefix(stack[i], name+" ") || stack[i] == name {
					stack = stack[:i]
					break
				}
			}
		case voidElements[name] || strings.HasSuffix(match[3], "/"):
		default:
			stack = append(stack, name+" "+match[3])
		}
	}
	return stack
}

// The footers render diagrams, formulas and media players in the author's
// Markdown only. Run over the whole page, the media renderer turned a link
// to a video in a reader's introduction into a player that loaded the
// video's site for every visitor, against the rule that readers' text loads
// nothing from other sites (pkg/usercontent).
func TestOnlyAuthorMarkdownIsRenderedInThePage(t *testing.T) {
	t.Chdir("..")
	themes, err := filepath.Glob("resource/themes/site/*/templates")
	if err != nil || len(themes) == 0 {
		t.Fatalf("themes: %v %v", themes, err)
	}
	// With embedded polls the handler has already rendered the Markdown
	// around each poll. Those blocks need the same scope as a plain article.
	authorMarkdown := regexp.MustCompile(`\(md |\(articleMarkdown |\(noteHTML |\(publicationHTML |\.HTML\s*\|\s*localEmojiHTML`)
	for _, dir := range themes {
		footer, err := os.ReadFile(filepath.Join(dir, "footer.html"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(footer), "render(document") || !strings.Contains(string(footer), `querySelectorAll("[data-author-markdown]")`) {
			t.Errorf("%s/footer.html renders more than the author's Markdown", dir)
		}
		files, _ := filepath.Glob(filepath.Join(dir, "*.html"))
		for _, file := range files {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			for _, at := range authorMarkdown.FindAllStringIndex(text, -1) {
				open := openTags(text[:at[0]])
				if len(open) == 0 || !strings.Contains(open[len(open)-1], "data-author-markdown") {
					line := strings.Count(text[:at[0]], "\n") + 1
					t.Errorf("%s:%d: the author's Markdown is not inside an element marked data-author-markdown (open: %q)", file, line, open)
				}
			}
		}
	}
}
