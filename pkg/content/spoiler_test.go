package content

import (
	"strings"
	"testing"
)

func TestSpoilersUseClosedMarkdownBlocks(t *testing.T) {
	if err := ValidateSpoilers("```spoiler\nEarly access: next week\n```"); err != nil {
		t.Errorf("rejected ordinary prose in a spoiler: %v", err)
	}
	for _, body := range []string{"", "text with spoiler", "`spoiler`", "\x60\x60\x60\x60md\n```spoiler\nexample\n```\n\x60\x60\x60\x60"} {
		if err := ValidateSpoilers(body); err != nil || WithoutSpoilers(body) != body {
			t.Errorf("changed example %q: %v", body, err)
		}
	}
	for _, body := range []string{"```spoiler\nsecret", "```spoiler\n   \n```", "~~~~spoiler\n```access:members\nx\n```\n~~~~"} {
		if err := ValidateSpoilers(body); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
	body := "opening\n\n```spoiler\nfirst\n```\n\n~~~spoiler\nsecond\n~~~\n\ncredits"
	if err := ValidateSpoilers(body); err != nil {
		t.Fatal(err)
	}
	preview := WithoutSpoilers(body)
	if !strings.Contains(preview, "opening") || !strings.Contains(preview, "credits") || strings.Contains(preview, "first") || strings.Contains(preview, "second") {
		t.Fatalf("preview: %s", preview)
	}
}
