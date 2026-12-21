//go:build postgres_test

package router

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/document"
	"github.com/blevesearch/bleve/v2/mapping"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresSearchShortCommentTerms(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	visible := model.Comment{ArticleID: &s.post.ID, Content: "河边 A树 1%"}
	for _, c := range []*model.Comment{
		&visible,
		{ArticleID: &s.post.ID, Content: "河岸 B树 10"},
		{ArticleID: &s.post.ID, Content: visible.Content, Private: true},
	} {
		if err := s.db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, terms := range [][]string{{"边"}, {"河边"}, {"1%"}, {"a树"}, {"河", "a树"}} {
		search := newCommentSearch(t.Context(), terms)
		statement := search.query.ToSQL(func(q *gorm.DB) *gorm.DB {
			return q.Limit(10).Find(&[]publicComment{})
		})
		if err := search.loadBatch(10); err != nil {
			t.Fatal(err)
		}
		if len(search.batch) != 1 || search.batch[0].ID != visible.ID {
			t.Fatalf("short terms %q returned %+v", terms, search.batch)
		}
		// A short literal with no case variants cannot benefit from a
		// trigram search. Don't case-fold the entire column on each scan.
		if !slices.Contains(terms, "a树") && strings.Contains(statement, "ILIKE") {
			t.Errorf("case-insensitive scan for uncased terms %q", terms)
		}
	}
}

type countedPublicationMapping struct {
	mapping.IndexMapping
	indexed []string
}

func (m *countedPublicationMapping) MapDocument(doc *document.Document, data any) error {
	m.indexed = append(m.indexed, doc.ID())
	return m.IndexMapping.MapDocument(doc, data)
}

func TestPostgresSearchOnlyReanalyzesChangedPublications(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/search/", search)
	counter := &countedPublicationMapping{IndexMapping: bleve.NewIndexMapping()}
	idx, err := bleve.NewMemOnly(counter)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	solitudes.System.Search = idx
	posts := []model.Article{
		{Title: "Orchard", Slug: "pears", Content: "Orchard fruit", RawTags: "gardening,travel"},
		{Title: "Journal", Slug: "walk", Content: "Orchard location", RawTags: "gardening"},
		{Title: "Favorite", Slug: "trees", Content: "Choose one", ObjectType: model.ObjectQuestion, NotePoll: &model.Poll{Choices: []string{"Orchard", "Forest"}}},
	}
	for i := range posts {
		if err := s.db.Create(&posts[i]).Error; err != nil {
			t.Fatal(err)
		}
		if err := solitudes.IndexArticle(&posts[i]); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int, changed ...int) {
		t.Helper()
		counter.indexed = nil
		status, body, _ := s.page(t, "GET", "/search/?w=orchard", "", nil)
		if status != 200 || strings.Count(body, `class="search-result-title"`) != want || !strings.Contains(body, "<mark>Orchard</mark>") {
			t.Fatalf("search status %d, expected %d highlighted publications", status, want)
		}
		if len(counter.indexed) != len(changed) {
			t.Errorf("reindexed %q for %d changed publications", counter.indexed, len(changed))
		}
		for _, i := range changed {
			if !slices.Contains(counter.indexed, posts[i].GetIndexID()) {
				t.Errorf("did not recheck changed article %s", posts[i].Slug)
			}
		}
	}
	check(3)
	// Neither edit changes the version. An ID-only check would still
	// return both the restricted body and the withdrawn poll option.
	if err := s.db.Model(&posts[1]).UpdateColumn("content", "Public\n\n```access:members\nOrchard location\n```").Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&posts[2]).UpdateColumn("note_poll", nil).Error; err != nil {
		t.Fatal(err)
	}
	check(1, 1, 2)
	if err := s.db.Model(&posts[1]).UpdateColumn("content", "Orchard revised").Error; err != nil {
		t.Fatal(err)
	}
	check(2, 1, 2)
}

func TestPostgresReaderTotalsVisitHiddenThreadsOnce(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	// Reach a hidden branch through a guest root. Account and article
	// filters on the recursion itself would lose this moderation decision.
	if err := s.db.Exec(`INSERT INTO comments(id,article_id,account_id,reply_to,content,created_at,private)
		SELECT md5('reply'||n)::uuid,?::uuid,CASE WHEN n>0 THEN ?::uuid END,
		       CASE WHEN n%8<>0 THEN md5('reply'||(n-1))::uuid END,'Answer',now(),n=0
		FROM generate_series(0,255) n`, s.post.ID, s.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	var query string
	const hook = "circle:capture_totals"
	if err := s.db.Callback().Row().After("gorm:row").Register(hook, func(tx *gorm.DB) {
		query = tx.Statement.SQL.String()
	}); err != nil {
		t.Fatal(err)
	}
	members := mustActiveReaders(t)
	s.db.Callback().Row().Remove(hook)
	if len(members) == 0 || members[0].TotalComments != 248 {
		t.Fatalf("expected exactly 248 public contributions: %+v", members)
	}
	var raw string
	if err := s.db.Raw("EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) " + query).Scan(&raw).Error; err != nil {
		t.Fatal(err)
	}
	var plans []struct{ Plan databaseQueryPlan }
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("query plan: %v %q", err, raw)
	}
	var visit func(databaseQueryPlan)
	visit = func(n databaseQueryPlan) {
		if n.NodeType == "Recursive Union" && n.ActualLoops > 1 {
			t.Errorf("reader totals traversed the reply tree %.0f times", n.ActualLoops)
		}
		for _, p := range n.Plans {
			visit(p)
		}
	}
	visit(plans[0].Plan)
}
