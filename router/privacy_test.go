package router

import (
	"strings"
	"testing"

	"github.com/blevesearch/bleve/v2"
	blevesearch "github.com/blevesearch/bleve/v2/search"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestMaskPrivateArticleContent(t *testing.T) {
	tests := []struct {
		name        string
		article     model.Article
		authorized  bool
		wantContent string
		wantTOC     bool
	}{
		{
			name: "anonymous private article",
			article: model.Article{
				Visibility: model.VisibilityPrivate,
				Content:    "secret body",
				Toc:        []*model.ArticleTOC{{Title: "secret heading"}},
			},
			wantContent: privateArticleContent,
		},
		{
			name: "authorized private article",
			article: model.Article{
				Visibility: model.VisibilityPrivate,
				Content:    "secret body",
				Toc:        []*model.ArticleTOC{{Title: "secret heading"}},
			},
			authorized:  true,
			wantContent: "secret body",
			wantTOC:     true,
		},
		{
			name: "public article",
			article: model.Article{
				Content: "public body",
				Toc:     []*model.ArticleTOC{{Title: "public heading"}},
			},
			wantContent: "public body",
			wantTOC:     true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			maskPrivateArticleContent(&test.article, test.authorized)
			if test.article.Content != test.wantContent {
				t.Fatalf("content = %q, want %q", test.article.Content, test.wantContent)
			}
			if got := len(test.article.Toc) > 0; got != test.wantTOC {
				t.Fatalf("TOC present = %t, want %t", got, test.wantTOC)
			}
		})
	}
}

func TestPublicFeedItemsNeverIncludePrivateBody(t *testing.T) {
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(&model.Config{})
	articles := []model.Article{
		{ID: "private", Slug: "private", Visibility: model.VisibilityPrivate, Content: "unique-private-feed-secret", ContentWarning: "private-warning"},
		{ID: "public", Slug: "public", Content: "public feed entry"},
		{ID: "warned", Slug: "warned", ObjectType: model.ObjectNote, ContentWarning: "**ending**", Content: "unfolded"},
	}
	items := publicFeedItems(articles)
	if len(items) != 3 || strings.Contains(items[0].Content+items[0].Description, "unique-private-feed-secret") {
		t.Fatalf("private feed item leaked content: %+v", items)
	}
	if strings.Contains(items[0].Content+items[0].Description, "private-warning") {
		t.Error("private warning bypassed body masking")
	}
	if items[2].Description != "**ending**" || items[2].Content != "**ending**" {
		t.Errorf("warning should be plain text in both fields: %+v", items[2])
	}
	if !strings.Contains(items[1].Content, "public feed entry") {
		t.Fatalf("public feed item was redacted: %+v", items[1])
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

	documents := map[string]interface{}{
		"private.1": struct {
			Title     string
			Content   string
			IsPrivate bool
		}{Title: "Confidential Roadmap", Content: "legacyprivatebodytoken", IsPrivate: true},
		"public.1": struct {
			Title     string
			Content   string
			IsPrivate bool
		}{Title: "Public Roadmap", Content: "publicbodytoken", IsPrivate: false},
		"legacy-public.1": struct {
			Title   string
			Content string
		}{Title: "Legacy Public", Content: "legacypublicbodytoken"},
	}
	for id, document := range documents {
		if err := index.Index(id, document); err != nil {
			t.Fatalf("failed to index %s: %v", id, err)
		}
	}

	privateBodyResult, err := index.Search(bleve.NewSearchRequest(buildSearchQuery("legacyprivatebodytoken")))
	if err != nil {
		t.Fatalf("failed to search legacy private body: %v", err)
	}
	if privateBodyResult.Total != 0 {
		t.Fatalf("legacy private body matched %d document(s), want 0", privateBodyResult.Total)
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

	legacyPublicResult, err := index.Search(bleve.NewSearchRequest(buildSearchQuery("legacypublicbodytoken")))
	if err != nil {
		t.Fatalf("failed to search legacy public body: %v", err)
	}
	if legacyPublicResult.Total != 0 {
		t.Fatalf("legacy public body result = %+v, want no results for a document without an access policy", legacyPublicResult.Hits)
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
				"Content": {"legacy secret body"},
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
		"public":          {ID: "public", Title: "Public", Slug: "public", Version: 1},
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
