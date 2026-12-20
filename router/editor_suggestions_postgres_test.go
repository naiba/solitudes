//go:build postgres_test

package router

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresEditorSuggestions(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/account/api/search-tags", requireAccount, requirePublishRole, searchTags)
	s.pages.Get("/account/api/search-books", requireAccount, requirePublishRole, searchBooks)
	books := []model.Article{
		{Title: "Go_入门", Slug: "learn-go", RawTags: "Go_入门,100%,web", IsBook: true},
		{Title: "100% 实战", Slug: "go-tips", RawTags: "Go_入门,Go实战", IsBook: true},
		{Title: "Go 私人", Slug: "private-go", RawTags: "Go私人", IsBook: true, AuthorID: &s.author.ID, Visibility: model.VisibilityPrivate},
	}
	for i := range books {
		books[i].CreatedAt = time.Now().Add(time.Duration(i) * time.Hour)
	}
	if err := s.db.Create(&books).Error; err != nil {
		t.Fatal(err)
	}
	search := func(kind, q, session string, result any) {
		t.Helper()
		code, body, _ := s.page(t, "GET", "/account/api/search-"+kind+"?q="+url.QueryEscape(q), session, nil)
		if code != 200 || json.Unmarshal([]byte(body), result) != nil {
			t.Fatalf("%s search %q: %d %s", kind, q, code, body)
		}
	}
	for _, tc := range []struct {
		q     string
		tags  []string
		books []int
	}{
		{" gO ", []string{"Go_入门", "Go实战", "go"}, []int{1, 0}},
		{"入门", []string{"Go_入门"}, []int{0}},
		{"%", []string{"100%"}, []int{1}},
		{"_", []string{"Go_入门"}, []int{0}},
		{"私人", []string{}, nil}, {"missing", []string{}, nil},
	} {
		var tags []string
		search("tags", tc.q, "reader-session", &tags)
		slices.Sort(tags)
		if tags == nil || !slices.Equal(tags, tc.tags) {
			t.Errorf("tags for %q = %#v, want %v", tc.q, tags, tc.tags)
		}
		var got []struct{ ID, Title, Slug string }
		search("books", tc.q, "reader-session", &got)
		if got == nil || len(got) != len(tc.books) {
			t.Errorf("books for %q = %#v, want %v", tc.q, got, tc.books)
			continue
		}
		for i, n := range tc.books {
			if b := books[n]; got[i].ID != b.ID || got[i].Title != b.Title || got[i].Slug != b.Slug {
				t.Errorf("book %d for %q = %+v", i, tc.q, got[i])
			}
		}
	}
	var private []string
	search("tags", "私人", "author-session", &private)
	if !slices.Equal(private, []string{"Go私人"}) {
		t.Errorf("owner tags %v", private)
	}
	var candidates []string
	for i := range 21 {
		candidates = append(candidates, fmt.Sprintf("series-%02d", i))
	}
	if err := s.db.Create(&model.Article{Slug: "series", RawTags: "aaa," + strings.Join(candidates, ",")}).Error; err != nil {
		t.Fatal(err)
	}
	var tags []string
	search("tags", "series", "reader-session", &tags)
	if !slices.Equal(tags, candidates[:20]) {
		t.Errorf("limited tags %v", tags)
	}
	if err := s.db.Model(&s.reader).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"tags", "books"} {
		path := "/account/api/search-" + kind + "?q=go"
		if code, _, loc := s.page(t, "GET", path, "", nil); code != 302 || loc != "/login?return_to="+url.QueryEscape(path) {
			t.Errorf("guest %s: %d %s", kind, code, loc)
		}
		if code, body, _ := s.page(t, "GET", path, "reader-session", nil); code != 403 || strings.Contains(body, "Go_入门") {
			t.Errorf("reader %s: %d", kind, code)
		}
	}
}

func tagManagementSite(t *testing.T) (*followingTestSite, func(string, string, string) int, func(...string)) {
	t.Helper()
	s, _ := editorSite(t)
	s.pages.Patch("/admin/tags", requireAccount, requireAdmin, renameTag)
	s.pages.Delete("/admin/tags", requireAccount, requireAdmin, deleteTag)
	rename := func(session, old, name string) int {
		code, _, _ := s.page(t, "PATCH", "/admin/tags?"+url.Values{"oldTagName": {old}, "newTagName": {name}}.Encode(), session, nil)
		return code
	}
	checkTags := func(want ...string) {
		t.Helper()
		var post model.Article
		if err := s.db.Take(&post, "id=?", s.post.ID).Error; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(post.Tags, want) {
			t.Errorf("stored tags %v, want %v", post.Tags, want)
		}
	}
	return s, rename, checkTags
}

func TestPostgresInvalidTagRename(t *testing.T) {
	s, rename, checkTags := tagManagementSite(t)
	if code := rename("reader-session", "go", "web"); code != 403 {
		t.Fatalf("editor rename: %d", code)
	}
	for _, arg := range [][2]string{{"", "web"}, {"go", "  "}, {"go", strings.Repeat("界", maxTagLength+1)}, {"go", "line\nbreak"}, {"go", "web,other"}} {
		if code := rename("author-session", arg[0], arg[1]); code != 400 {
			t.Errorf("invalid rename %q: %d", arg, code)
		}
	}
	checkTags("go", "web")
	if updates := queuedPayloads(t, s.db, "Update", articleObjectID(s.post.ID)); len(updates) != 0 {
		t.Errorf("invalid rename sent %d updates", len(updates))
	}
}

func TestPostgresTagMergeAndRemoval(t *testing.T) {
	s, rename, checkTags := tagManagementSite(t)
	if code := rename("author-session", "go", "web"); code != 200 {
		t.Fatalf("merge: %d", code)
	}
	checkTags("web")
	if updates := queuedPayloads(t, s.db, "Update", articleObjectID(s.post.ID)); len(updates) != 1 || !slices.Equal(hashtagNames(updates[0]), []string{"#web"}) {
		t.Errorf("merged update %v", updates)
	}
	if code, _, _ := s.page(t, "DELETE", "/admin/tags?tagName=web", "author-session", nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	checkTags()
}

func TestPostgresArticleTagLimits(t *testing.T) {
	s, save := editorSite(t)
	for _, tag := range []string{"bad\nlabel", strings.Repeat("界", maxTagLength+1)} {
		if code := save(articleForm(s.post, model.VisibilityPublic, "go,"+tag)); code != 400 {
			t.Errorf("invalid tag length %d: %d", len([]rune(tag)), code)
		}
	}
	var stored model.Article
	if err := s.db.Take(&stored, "id=?", s.post.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RawTags != "go,web" {
		t.Errorf("invalid edit changed tags to %q", stored.RawTags)
	}
	maximum := strings.Repeat("界", maxTagLength)
	if code := save(articleForm(s.post, model.VisibilityPublic, maximum)); code != 200 {
		t.Fatalf("maximum tag: %d", code)
	}
	if err := s.db.Take(&stored, "id=?", s.post.ID).Error; err != nil || stored.RawTags != maximum {
		t.Errorf("max tag %q: %v", stored.RawTags, err)
	}
}
