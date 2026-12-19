//go:build postgres_test

package router

import (
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresMediaReferencesProtectUploads(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/admin/media", requireAdmin, media)
	s.pages.Delete("/admin/media", requireAdmin, mediaHandler)
	if err := s.db.AutoMigrate(&model.ArticleHistory{}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("data/upload", 0755); err != nil {
		t.Fatal(err)
	}
	files := []string{"current.png", "archive.png", "draft_image.png"}
	for _, name := range files {
		if err := os.WriteFile("data/upload/"+name, []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.Model(&s.post).Updates(map[string]any{"content": "![Cover](/upload/current.png) ![](/upload/draftXimage.png)", "version": 2, "visibility": model.VisibilityPrivate}).Error; err != nil {
		t.Fatal(err)
	}
	old := model.ArticleHistory{ArticleID: s.post.ID, Version: 1, Content: "![Before](/upload/archive.png)"}
	if err := s.db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	rec := accountRequest(s, "GET", "/admin/media?view=gallery", "author-session", "", "")
	doc, err := goquery.NewDocumentFromReader(rec.Body)
	if err != nil || rec.Code != 200 || doc.Find(".admin-gallery-item").Length() != 3 {
		t.Fatalf("gallery: %d %v", rec.Code, err)
	}
	for name, version := range map[string]string{"current.png": "2", "archive.png": "1", "draft_image.png": ""} {
		row := doc.Find(`img[alt="` + name + `"]`).Closest("li")
		link := row.Find(`a[href^="//example.test/"]`)
		want := ""
		if version != "" {
			want = "//example.test/" + s.post.Slug + "/v" + version
		}
		if row.Length() != 1 || link.AttrOr("href", "") != want {
			t.Errorf("reference for %q: %q want %q", name, link.AttrOr("href", ""), want)
		}
	}
	path := "/admin/media?name=" + url.QueryEscape(files[0])
	if code, _, _ := s.page(t, "DELETE", path, "reader-session", nil); code != 403 {
		t.Fatalf("editor delete: %d", code)
	}
	if code, _, _ := s.page(t, "DELETE", path, "author-session", nil); code != 409 {
		t.Errorf("referenced upload delete: %d", code)
	}
	status, result, events := postBatch(t, s.db, batchTestApp(&s.author), "media", "delete", files...)
	if status != 200 || result.Done != 1 || !slices.Equal(result.Failed, files[:2]) {
		t.Errorf("mixed batch: %d %+v", status, result)
	}
	for _, name := range files[:2] {
		if data, err := os.ReadFile("data/upload/" + name); err != nil || string(data) != name {
			t.Errorf("lost referenced file %s: %v", name, err)
		}
	}
	if _, err := os.Stat("data/upload/" + files[2]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unused upload still present: %v", err)
	}
	assertAuditTargets(t, events, "media.delete", s.author.ID, files[2])
	for _, name := range files[:2] {
		assertRefusalRecorded(t, events, "media.delete", s.author.ID, name, 409)
	}
	if err := s.db.Migrator().DropTable(&model.ArticleHistory{}); err != nil {
		t.Fatal(err)
	}
	if code, body, _ := s.page(t, "GET", "/admin/media", "author-session", nil); code != 500 || strings.Contains(body, "archive.png") {
		t.Errorf("gallery treated failed lookup as unused: %d", code)
	}
	if code, _, _ := s.page(t, "DELETE", "/admin/media?name=archive.png", "author-session", nil); code != 500 {
		t.Errorf("delete on lookup failure: %d", code)
	}
	if data, err := os.ReadFile("data/upload/archive.png"); err != nil || string(data) != "archive.png" {
		t.Errorf("lost upload on lookup failure: %v", err)
	}
}
