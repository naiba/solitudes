//go:build postgres_test

package router

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresOutgoingWebmentionManagement(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	const path = "/admin/webmentions/outgoing"
	s.pages.Get(path, requireAdmin, outgoingWebmentionsPage)
	s.pages.Delete(path+"/{id}", requireAdmin, deleteOutgoingWebmention)
	statuses := []string{model.OutgoingWebmentionPending, model.OutgoingWebmentionSent, model.OutgoingWebmentionNoEndpoint, model.OutgoingWebmentionFailed}
	var rows []model.OutgoingWebmention
	for _, state := range statuses {
		rows = append(rows, model.OutgoingWebmention{ArticleID: &s.post.ID, Source: "https://example.test/" + s.post.Slug, Target: "https://remote.example/" + state, Status: state, NextAttemptAt: time.Now()})
	}
	if err := s.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	failed := rows[len(rows)-1]
	if code, body, _ := s.page(t, "GET", path, "reader-session", nil); code != 403 || strings.Contains(body, failed.Target) {
		t.Fatalf("editor access %d", code)
	}
	list := func(status string, total int) *goquery.Selection {
		t.Helper()
		rec := accountRequest(s, "GET", path+"?status="+status, "author-session", "", "")
		if rec.Code != 200 || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("list %q: %d, %q", status, rec.Code, rec.Header().Get("Cache-Control"))
		}
		doc, err := goquery.NewDocumentFromReader(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		if got := doc.Find(`.comment-filter-link[href="?status=all"] span`).Text(); got != strconv.Itoa(total) {
			t.Errorf("total %q, want %d", got, total)
		}
		filtered := doc.Find(`[data-testid="admin-outgoing-webmention"]`)
		if n := doc.Find(".comment-filter-link.active span").Text(); n != strconv.Itoa(filtered.Length()) {
			t.Errorf("tab count %q disagrees with %d rows", n, filtered.Length())
		}
		return filtered
	}
	for _, row := range rows {
		visible := list(row.Status, len(rows))
		if visible.Length() != 1 || !strings.Contains(visible.Text(), row.Target) || !strings.Contains(visible.Text(), s.post.Title) || visible.Find(`a[href^="/r/go"]`).Length() != 1 {
			t.Errorf("wrong row or outbound link for %s", row.Status)
		}
	}
	if got := list("unknown", len(rows)).Length(); got != len(rows) {
		t.Fatalf("unknown status returned %d", got)
	}
	for _, step := range []struct {
		session, id string
		want        int
	}{
		{"reader-session", failed.ID, 403}, {"author-session", "invalid", 404}, {"author-session", failed.ID, 204}, {"author-session", failed.ID, 404},
	} {
		if code, _, _ := s.page(t, "DELETE", path+"/"+step.id, step.session, nil); code != step.want {
			t.Errorf("delete as %s: %d, want %d", step.session, code, step.want)
		}
	}
	if n := list(failed.Status, 3).Length(); n != 0 {
		t.Errorf("%d failed rows after deletion", n)
	}
	remaining := list("all", 3).Text()
	for _, row := range rows[:3] {
		if !strings.Contains(remaining, row.Target) {
			t.Errorf("lost %s", row.Status)
		}
	}
}

func TestPostgresAdminFederationRemovals(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	const base = "/admin/fediverse/"
	s.pages.Get(base+"blocks", requireAdmin, fediverseBlocksPage)
	s.pages.Post(base+"following/{id}/remove", requireAdmin, removeMemberFollowHandler)
	s.pages.Post(base+"posts/{id}/delete", requireAdmin, deleteRemotePostHandler)
	block := model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "blocked.example"}
	if err := s.db.Create(&block).Error; err != nil {
		t.Fatal(err)
	}
	if code, body, _ := s.page(t, "GET", base+"blocks", "reader-session", nil); code != 403 || strings.Contains(body, block.Target) {
		t.Errorf("editor block list access: %d", code)
	}
	rec := accountRequest(s, "GET", base+"blocks", "author-session", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), block.Target) || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Errorf("admin block list: %d", rec.Code)
	}
	const target = "https://reader.example/feed"
	sources := []model.FollowedSource{
		{AccountID: s.reader.ID, Kind: model.FollowKindFeed, Target: target, State: model.FollowStateActive},
		{AccountID: s.author.ID, Kind: model.FollowKindFeed, Target: target, State: model.FollowStateActive},
	}
	if err := s.db.Create(&sources).Error; err != nil {
		t.Fatal(err)
	}
	var posts []model.RemotePost
	for _, slug := range []string{"remove", "keep"} {
		posts = append(posts, model.RemotePost{Kind: model.FollowKindFeed, ObjectID: "feed:" + slug, URL: "https://reader.example/" + slug, Content: slug, PublishedAt: time.Now()})
	}
	if err := s.db.Create(&posts).Error; err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"following/" + sources[0].ID + "/remove", "posts/" + posts[0].ID + "/delete"} {
		for _, step := range []struct {
			session string
			want    int
		}{{"reader-session", 403}, {"author-session", 204}, {"author-session", 404}} {
			if code, _, _ := s.page(t, "POST", base+path, step.session, nil); code != step.want {
				t.Fatalf("%s: %d, want %d", path, code, step.want)
			}
		}
	}
	var kept []model.FollowedSource
	if err := s.db.Find(&kept).Error; err != nil || len(kept) != 1 || kept[0].ID != sources[1].ID || kept[0].State != model.FollowStateActive {
		t.Errorf("wrong subscription after removal: %v %v", kept, err)
	}
	var copies []model.RemotePost
	if err := s.db.Find(&copies).Error; err != nil || len(copies) != 1 || copies[0].ID != posts[1].ID || copies[0].Content != "keep" {
		t.Errorf("wrong local copy after deletion: %v %v", copies, err)
	}
	requireModerationEvent(t, s, "fediverse.following.remove", s.reader.ID, 1)
	requireModerationEvent(t, s, "fediverse.post.delete", posts[0].ID, 1)
}
