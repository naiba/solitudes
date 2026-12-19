package usercontent

import (
	"strings"
	"testing"
)

func TestReadableLinkTextBoundaries(t *testing.T) {
	long := strings.Repeat("界", 30)
	for raw, want := range map[string]string{
		"https://www.xn--fsqu00a.xn--0zwm56d:8443/%E4%B8%AD/": "例子.测试:8443/中",
		"https://blog.example/?":                              "blog.example/?",
		"https://blog.example/p/?q=one#ref":                   "blog.example/p/?q=one#ref",
		"https://[2001:db8::2]:8443/p":                        "[2001:db8::2]:8443/p",
		"https://blog.example/" + long + "文":                  "blog.example/" + long + "文",
		"https://blog.example/" + long + "文图":                 "blog.example/" + long + "…",
		"https://blog.example/" + long + "?q=x":               "blog.example/" + long + "…",
	} {
		if got := ReadableLinkText(raw); got != want {
			t.Errorf("%q => %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{"", "/relative", "//host/path", "https://user@example.org/p", "mailto:user@example.org", "https://example.org/%zz"} {
		if got := ReadableLinkText(raw); got != raw {
			t.Errorf("unexpected rewrite of %q to %q", raw, got)
		}
	}
}
