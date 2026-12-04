package content

import (
	"strings"
	"testing"
)

func TestReadingStatsCountsProseInBothScriptsAndNeverHiddenFragments(t *testing.T) {
	for name, tc := range map[string]struct {
		markdown       string
		words, minutes int
	}{
		"empty":                    {"", 0, 0},
		"a few latin words":        {"Hello **world**, this is `code` and a [link](https://example.com).", 8, 1},
		"chinese counts per glyph": {"写作并非一次完成。", 8, 1},
		"mixed":                    {"用 Go 写一个 blog，很快。", 8, 1},
		"headings count, code blocks and images do not": {"# Title here\n\nBody text.\n\n```go\nfunc main() {}\n```\n\n![alt text](https://image.example/a.png)", 4, 1},
		// A restricted fragment must not change what an anonymous reader is told.
		"hidden fragments are not counted": {"Open words here.\n\n```access:members\n" + strings.Repeat("secret ", 500) + "\n```\n", 3, 1},
		"long latin text":                  {strings.Repeat("word ", 690), 690, 3},
		"long chinese text":                {strings.Repeat("字", 1250), 1250, 4},
	} {
		words, minutes := ReadingStats(tc.markdown)
		if words != tc.words || minutes != tc.minutes {
			t.Errorf("%s: got %d words, %d minutes; want %d, %d", name, words, minutes, tc.words, tc.minutes)
		}
	}
	// The second call is served from the cache and must agree with the first.
	first, _ := ReadingStats("cache me twice")
	second, _ := ReadingStats("cache me twice")
	if first != 3 || second != 3 {
		t.Fatalf("cached result differs: %d, %d", first, second)
	}
}
