//go:build postgres_test

package router

import (
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

func requireModerationEvent(t *testing.T, s *followingTestSite, action, target string, count int) {
	t.Helper()
	var events []model.AuditEvent
	if err := s.db.Find(&events, "action=? AND outcome='success'", action).Error; err != nil || len(events) != count {
		t.Fatalf("%s: got %d records, want %d (%v)", action, len(events), count, err)
	}
	for _, event := range events {
		if event.ActorID != s.author.ID || event.TargetID != target {
			t.Errorf("%s: incorrect actor %q or target %q", action, event.ActorID, event.TargetID)
		}
	}
}

func TestPostgresCommentModerationRoutes(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Post("/admin/restore-spam", requireAdmin, restoreSpam)
	s.pages.Post("/admin/report-spam", requireAdmin, reportSpam)
	s.pages.Delete("/admin/comments", requireAdmin, deleteComment)
	cm := model.Comment{Nickname: "Visitor", Content: "Thanks", ArticleID: &s.post.ID, Version: 1, IsSpam: true}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	const restore = "/admin/restore-spam"
	const hide = "/admin/report-spam"
	const remove = "/admin/comments"
	request := func(path, session, aid string, want int) {
		t.Helper()
		method := "POST"
		if path == remove {
			method = "DELETE"
		}
		code, _, _ := s.page(t, method, path+"?id="+cm.ID+"&aid="+aid, session, nil)
		if code != want {
			t.Errorf("%s aid=%q: got %d, want %d", path, aid, code, want)
		}
	}
	check := func(count uint, spam bool) {
		t.Helper()
		var article model.Article
		if err := s.db.Take(&article, "id=?", s.post.ID).Error; err != nil || article.CommentNum != count {
			t.Fatalf("article count %d, want %d (%v)", article.CommentNum, count, err)
		}
		var stored model.Comment
		if err := s.db.Take(&stored, "id=?", cm.ID).Error; err != nil || stored.IsSpam != spam {
			t.Fatalf("spam %v, want %v (%v)", stored.IsSpam, spam, err)
		}
	}
	for _, path := range []string{restore, hide, remove} {
		request(path, "reader-session", s.post.ID, 403)
		request(path, "author-session", s.reader.ID, 404)
		request(path, "author-session", "invalid", 404)
	}
	check(0, true)
	for range 2 {
		request(restore, "author-session", s.post.ID, 200)
		check(1, false)
	}
	requireModerationEvent(t, s, "comment.restore", cm.ID, 1)
	request(hide, "author-session", "", 200)
	check(0, true)
	requireModerationEvent(t, s, "comment.spam", cm.ID, 1)
	request(restore, "author-session", "", 200)
	check(1, false)
	requireModerationEvent(t, s, "comment.restore", cm.ID, 2)
	request(remove, "author-session", s.post.ID, 200)
	request(remove, "author-session", s.post.ID, 404)
	var article model.Article
	var n int64
	if err := s.db.Take(&article, "id=?", s.post.ID).Error; err != nil || article.CommentNum != 0 {
		t.Errorf("count after delete %d (%v)", article.CommentNum, err)
	}
	if err := s.db.Model(&model.Comment{}).Where("id=?", cm.ID).Count(&n).Error; err != nil || n != 0 {
		t.Errorf("deleted comment still present: %d (%v)", n, err)
	}
	requireModerationEvent(t, s, "comment.delete", cm.ID, 1)
}
