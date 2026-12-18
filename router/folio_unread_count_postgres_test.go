//go:build postgres_test

package router

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// Folio's header shows a member's unread private messages in the desktop
// and the mobile menus, counted once per page: each menu counted them
// again.
func TestPostgresFolioCountsUnreadMessagesOncePerPage(t *testing.T) {
	site := newFollowingTestSite(t, "folio")
	post := model.RemotePost{ObjectID: "https://social.example/notes/dm", Kind: model.FollowKindFediverse, AuthorID: "https://social.example/users/bob",
		Content: "<p>Hi</p>", Visibility: model.AudienceDirect, PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RemotePostRecipient{PostID: post.ID, AccountID: site.reader.ID, Mentioned: true, ReceivedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	counts := 0
	const name = "test:count-unread-reads"
	if err := site.db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if sql := tx.Statement.SQL.String(); strings.Contains(sql, "count(*)") && strings.Contains(sql, "remote_post_recipients") {
			counts++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { site.db.Callback().Query().Remove(name) })
	status, body, _ := site.page(t, http.MethodGet, "/@"+*site.author.Username, "reader-session", nil)
	if status != http.StatusOK || !strings.Contains(body, `data-testid="site-private-unread"`) || !strings.Contains(body, `data-testid="site-private-unread-mobile"`) {
		t.Fatalf("the page: %d, both menus showing the unread count: %v", status, strings.Count(body, "site-private-unread"))
	}
	if counts != 1 {
		t.Fatalf("unread messages counted %d times for one page, want 1", counts)
	}
	counts = 0
	if code, _, _ := site.page(t, "GET", "/following/private", "reader-session", nil); code != 200 || counts != 1 {
		t.Errorf("messages page status %d, counted %d times", code, counts)
	}
}
