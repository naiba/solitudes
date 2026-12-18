//go:build postgres_test

package solitudes

import (
	"fmt"
	"testing"

	"github.com/blevesearch/bleve/v2"

	"github.com/naiba/solitudes/internal/model"
)

// The rebuild reads and indexes in batches: every article and revision is
// indexed across batch boundaries, private bodies stay out.
func TestPostgresSearchRebuildIndexesEverythingInBatches(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	articles := articleIndexBatchSize*2 + 7
	var historyArticle model.Article
	for i := 0; i < articles; i++ {
		article := model.Article{Slug: fmt.Sprintf("post-%d", i), Title: fmt.Sprintf("Post %d", i), Content: fmt.Sprintf("publicword%d", i),
			TemplateID: ArticleTemplateID, Version: 1, Visibility: model.VisibilityPublic}
		if i == 3 {
			article.Visibility, article.Content = model.VisibilityPrivate, "privateword"
		}
		if i == 5 {
			article.Version = articleIndexBatchSize + 3
		}
		if err := db.Create(&article).Error; err != nil {
			t.Fatal(err)
		}
		if i == 5 {
			historyArticle = article
		}
	}
	for version := uint(1); version < historyArticle.Version; version++ {
		if err := db.Create(&model.ArticleHistory{ArticleID: historyArticle.ID, Version: version, Title: historyArticle.Title, Content: "old"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	indexMapping, err := newSearchIndexMapping()
	if err != nil {
		t.Fatal(err)
	}
	index, err := bleve.NewMemOnly(indexMapping)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	if err := indexAllArticles(index, db); err != nil {
		t.Fatal(err)
	}
	want := uint64(articles) + uint64(historyArticle.Version-1)
	if count, err := index.DocCount(); err != nil || count != want {
		t.Fatalf("indexed %d documents, want %d: %v", count, want, err)
	}
	search := func(word string) uint64 {
		result, err := index.Search(bleve.NewSearchRequest(bleve.NewMatchQuery(word)))
		if err != nil {
			t.Fatal(err)
		}
		return result.Total
	}
	if search(fmt.Sprintf("publicword%d", articles-1)) != 1 || search("privateword") != 0 {
		t.Fatal("the last article is not searchable, or a private body is")
	}
	if document, err := index.Document(fmt.Sprintf("%s.%d", historyArticle.ID, historyArticle.Version-1)); err != nil || document == nil {
		t.Fatalf("the last revision is not indexed: %v", err)
	}
}
