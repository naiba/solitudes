package router

import "testing"

// Search fragments are cut from the indexed Markdown source, so without
// cleaning a reader saw "## Reading together" in the middle of a result.
func TestSearchFragmentDropsMarkdownSyntaxAndKeepsHighlights(t *testing.T) {
	for name, tc := range map[string]struct{ fragment, want string }{
		"heading markers inside a fragment": {
			"… the next collection. ## <mark>Reading</mark> together Each section ## Start <mark>reading</mark> Choose …",
			"… the next collection. <mark>Reading</mark> together Each section Start <mark>reading</mark> Choose …",
		},
		"heading marker at the start":  {"# <mark>Title</mark> text", "<mark>Title</mark> text"},
		"emphasis and inline code":     {"a **bold** and __strong__ `code` ~~gone~~ <mark>hit</mark>", "a bold and strong code gone <mark>hit</mark>"},
		"links and images keep labels": {"see [the <mark>guide</mark>](/visual-page) and ![a chart](/media/a.png)", "see the <mark>guide</mark> and a chart"},
		"blockquote marker":            {"&gt; quoted <mark>line</mark>\n&gt; ## next", "quoted <mark>line</mark>\nnext"},
		"comparison is kept":           {"when 5 &gt; 3 <mark>holds</mark>", "when 5 &gt; 3 <mark>holds</mark>"},
		"prose punctuation is kept":    {"C# and issue #12 cost 3 * 4 - 2 <mark>ok</mark>", "C# and issue #12 cost 3 * 4 - 2 <mark>ok</mark>"},
		"escaped html is untouched":    {"&lt;b&gt; <mark>tag</mark> &amp; more", "&lt;b&gt; <mark>tag</mark> &amp; more"},
	} {
		if got := searchFragmentText(tc.fragment); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
}
