package router

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/mmcdole/gofeed"
)

func TestFeedEntryIdentity(t *testing.T) {
	const source = "https://reader.example/news?key=secret"
	const final = "https://cdn.example/rss/index?key=redirect"
	const article = "https://cdn.example/rss/article"
	const alias = "https://CDN.example:443/rss/index?key=redirect#item"
	base, err := url.Parse("https://cdn.example/rss/index")
	if err != nil {
		t.Fatal(err)
	}
	// Freeze the storage format independently of the production key builder.
	key := func(identity string) string {
		return fmt.Sprintf("feed:%x", sha256.Sum256([]byte(source+"\x00"+identity)))
	}
	for _, tc := range []struct {
		name, link, guid, identity, public string
		previous                           string
	}{
		{"relative article", "article", "changed", "link\x00" + article, article, ""},
		{"same bytes as link", "", article, "guid\x00" + article, "", ""},
		{"fragment", " #part ", "", "fragment\x00#part", "", ""},
		{"fragment with GUID", "#part", " entry ", "guid\x00entry", "", "fragment\x00#part"},
		{"subscription document", source + "#item", "entry", "guid\x00entry", "", "link\x00" + source + "#item"},
		{"redirect alias", alias, "entry", "guid\x00entry", "", "link\x00" + alias},
		{"no GUID", final, "", "link\x00" + final, "", ""},
		{"invalid GUID fallback", "#part", "a\x00b", "fragment\x00#part", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := &gofeed.Item{Link: tc.link, GUID: tc.guid}
			got, ok := identifyFeedEntry(base, source, final, item)
			var previous string
			if tc.previous != "" {
				previous = key(tc.previous)
			}
			if !ok || got.objectID != key(tc.identity) || got.link != tc.public || got.previousIdentity != previous {
				t.Fatalf("identity %+v ok=%t want %s public=%q previous=%v", got, ok, key(tc.identity), tc.public, previous)
			}
			other, ok := identifyFeedEntry(base, source+"-other", final, item)
			if !ok || other.objectID == got.objectID {
				t.Error("different subscriptions share an entry key")
			}
		})
	}
	for _, guid := range []string{"", " ", "entry\x00suffix", strings.Repeat("a", 2049)} {
		if _, ok := identifyFeedEntry(base, source, final, &gofeed.Item{GUID: guid}); ok {
			t.Errorf("accepted invalid GUID of length %d", len(guid))
		}
	}
}

func FuzzFeedFragmentIdentity(f *testing.F) {
	f.Add("section", "entry")
	f.Add("#", "文章")
	f.Add("part?token=secret", strings.Repeat("a", 2048))
	f.Fuzz(func(t *testing.T, fragment, guid string) {
		guid = strings.TrimSpace(guid)
		if len(fragment) > 2047 || guid == "" || len(guid) > 2048 || strings.ContainsRune(fragment+guid, 0) {
			return
		}
		const source = "https://reader.example/rss?key=private"
		base := &url.URL{Scheme: "https", Host: "reader.example", Path: "/rss"}
		withFragment, ok := identifyFeedEntry(base, source, source, &gofeed.Item{Link: "#" + fragment, GUID: guid})
		withoutLink, valid := identifyFeedEntry(base, source, source, &gofeed.Item{GUID: guid})
		if !ok || !valid || withFragment.link != "" || withFragment.objectID != withoutLink.objectID {
			t.Fatalf("fragment changed GUID identity: %+v vs %+v", withFragment, withoutLink)
		}
	})
}

func TestFeedEntryByteLimits(t *testing.T) {
	const source = "https://example.org/rss"
	base := &url.URL{Scheme: "https", Host: "example.org", Path: "/rss"}
	for _, size := range []int{2047, 2048, 2049} {
		for _, kind := range []string{"guid", "fragment", "link"} {
			t.Run(fmt.Sprintf("%s/%d", kind, size), func(t *testing.T) {
				var item gofeed.Item
				switch kind {
				case "guid":
					item.GUID = "文" + strings.Repeat("g", size-len("文"))
				case "fragment":
					item.Link = "#文" + strings.Repeat("f", size-len("#文"))
				case "link":
					const prefix = "https://example.org/"
					item.Link = prefix + strings.Repeat("l", size-len(prefix))
				}
				id, ok := identifyFeedEntry(base, source, source, &item)
				if ok != (size <= 2048) || (id.objectID != "") != ok || (id.link != "") != (ok && kind == "link") {
					t.Fatalf("%d-byte %s: ok=%v key=%q link length=%d", size, kind, ok, id.objectID, len(id.link))
				}
			})
		}
	}
}

func TestFeedLongFragmentGUID(t *testing.T) {
	const source = "https://example.org/rss"
	base, _ := url.Parse(source)
	for _, link := range []string{"#", source + "#"} {
		id, ok := identifyFeedEntry(base, source, source, &gofeed.Item{Link: link + strings.Repeat("x", 2048), GUID: "entry"})
		if !ok || id.link != "" || id.objectID != feedEntryID(source, "guid\x00entry") || id.previousIdentity != "" {
			t.Error(ok, id)
		}
	}
}
