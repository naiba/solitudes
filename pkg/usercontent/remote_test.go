package usercontent

import (
	"regexp"
	"strings"
	"testing"
)

func TestRemoteHTMLKeepsTextAndDropsWhatCouldHarm(t *testing.T) {
	raw := `<h1>Big title</h1><p>Hi <a href="https://example.social/@bob" class="mention" onclick="x()">@<span>bob</span></a>
<a href="https://example.com/a/very/long/path"><span class="invisible">https://</span><span class="ellipsis">example.com/a/very</span><span class="invisible">/long/path</span></a></p>
<script>alert(1)</script><img src="https://cdn.example/p.png" alt="a cat" onerror="x()"><img src="/relative.png" alt="rel">
<p style="color:red">styled</p><iframe src="https://evil.example"></iframe>`
	proxied := func(address string) string {
		if strings.HasPrefix(address, "https://") {
			return "/r/img?u=" + address
		}
		return ""
	}
	out := RemoteHTML(raw, proxied)
	for _, want := range []string{"<h3>Big title</h3>", `<img src="/r/img?u=https://cdn.example/p.png" alt="a cat"`, "example.com/a/very…", `rel="nofollow ugc noopener noreferrer"`, "<p>styled</p>"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	for _, unwanted := range []string{"<script", "onclick", "onerror", "style=", "<iframe", "/long/path</", "https://</", "<h1", "class="} {
		if strings.Contains(out, unwanted) {
			t.Errorf("kept %q in %s", unwanted, out)
		}
	}
	// Looked for in the text, outside the tags: in the whole output, the
	// rel attribute of every link matched, and the check never failed.
	if text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(out, ""); !regexp.MustCompile(`\brel\b`).MatchString(text) || strings.Contains(out, `src="/relative.png"`) {
		t.Errorf("a relative image must become its description: %s", out)
	}
	if text := RemoteText(raw); !strings.Contains(text, "Big title Hi @bob example.com/a/very…") || strings.Contains(text, "alert") {
		t.Errorf("plain text %q", text)
	}
}
