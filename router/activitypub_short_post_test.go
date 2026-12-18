package router

import (
	"strings"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func useShortPostTestSite(t *testing.T) {
	t.Helper()
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "blog.test"
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
}

func TestShortPostBodyKeepsAnEscapedCaptionAsText(t *testing.T) {
	useShortPostTestSite(t)
	body, images := shortPostBody(`<figure><img src="/upload/cat.png" alt="cat"><figcaption>a &lt;b&gt;bold&lt;/b&gt; cat</figcaption></figure>`)
	if len(images) != 1 {
		t.Fatalf("images = %v, want the picture as one attachment", images)
	}
	if strings.Contains(body, "<b>") {
		t.Fatalf("body = %q: the caption's escaped markup became a tag", body)
	}
	if !strings.Contains(body, "<p>a &lt;b&gt;bold&lt;/b&gt; cat</p>") {
		t.Fatalf("body = %q, want the caption as an escaped paragraph", body)
	}
}

func TestShortPostBodyDropsALinkLeftEmpty(t *testing.T) {
	useShortPostTestSite(t)
	body, images := shortPostBody(`<p>Morning walk</p><p><a href="/upload/full.jpg"><img src="/upload/thumb.jpg" alt="path"></a></p>`)
	if len(images) != 1 {
		t.Fatalf("images = %v, want the linked picture as one attachment", images)
	}
	attachment := images[0].(map[string]any)
	if attachment["url"] != "https://blog.test/upload/thumb.jpg" || attachment["mediaType"] != "image/jpeg" || attachment["name"] != "path" {
		t.Fatalf("attachment = %v", attachment)
	}
	if body != "<p>Morning walk</p>" {
		t.Fatalf("body = %q, want only the text paragraph", body)
	}
}
