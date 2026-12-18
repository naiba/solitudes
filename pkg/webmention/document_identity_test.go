package webmention

import "testing"

func TestDocumentIdentityAndBacklinks(t *testing.T) {
	source := mustURL(t, "https://author.example/note")
	for _, tc := range []struct {
		name, target, link string
		same               bool
	}{
		{"default HTTPS port", "https://Site.Example:443", "https://site.example/#reply", true},
		{"default HTTP port", "http://site.example/Story", "http://SITE.example:80/Story#part", true},
		{"scheme", "https://site.example/", "http://site.example/", false},
		{"path case", "https://site.example/Story", "https://site.example/story", false},
		{"escaped separator", "https://site.example/a%2Fb", "https://site.example/a/b", false},
		{"query", "https://site.example/story?a=1", "https://site.example/story?a=2", false},
		{"custom port", "https://site.example:8443/story", "https://site.example/story", false},
		{"IPv6 default port", "https://[2001:db8::1]/story", "https://[2001:DB8::1]:443/story#reply", true},
		{"IPv6 address ending in port digits", "https://[2001:db8::1]:8443/story", "https://[2001:db8::1:8443]/story", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if SameDocument(tc.target, tc.link) != tc.same || SameDocument(tc.link, tc.target) != tc.same {
				t.Errorf("document comparison for %q and %q, want same=%v", tc.target, tc.link, tc.same)
			}
			page := []byte("<a href='" + tc.link + "'>article</a>")
			if got := Inspect(page, source, tc.target); (got != nil) != tc.same {
				t.Errorf("backlink returned %+v, want verified=%v", got, tc.same)
			}
		})
	}
}
