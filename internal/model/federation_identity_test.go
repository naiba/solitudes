package model

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestFederationBlockIdentity(t *testing.T) {
	for _, tc := range []struct{ kind, raw, want string }{
		{FediverseBlockDomain, "  例子.测试.:8443 ", "xn--fsqu00a.xn--0zwm56d"},
		{FediverseBlockDomain, "[2001:db8::2]:443", "2001:db8::2"},
		{FediverseBlockActor, "HTTPS://SOCIAL.Example.:443/Users/Ada?view=full#profile", "https://social.example/Users/Ada?view=full"},
		{FediverseBlockActor, "http://[2001:db8::2]:80/a", "http://[2001:db8::2]/a"},
		{FediverseBlockActor, "https://例子.测试:8443/a%2Fb", "https://xn--fsqu00a.xn--0zwm56d:8443/a%2Fb"},
	} {
		got, err := NormalizeBlockTarget(tc.kind, tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("%s => %q, want %q (%v)", tc.raw, got, tc.want, err)
		}
	}
	label := strings.Repeat("a", 63)
	maximum := strings.Repeat(label+".", 3) + label[:61]
	for _, valid := range []string{label, maximum} {
		if got, err := NormalizeBlockHost(valid); err != nil || got != valid {
			t.Errorf("valid %d byte host rejected: %v", len(valid), err)
		}
	}
	for _, invalid := range []string{"", " ", ".", ".example", "bad..example", label + "a.example", maximum + "a"} {
		if got, err := NormalizeBlockHost(invalid); !errors.Is(err, ErrBlockTargetHost) || got != "" {
			t.Errorf("invalid host %q returned %q, %v", invalid, got, err)
		}
	}
	if _, err := NormalizeBlockTarget(FediverseBlockActor, "/users/ada"); !errors.Is(err, ErrBlockTargetHost) {
		t.Error("relative actor accepted")
	}
}

func TestWebmentionDocumentAndReactionIdentity(t *testing.T) {
	const source = "https://blog.example/post?lang=en"
	const alias = "https://BLOG.example:443/post?lang=en#reply"
	const actor = "https://blog.example/actor"
	if WebmentionSourceDigest(source, "") != WebmentionSourceDigest(alias, "") || WebmentionSourceDigest(source, "") == WebmentionSourceDigest(source+"&page=2", "") {
		t.Error("fragment, query or port changed the wrong document identity")
	}
	if WebmentionSourceDigest(source+"#like", actor) == WebmentionSourceDigest(source+"#boost", actor) {
		t.Error("separate activity IDs collapsed into a single document")
	}
	published := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	received := published.Add(time.Hour)
	for _, kind := range []string{"", "like", "repost", "bookmark", "reply", "mention"} {
		w := Webmention{Type: kind, CreatedAt: received}
		if w.IsResponse() != (kind == "reply" || kind == "mention") || !w.Date().Equal(received) {
			t.Errorf("type or fallback date for %q", kind)
		}
		w.PublishedAt = &published
		if !w.Date().Equal(published) {
			t.Errorf("lost publication date for %q", kind)
		}
	}
	if !(Webmention{}).Date().IsZero() {
		t.Error("empty mention invented a date")
	}
}
