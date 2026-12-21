package router

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestDefaultBookNavigation(t *testing.T) {
	for _, name := range []string{"indie", "cactus", "folio"} {
		b, err := os.ReadFile("../resource/themes/site/" + name + "/metadata.json")
		if err != nil {
			t.Fatal(err)
		}
		var meta struct{ Config map[string]json.RawMessage }
		if err := json.Unmarshal(b, &meta); err != nil {
			t.Fatal(err)
		}
		var menu []struct{ Link string }
		if err := json.Unmarshal(meta.Config[name+".headermenus"], &menu); err != nil {
			t.Fatal(err)
		}
		var links []string
		for _, item := range menu {
			links = append(links, strings.TrimSuffix(item.Link, "/"))
		}
		posts := slices.Index(links, "/posts")
		if posts < 0 || slices.Index(links, "/notes") != posts+1 || slices.Index(links, "/books") != posts+2 || slices.Index(links, "/tags") <= posts+2 {
			t.Errorf("%s navigation %v", name, links)
		}
	}
}
