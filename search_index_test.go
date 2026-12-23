package solitudes

import (
	"strings"
	"testing"

	"github.com/blevesearch/bleve/v2"

	"github.com/naiba/solitudes/internal/model"
)

func TestIndexArticleStripsRestrictedBlocksAndHistoricalBodies(t *testing.T) {
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	a := model.Article{ID: "article", Version: 1, Visibility: model.VisibilityPublic, Slug: "story", Title: "Story", Content: "oldsecret"}
	if err := indexArticle(index, &a); err != nil {
		t.Fatal(err)
	}
	a.Version = 2
	a.Content = "publictoken\n\n```access:members\nmembersecret\n```\n\n```access:editors\neditorsecret\n```"
	if err := indexArticle(index, &a); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"oldsecret", "membersecret", "editorsecret"} {
		result, err := index.Search(bleve.NewSearchRequest(bleve.NewMatchQuery(token)))
		if err != nil || result.Total != 0 {
			t.Fatalf("index leaked %s: %+v %v", token, result, err)
		}
	}
	result, err := index.Search(bleve.NewSearchRequest(bleve.NewMatchQuery("publictoken")))
	if err != nil || result.Total != 1 {
		t.Fatal("public block not searchable", result, err)
	}
}

func TestIndexArticleVersionOmitsPrivateContent(t *testing.T) {
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatalf("failed to create test index: %v", err)
	}
	defer index.Close()

	article := model.Article{
		ID:         "private-article",
		Slug:       "private-roadmap",
		Version:    1,
		Title:      "Confidential Roadmap",
		Content:    "privatebodytoken must never be indexed",
		Visibility: model.VisibilityPrivate,
	}
	if err := indexArticleVersion(index, &article, article.Version, article.Content); err != nil {
		t.Fatalf("failed to index private article: %v", err)
	}

	contentResult, err := index.Search(bleve.NewSearchRequest(bleve.NewMatchQuery("privatebodytoken")))
	if err != nil {
		t.Fatalf("failed to search private body: %v", err)
	}
	if contentResult.Total != 0 {
		t.Fatalf("private body matched %d document(s), want 0", contentResult.Total)
	}

	titleQuery := bleve.NewMatchQuery("confidential")
	titleQuery.SetField("Title")
	titleResult, err := index.Search(bleve.NewSearchRequest(titleQuery))
	if err != nil {
		t.Fatalf("failed to search private title: %v", err)
	}
	if titleResult.Total != 1 {
		t.Fatalf("private title matched %d document(s), want 1", titleResult.Total)
	}
}

func TestIndexArticleVersionKeepsPublicContentSearchable(t *testing.T) {
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatalf("failed to create test index: %v", err)
	}
	defer index.Close()

	article := model.Article{
		ID:         "public-article",
		Visibility: model.VisibilityPublic,
		Slug:       "public-roadmap",
		Version:    1,
		Title:      "Public Roadmap",
		Content:    "publicbodytoken remains searchable",
	}
	if err := indexArticleVersion(index, &article, article.Version, article.Content); err != nil {
		t.Fatalf("failed to index public article: %v", err)
	}

	result, err := index.Search(bleve.NewSearchRequest(bleve.NewMatchQuery("publicbodytoken")))
	if err != nil {
		t.Fatalf("failed to search public body: %v", err)
	}
	if result.Total != 1 {
		t.Fatalf("public body matched %d document(s), want 1", result.Total)
	}
}

func TestIndexArticleRewritesAllPrivateVersionsWithoutContent(t *testing.T) {
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatalf("failed to create test index: %v", err)
	}
	defer index.Close()

	previous := model.Article{
		ID: "private-article", Slug: "private-roadmap", Version: 1,
		Title: "Confidential Roadmap", Content: "formerlypublictoken", Visibility: model.VisibilityPublic,
	}
	if err := indexArticle(index, &previous); err != nil {
		t.Fatalf("failed to index the public revision: %v", err)
	}

	article := model.Article{
		ID:         "private-article",
		Slug:       "private-roadmap",
		Version:    3,
		Title:      "Confidential Roadmap",
		Content:    "currentprivatebodytoken",
		Visibility: model.VisibilityPrivate,
	}
	if err := indexArticle(index, &article); err != nil {
		t.Fatalf("failed to update private article index: %v", err)
	}

	for _, token := range []string{"formerlypublictoken", "currentprivatebodytoken"} {
		result, err := index.Search(bleve.NewSearchRequest(bleve.NewMatchQuery(token)))
		if err != nil {
			t.Fatalf("failed to search %q: %v", token, err)
		}
		if result.Total != 0 {
			t.Fatalf("private token %q matched %d document(s), want 0", token, result.Total)
		}
	}

	titleQuery := bleve.NewMatchQuery("confidential")
	titleQuery.SetField("Title")
	titleResult, err := index.Search(bleve.NewSearchRequest(titleQuery))
	if err != nil {
		t.Fatalf("failed to search private versions by title: %v", err)
	}
	if titleResult.Total != 3 {
		t.Fatalf("private title matched %d document(s), want 3", titleResult.Total)
	}
}

func TestQuestionSearchUsesOnlyCurrentPublicText(t *testing.T) {
	a := model.Article{ObjectType: model.ObjectQuestion, Version: 2, Visibility: model.VisibilityPublic, Content: "publicquestion\n\n```access:members\nprivatequestion\n```", NotePoll: &model.Poll{Choices: []string{"sapphire", "pearl"}, PublicQuestion: "stalequestion"}}
	doc := newArticleSearchDocument(&a, 2, a.Content)
	if doc.Choices != "sapphire · pearl" || strings.Contains(doc.Content, "sapphire") || !strings.Contains(doc.Content, "publicquestion") || strings.Contains(doc.Content, "privatequestion") || strings.Contains(doc.Content, "stalequestion") {
		t.Errorf("incorrect indexed document %+v", doc)
	}
	if got := newArticleSearchDocument(&a, 1, "old"); got.Content != "" || got.Choices != "" {
		t.Errorf("historical poll %+v", got)
	}
	a.Visibility = model.VisibilityPrivate
	if got := newArticleSearchDocument(&a, 2, a.Content); got.Content != "" || got.Choices != "" {
		t.Errorf("private poll %+v", got)
	}
}
