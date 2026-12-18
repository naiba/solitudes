//go:build postgres_test

package router

import (
	"html"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// A new private message to several people links each of them on the
// comment review. Linked as one, the link held their addresses run
// together and led nowhere.
func TestPostgresTheCommentReviewLinksEachRecipientOfAMessage(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	recipients := []string{"https://one.example/users/ann", "https://two.example/users/ben"}
	message := model.Comment{Nickname: "Morgan", Content: "Hello both", Markdown: true, AccountID: &site.reader.ID, Private: true,
		DirectTo: strings.Join(recipients, " ")}
	if err := site.db.Create(&message).Error; err != nil {
		t.Fatal(err)
	}
	_, body, _ := site.page(t, http.MethodGet, "/admin/comments?scope=replies", "author-session", nil)
	if count := strings.Count(body, `data-testid="admin-comment-direct-recipient"`); count != len(recipients) {
		t.Fatalf("recipient links: %d, want %d", count, len(recipients))
	}
	for _, recipient := range recipients {
		if !strings.Contains(body, `href="`+html.EscapeString(externalLink(recipient))+`"`) {
			t.Fatalf("no link of its own to %s", recipient)
		}
	}
}

func TestPostgresExpiredReplyDeliveryDisplay(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	c := model.Comment{AccountID: &s.reader.ID, Content: "check delivery", DirectTo: "https://remote.example/bob", Private: true}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	row := model.FediverseDelivery{AccountID: s.reader.ID, ObjectID: publishedCommentID(&c, nil), Activity: "Create Note", Inbox: c.DirectTo + "/inbox", Payload: "{}", Failed: true, NextAttemptAt: time.Now()}
	if err := s.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"failed", "unknown", "pending", "unknown"} {
		if state == "pending" {
			row.Failed = false
			if err := s.db.Create(&row).Error; err != nil {
				t.Fatal(err)
			}
		}
		if state == "unknown" && !row.Failed {
			if err := s.db.Delete(&row).Error; err != nil {
				t.Fatal(err)
			}
		} else if state == "unknown" {
			if n, err := model.PruneFederationRecords(t.Context(), s.db, time.Now().AddDate(0, 0, 31)); err != nil || n != 1 {
				t.Fatal(n, err)
			}
		}
		got, err := replyDeliveryStates([]model.Comment{c})
		if err != nil || got[c.ID] != state {
			t.Error(got, err)
		}
		code, page, _ := s.page(t, "GET", "/admin/comments?scope=replies", "author-session", nil)
		labels := map[string][2]string{"unknown": {"结果未知", "Delivery unknown"}, "pending": {"投递中", "Being delivered"}, "failed": {"投递失败", "Delivery failed"}}
		if code != 200 || !strings.Contains(page, "admin-comment-delivery") || !strings.Contains(page, labels[state][0]) && !strings.Contains(page, labels[state][1]) {
			t.Error(state, code)
		}
	}
}
