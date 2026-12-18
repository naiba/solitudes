//go:build postgres_test

package router

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// The tag list is counted in the same query as its page; past the last
// page the count still comes, from its own query.
func TestPostgresTagPagesCountTheTagsTheyList(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(&model.Config{})
	// 120 tags on public articles, the first used most; one tag only on a
	// private article.
	for i := 0; i < 120; i++ {
		tags := []string{fmt.Sprintf("tag-%03d", i)}
		if i < 10 {
			tags = append(tags, "popular")
		}
		article := model.Article{Slug: fmt.Sprintf("tagged-%d", i), Title: "Tagged", Content: "Text", Version: 1, RawTags: strings.Join(tags, ","), Visibility: model.VisibilityPublic}
		if err := db.Create(&article).Error; err != nil {
			t.Fatal(err)
		}
	}
	secret := model.Article{Slug: "secret", Title: "Secret", Content: "Text", Version: 1, RawTags: "secret-tag", Visibility: model.VisibilityPrivate}
	if err := db.Create(&secret).Error; err != nil {
		t.Fatal(err)
	}
	page := func(number int) ([]string, []int, pageNavigation) {
		t.Helper()
		request := httptest.NewRequest("GET", fmt.Sprintf("/tags/?page=%d", number), nil)
		data, err := pagedTags(httptest.NewRecorder(), request, readableArticles(db, nil))
		if err != nil {
			t.Fatal(err)
		}
		return data["tags"].([]string), data["counts"].([]int), data["navigation"].(pageNavigation)
	}
	tags, counts, navigation := page(1)
	if len(tags) != 50 || tags[0] != "popular" || counts[0] != 10 || tags[1] != "tag-000" || navigation.TotalPage != 3 {
		t.Fatalf("first page: %d tags, first %q (%v), %d pages", len(tags), tags[0], counts[:2], navigation.TotalPage)
	}
	if tags, _, navigation = page(3); len(tags) != 21 || tags[20] != "tag-119" || navigation.TotalPage != 3 {
		t.Fatalf("last page: %d tags, %d pages", len(tags), navigation.TotalPage)
	}
	if tags, _, navigation = page(5); len(tags) != 0 || navigation.TotalPage != 3 {
		t.Fatalf("past the last page: %d tags, %d pages", len(tags), navigation.TotalPage)
	}
	for _, number := range []int{1, 2, 3} {
		tags, _, _ := page(number)
		for _, tag := range tags {
			if tag == "secret-tag" {
				t.Fatal("a private article's tag is listed")
			}
		}
	}
}
