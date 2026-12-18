package router

import (
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/pkg/usercontent"
)

// twoPassCommentHTML is how comments were shown before their links were
// rewritten in usercontent's pass: rendered, then parsed and written again.
func twoPassCommentHTML(t *testing.T, content string) string {
	t.Helper()
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + usercontent.CommentHTML(content, proxiedImageURL) + "</body>"))
	if err != nil {
		t.Fatal(err)
	}
	body := document.Find("body")
	body.Find("a[href]").Each(func(_ int, link *goquery.Selection) {
		href, _ := link.Attr("href")
		if strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://") {
			link.SetAttr("href", externalLink(href))
			link.SetAttr("target", "_blank")
		}
	})
	out, err := body.Html()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCommentHTMLInOnePassMatchesTwoPasses(t *testing.T) {
	comments := []string{
		"Plain text.",
		"Line one\nline two\n\nNew paragraph with **bold**, *em*, ~~gone~~ and `code`.",
		"A [link](https://example.com/a?b=1&c=2 \"title\") and HTTP://EXAMPLE.COM/upper and <https://auto.example/x>.",
		"mailto: [mail](mailto:someone@example.com), relative [page](/admin/x), anchor [here](#top), scheme-less //other.example/",
		"![a dog](https://images.example/dog.png) and ![](relative.png) and [![nested](https://images.example/n.png)](https://example.com/n)",
		"> quote with [link](https://example.org)\n\n- one\n- two [x](http://plain.example)\n\n1. first\n2. second",
		"```go\nfunc main() {}\n```\n\n<b>raw html</b> <script>alert(1)</script> & < >",
		"# heading becomes a paragraph\n\nwww.bare-link.example and https://example.com/中文?q=测试",
	}
	for _, comment := range comments {
		if got, want := string(commentHTML(comment, true)), twoPassCommentHTML(t, comment); got != want {
			t.Fatalf("%q:\n one pass %s\ntwo passes %s", comment, got, want)
		}
	}
}
