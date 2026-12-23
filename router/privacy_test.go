package router

import (
	"strings"
	"testing"

	"github.com/blevesearch/bleve/v2"
	blevesearch "github.com/blevesearch/bleve/v2/search"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPublicFeedItemsNeverIncludePrivateBody(t *testing.T) {
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(&model.Config{})
	articles := []model.Article{
		{ID: "private", Slug: "private", Visibility: model.VisibilityPrivate, Content: "restricted body", ContentWarning: "private warning"},
		{ID: "unspecified", Slug: "unspecified", Content: "unspecified audience"},
		{ID: "public", Slug: "public", Visibility: model.VisibilityPublic, Content: "public feed entry"},
		{ID: "warned", Slug: "warned", Visibility: model.VisibilityPublic, ObjectType: model.ObjectNote, ContentWarning: "**ending**", Content: "unfolded"},
	}
	items := publicFeedItems(articles)
	if len(items) != 2 || items[0].Id != "urn:uuid:public" || items[1].Id != "urn:uuid:warned" {
		t.Fatalf("feed should only contain explicitly public articles: %+v", items)
	}
	if items[1].Description != "**ending**" || items[1].Content != "**ending**" {
		t.Errorf("warning should be plain text in both fields: %+v", items[1])
	}
	if !strings.Contains(items[0].Content, "public feed entry") {
		t.Fatalf("public feed item was redacted: %+v", items[0])
	}
}

func TestSpoilerRenderingRespectsAccessRulesInExistingNotes(t *testing.T) {
	for _, label := range []string{"", "Reveal"} {
		body, _ := renderNote("example", "~~~~spoiler\nVisible\n\n```access:private\nsecret\n```\n~~~~", label)
		if strings.Contains(body, "secret") || !strings.Contains(body, "Visible") {
			t.Errorf("rendered spoiler %q: %s", label, body)
		}
	}
}

func TestBuildSearchQueryLimitsPrivateDocumentsToTitle(t *testing.T) {
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatalf("failed to create test index: %v", err)
	}
	defer index.Close()

	documents := map[string]any{
		"private.1":      solitudes.ArticleSearchDocument{Title: "Confidential Roadmap", Content: "privatebodytoken", IsPrivate: true},
		"public.1":       solitudes.ArticleSearchDocument{Title: "Public Roadmap", Content: "publicbodytoken"},
		"unclassified.1": map[string]string{"Title": "Unclassified", "Content": "unclassifiedbodytoken"},
	}
	for id, document := range documents {
		if err := index.Index(id, document); err != nil {
			t.Fatalf("failed to index %s: %v", id, err)
		}
	}

	privateBodyResult, err := index.Search(bleve.NewSearchRequest(buildSearchQuery("privatebodytoken")))
	if err != nil {
		t.Fatalf("failed to search private body: %v", err)
	}
	if privateBodyResult.Total != 0 {
		t.Fatalf("private body matched %d document(s), want 0", privateBodyResult.Total)
	}

	privateTitleResult, err := index.Search(bleve.NewSearchRequest(buildSearchQuery("confidential")))
	if err != nil {
		t.Fatalf("failed to search private title: %v", err)
	}
	if privateTitleResult.Total != 1 || privateTitleResult.Hits[0].ID != "private.1" {
		t.Fatalf("private title result = %+v, want private.1", privateTitleResult.Hits)
	}

	publicBodyResult, err := index.Search(bleve.NewSearchRequest(buildSearchQuery("publicbodytoken")))
	if err != nil {
		t.Fatalf("failed to search public body: %v", err)
	}
	if publicBodyResult.Total != 1 || publicBodyResult.Hits[0].ID != "public.1" {
		t.Fatalf("public body result = %+v, want public.1", publicBodyResult.Hits)
	}

	unclassified, err := index.Search(bleve.NewSearchRequest(buildSearchQuery("unclassifiedbodytoken")))
	if err != nil {
		t.Fatalf("failed to search unclassified body: %v", err)
	}
	if unclassified.Total != 0 {
		t.Fatalf("unclassified body result = %+v, want no results for a document without an access policy", unclassified.Hits)
	}
}

func TestBuildSearchQueryTreatsSpecialCharactersAsText(t *testing.T) {
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatalf("failed to create test index: %v", err)
	}
	defer index.Close()

	if err := index.Index("public.1", struct {
		Title     string
		Content   string
		IsPrivate bool
	}{Title: "Search syntax", Content: "ordinary content"}); err != nil {
		t.Fatalf("failed to index document: %v", err)
	}

	for _, keywords := range []string{`"`, `(`, `title:`, `foo AND (`, `[a TO z]`} {
		t.Run(keywords, func(t *testing.T) {
			if _, err := index.Search(bleve.NewSearchRequest(buildSearchQuery(keywords))); err != nil {
				t.Fatalf("special-character search returned an error: %v", err)
			}
		})
	}
}

func TestBuildSearchResponsesRedactsUsingCurrentDatabaseState(t *testing.T) {
	hits := blevesearch.DocumentMatchCollection{
		{
			ID: "private-content.1",
			Fragments: blevesearch.FieldFragmentMap{
				"Content": {"stale public highlight"},
			},
		},
		{
			ID: "private-title.2",
			Fragments: blevesearch.FieldFragmentMap{
				"Title":   {"<mark>Private</mark> title"},
				"Content": {"must not be returned"},
			},
		},
		{
			ID: "public.1",
			Fragments: blevesearch.FieldFragmentMap{
				"Content": {"public <mark>body</mark>"},
			},
		},
	}
	articles := map[string]*model.Article{
		"private-content": {ID: "private-content", Title: "Private content", Slug: "private-content", Version: 1, Visibility: model.VisibilityPrivate},
		"private-title":   {ID: "private-title", Title: "Private title", Slug: "private-title", Version: 2, Visibility: model.VisibilityPrivate},
		"public":          {ID: "public", Title: "Public", Slug: "public", Version: 1, Visibility: model.VisibilityPublic},
	}

	var matches []publicationMatch
	for _, hit := range hits {
		matches = append(matches, publicationMatch{articles[articleIDFromIndexID(hit.ID)], hit})
	}
	var page searchPage
	if err := page.appendPublications(matches, nil); err != nil {
		t.Fatal(err)
	}
	results := page.items
	if len(results) != 2 {
		t.Fatalf("got %d result(s), want 2: %+v", len(results), results)
	}
	if results[0].Title != "Private title" || results[0].Content != "" {
		t.Fatalf("private result was not redacted: %+v", results[0])
	}
	if results[1].Title != "Public" || results[1].Content != "public <mark>body</mark>" {
		t.Fatalf("public result changed unexpectedly: %+v", results[1])
	}
}

func TestArticleIDFromIndexID(t *testing.T) {
	tests := map[string]string{
		"article-id.12": "article-id",
		"missing":       "",
		"article.bad":   "",
		".1":            "",
	}
	for input, want := range tests {
		if got := articleIDFromIndexID(input); got != want {
			t.Errorf("articleIDFromIndexID(%q) = %q, want %q", input, got, want)
		}
	}
}
