package router

import "testing"

// A cut excerpt has to say it was cut: "…A thoughtful conversation. A tho"
// read as a typo on the reader circle and the home page.
func TestClipTextMarksOnlyCutTextWithAnEllipsis(t *testing.T) {
	for name, tc := range map[string]struct {
		text  string
		limit int
		want  string
	}{
		"short text is returned as written": {"Agreed.", 160, "Agreed."},
		"text of exactly the limit":         {"abcde", 5, "abcde"},
		"cut text ends with an ellipsis":    {"abcdefgh", 5, "abcd…"},
		"no space before the ellipsis":      {"abc defgh", 5, "abc…"},
		"counts characters, not bytes":      {"记录阅读与写作", 4, "记录阅…"},
		"non-positive limit":                {"abc", 0, ""},
	} {
		if got := clipText(tc.text, tc.limit); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}
