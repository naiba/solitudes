package router

import (
	"strings"
	"testing"
)

func TestAutolinkDisplaysReadableShortURL(t *testing.T) {
	cases := []struct {
		markdown string
		wantText string
	}{
		{"see https://xn--fiqs8s.com/a/b?c=1 ok", ">中国.com/a/b?c=1</a>"},
		{"<https://example.com/>", ">example.com</a>"},
		{"<https://example.com/?a=1>", ">example.com/?a=1</a>"},
		{"www.example.com/x", ">example.com/x</a>"},
		{"http://example.com:8080/docs", ">example.com:8080/docs</a>"},
		{"https://example.com/abcdefghijklmnopqrstuvwxyz0123456789", ">example.com/abcdefghijklmnopqrstuvwxyz0123…</a>"},
		{"[读这里](https://example.com/page)", ">读这里</a>"},
	}
	for _, tc := range cases {
		rendered := luteEngine.MarkdownStr("", tc.markdown)
		if !strings.Contains(rendered, tc.wantText) {
			t.Errorf("render %q = %q, want link text %q", tc.markdown, rendered, tc.wantText)
		}
		// Direct links, so a Webmention receiver finds the link it verifies.
		if strings.Contains(rendered, "/r/go") || !strings.Contains(rendered, `href="http`) {
			t.Errorf("render %q = %q, want a direct link", tc.markdown, rendered)
		}
	}
}
