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

// The highlighter cuts a fragment wherever its window falls, often inside a
// link or an image. What is left of the syntax is not prose: a result read
// "…dcode-app) 做各种事情" and ended "支持阴历。![Screenshot20260220at092357…".
func TestSearchFragmentDropsMarkdownCutAtItsEdges(t *testing.T) {
	for name, tc := range map[string]struct{ fragment, want string }{
		"the tail of a link target at the start":   {"…dcode-app) 做各种事情，<mark>AI</mark> 时代", "…做各种事情，<mark>AI</mark> 时代"},
		"the tail of an image target at the start": {"…26dc.png) 链接 <mark>AI</mark> 用 Go", "…链接 <mark>AI</mark> 用 Go"},
		"an image cut inside its label":            {"支持阴历。![Screenshot20260220at092357…", "支持阴历。…"},
		"a link cut inside its target":             {"read <mark>the</mark> [field guide](https://example.com/gui…", "read <mark>the</mark> field guide…"},
		"a link cut inside its label":              {"<mark>read</mark> the [field gui…", "<mark>read</mark> the field gui…"},
		"each fragment has its own edges":          {"…a.png) one <mark>hit</mark>\n…b.png) two ![sho…", "…one <mark>hit</mark>\n…two …"},
		"a closing bracket in prose is kept":       {"…(see chapter 3) for the <mark>proof</mark>", "…(see chapter 3) for the <mark>proof</mark>"},
		"a word cut at the start is kept":          {"…i（一个第三方的 <mark>agent</mark> web ui）来使用", "…i（一个第三方的 <mark>agent</mark> web ui）来使用"},
		"an index in prose is kept":                {"…the value of items[0] is <mark>nil</mark>…", "…the value of items[0] is <mark>nil</mark>…"},
		"an option letter at the very start":       {"a) the first <mark>option</mark>", "a) the first <mark>option</mark>"},
		"a cut image whose target was reached":     {"之后的事情 ![流程图](/upload/flow-cha…", "之后的事情 …"},
	} {
		if got := searchFragmentText(tc.fragment); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
}
