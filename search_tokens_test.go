package solitudes

import (
	"testing"

	"github.com/blevesearch/bleve/v2"
)

// A query matches words. Spaces and punctuation were indexed and searched
// as words, so any query with a space in it matched every document with
// one: a search listed every post, private notes titled by their time
// first.
func TestSearchMatchesWordsNotSpacesOrPunctuation(t *testing.T) {
	indexMapping, err := newSearchIndexMapping()
	if err != nil {
		t.Fatal(err)
	}
	index, err := bleve.NewMemOnly(indexMapping)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	documents := map[string]map[string]interface{}{
		"note.1":    {"Title": "2026-11-28 17:15", "Content": "", "IsPrivate": true},
		"cats.1":    {"Title": "On cats", "Content": "About cats, dogs and birds.", "IsPrivate": false},
		"chinese.1": {"Title": "笔记", "Content": "慢网络和小网站，很好。", "IsPrivate": false},
	}
	for id, document := range documents {
		if err := index.Index(id, document); err != nil {
			t.Fatal(err)
		}
	}
	matches := func(query string) []string {
		t.Helper()
		result, err := index.Search(bleve.NewSearchRequest(bleve.NewMatchQuery(query)))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, hit := range result.Hits {
			ids = append(ids, hit.ID)
		}
		return ids
	}
	for _, query := range []string{"slow web", "fish, ok.", "? !", "鱼 。"} {
		if found := matches(query); len(found) != 0 {
			t.Errorf("%q matched %v", query, found)
		}
	}
	if found := matches("cats"); len(found) != 1 || found[0] != "cats.1" {
		t.Errorf("cats matched %v", found)
	}
	if found := matches("网站"); len(found) != 1 || found[0] != "chinese.1" {
		t.Errorf("网站 matched %v", found)
	}
}
