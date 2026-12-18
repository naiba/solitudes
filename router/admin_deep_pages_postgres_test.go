//go:build postgres_test

package router

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// subPlanLoops returns the most times any subquery of a plan ran.
func subPlanLoops(node map[string]any) float64 {
	most := 0.0
	if node["Parent Relationship"] == "SubPlan" {
		most, _ = node["Actual Loops"].(float64)
	}
	children, _ := node["Plans"].([]any)
	for _, child := range children {
		if plan, ok := child.(map[string]any); ok {
			most = max(most, subPlanLoops(plan))
		}
	}
	return most
}

// A deep page of the followed posts counts the replies, reactions and
// readers of its own posts only. Counted in the same select as the page was
// cut from, page 200 counted them for the 6000 posts before it: 200 ms.
func TestPostgresDeepPagesOfFollowedPostsCountOnlyTheirOwnPosts(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	db := site.db
	start := time.Now().Add(-time.Hour)
	var ids []string
	for i := 0; i < 3*fediverseAdminPageSize; i++ {
		post := model.RemotePost{ObjectID: fmt.Sprintf("https://social.example/notes/%d", i), Kind: model.FollowKindFediverse,
			AuthorID: "https://social.example/users/u", Content: "<p>Post</p>", Visibility: model.AudiencePublic, PublishedAt: start.Add(time.Duration(i) * time.Minute)}
		if err := db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, post.ID)
	}
	// Newest first: the third page holds the oldest posts, the first created.
	wantPage := make([]string, 0, fediverseAdminPageSize)
	for i := fediverseAdminPageSize - 1; i >= 0; i-- {
		wantPage = append(wantPage, ids[i])
	}
	answered := ids[0]
	for i := 0; i < 2; i++ {
		comment := model.Comment{Nickname: "Morgan", AccountID: &site.reader.ID, RemotePostID: &answered, Content: "Reply"}
		if err := db.Omit("Account", "Article", "RemotePost").Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
	}
	filtered := func(tx *gorm.DB) *gorm.DB { return tx.Table("remote_posts AS p").Where("p.deleted_at IS NULL") }
	var rows []adminRemotePostView
	if err := remotePostsPageQuery(db, filtered(db), 3).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(wantPage) {
		t.Fatalf("page 3 has %d posts, want %d", len(rows), len(wantPage))
	}
	for i, row := range rows {
		if row.ID != wantPage[i] {
			t.Fatalf("post %d of page 3 is %s, want %s", i, row.ID, wantPage[i])
		}
		if want := map[bool]int64{true: 2, false: 0}[row.ID == answered]; row.Replies != want || row.Host != "social.example" {
			t.Fatalf("post %s: %d replies on %q, want %d on social.example", row.ID, row.Replies, row.Host, want)
		}
	}
	statement := db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		return remotePostsPageQuery(tx, filtered(tx), 3).Scan(&[]adminRemotePostView{})
	})
	var plan string
	if err := db.Raw("EXPLAIN (ANALYZE, FORMAT JSON) " + statement).Row().Scan(&plan); err != nil {
		t.Fatal(err)
	}
	var plans []map[string]any
	if err := json.Unmarshal([]byte(plan), &plans); err != nil || len(plans) == 0 {
		t.Fatalf("plan %q: %v", plan, err)
	}
	if loops := subPlanLoops(plans[0]["Plan"].(map[string]any)); loops > fediverseAdminPageSize {
		t.Fatalf("the counts ran %v times for a page of %d posts", loops, fediverseAdminPageSize)
	}
}
