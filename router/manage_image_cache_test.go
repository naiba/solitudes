package router

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/translator"
)

// The image cache page lists every cached remote image for review, as a
// table or as previews with the same details, with filters by state.
func TestAdminImageCachePageListsAndPreviewsEntries(t *testing.T) {
	t.Chdir("..")
	previousSystem, previousEngine, previousTranslations, previousDir := solitudes.System, globalDynamicEngine.engine, translator.Trans, imageCacheDir
	t.Cleanup(func() {
		solitudes.System, globalDynamicEngine.engine, translator.Trans, imageCacheDir = previousSystem, previousEngine, previousTranslations, previousDir
		egress.Configure("")
	})
	egress.Configure("")
	imageCacheDir = t.TempDir()
	config := &model.Config{}
	config.Site.Theme, config.Admin.Theme = "indie", "default"
	config.Site.SpaceName = "Test Journal"
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
	if err := LoadTemplates(); err != nil {
		t.Fatal(err)
	}

	picture := pngBytes(t)
	now := time.Now()
	entries := []*imageCacheEntry{
		{URL: "https://cats.example/cat.png", Type: "image/png", Size: int64(len(picture)), FetchedAt: now, AccessedAt: now},
		{URL: "https://broken.example/missing.png", FailureKind: "status", Failure: "HTTP 404", FetchedAt: now.Add(-time.Minute)},
		{URL: "https://bad.example/blocked.png", Blocked: true, FetchedAt: now.Add(-2 * time.Minute)},
	}
	for _, entry := range entries {
		entry.Name = imageCacheName(entry.URL)
		if err := writeImageEntry(entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(imageDataPath(entries[0].Name), picture, 0o600); err != nil {
		t.Fatal(err)
	}

	app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
	app.Use(trans, func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxAccount, &model.Account{ID: "admin", Nickname: "Admin", Role: model.RoleAdmin})
		return nil
	})
	app.Get("/admin/image-cache", requireAdmin, imageCachePage)
	app.Get("/admin/image-cache/{name}/raw", requireAdmin, imageCachePreview)
	get := func(path string) (*http.Response, []byte) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Accept-Language", "en")
		response, err := testRequest(app, request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response, body
	}
	page := func(path string) *goquery.Document {
		t.Helper()
		response, body := get(path)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", path, response.StatusCode, body)
		}
		if response.Header.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s: Cache-Control %q", path, response.Header.Get("Cache-Control"))
		}
		document, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return document
	}

	list := page("/admin/image-cache")
	if list.Find(`[data-testid="image-cache-gallery"]`).Length() != 0 || list.Find("table.image-cache-table").Length() != 1 {
		t.Fatal("the default view is not the list")
	}
	rows := list.Find(`[data-testid="image-cache-entry"]`)
	if rows.Length() != 3 {
		t.Fatalf("want 3 entries, got %d", rows.Length())
	}
	// Newest first; each row names its source and state.
	for i, want := range []string{"https://cats.example/cat.png", "https://broken.example/missing.png", "https://bad.example/blocked.png"} {
		if !strings.Contains(rows.Eq(i).Text(), want) {
			t.Errorf("row %d does not show %s: %q", i, want, rows.Eq(i).Text())
		}
	}
	if !strings.Contains(rows.Eq(0).Text(), "image/png") || !strings.Contains(rows.Eq(1).Text(), "The image's site answered with an error.") || !strings.Contains(rows.Eq(1).Text(), "HTTP 404") || !rows.Eq(2).HasClass("spam-row") {
		t.Error("states are not shown: type for cached, reason for failed, marking for blocked")
	}
	if rows.Eq(0).Find(`[data-testid="image-cache-block"]`).Length() != 1 || rows.Eq(2).Find(`[data-testid="image-cache-unblock"]`).Length() != 1 ||
		rows.Eq(2).Find(`[data-testid="image-cache-block"]`).Length() != 0 {
		t.Error("actions do not match states")
	}
	if list.Find(`[data-testid="view-list"][aria-current="page"]`).Length() != 1 {
		t.Error("the list switch is not marked current")
	}
	if href := list.Find(`[data-testid="view-gallery"]`).AttrOr("href", ""); href != "/admin/image-cache?view=gallery" {
		t.Errorf("gallery switch link %q", href)
	}
	if list.Find(`[data-testid="egress-missing-notice"]`).Length() != 1 {
		t.Error("without an outgoing proxy the admin is not told")
	}
	if usage := list.Find(`[data-testid="image-cache-usage"]`).Text(); !strings.Contains(usage, "3") || !strings.Contains(usage, "512.0 MB") {
		t.Errorf("usage line %q", usage)
	}

	// Previews, filtered: the switch keeps the filter and only cached images
	// show a preview loaded from the admin copy, never from the source.
	gallery := page("/admin/image-cache?filter=failed&view=gallery")
	items := gallery.Find(`[data-testid="image-cache-gallery"] [data-testid="image-cache-entry"]`)
	if items.Length() != 1 || !strings.Contains(items.Text(), "https://broken.example/missing.png") || items.Find("img").Length() != 0 {
		t.Fatalf("failed filter in gallery: %q", items.Text())
	}
	if href := gallery.Find(`[data-testid="view-list"]`).AttrOr("href", ""); !strings.Contains(href, "filter=failed") || !strings.Contains(href, "view=list") {
		t.Errorf("list switch drops the filter: %q", href)
	}
	all := page("/admin/image-cache?view=gallery")
	images := all.Find(`[data-testid="image-cache-gallery"] img`)
	if images.Length() != 1 || images.AttrOr("src", "") != "/admin/image-cache/"+entries[0].Name+"/raw" {
		t.Fatalf("gallery previews: %d, first %q", images.Length(), images.AttrOr("src", ""))
	}
	if all.Find(`[data-testid="view-gallery"][aria-current="page"]`).Length() != 1 {
		t.Error("the gallery switch is not marked current")
	}

	for _, filter := range []string{"all", "unknown", ""} {
		if got := page("/admin/image-cache?filter=" + filter).Find(`[data-testid="image-cache-entry"]`).Text(); got != rows.Text() {
			t.Error("wrong list", filter)
		}
	}
	variant := &imageCacheEntry{URL: "https://images.example/photo?size=large", Type: "image/png", FetchedAt: now}
	variant.Name = imageCacheName(variant.URL)
	if err := writeImageEntry(variant); err != nil {
		t.Fatal(err)
	}
	records := 0
	record := func(*gorm.DB) error { records++; return nil }
	if err := moderateImageCacheEntry(variant.Name, "block", record); err != nil {
		t.Fatal(err)
	}
	for _, view := range []string{"list", "gallery"} {
		doc := page("/admin/image-cache?filter=blocked&view=" + view)
		if doc.Find(`[data-testid="image-cache-unblock"]`).Length() != 2 || doc.Find(`[data-testid="image-cache-covering"]`).Length() != 1 {
			t.Error("derived action", view)
		}
	}
	bare := imageCacheName(imageBlockAddress(variant.URL))
	if err := moderateImageCacheEntry(bare, "unblock", record); !errors.Is(err, errBatchUnchanged) || records != 1 {
		t.Error("derived unblock", err, records)
	}
	if err := moderateImageCacheEntry(variant.Name, "unblock", record); err != nil || records != 2 {
		t.Error("variant unblock", err, records)
	}
	if e, err := readImageEntry(bare); err == nil && e.Blocked {
		t.Error("bare still blocked")
	}
	// The admin copy is served from the cache; failed and unknown entries 404.
	response, body := get("/admin/image-cache/" + entries[0].Name + "/raw")
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, picture) || response.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("admin copy: %d %q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	for _, name := range []string{entries[1].Name, entries[2].Name, strings.Repeat("0", 64), "..%2Fsecret"} {
		if response, _ := get("/admin/image-cache/" + name + "/raw"); response.StatusCode != http.StatusNotFound {
			t.Errorf("preview of %s: %d, want 404", name, response.StatusCode)
		}
	}
}

// Deleting a blocked image keeps the block: deleting removed the record
// that blocked it, so the image was fetched and shown again, and the
// batch deletion did it unaudited. Only unblocking (audited) lifts it.
func TestDeletingABlockedImageKeepsTheBlock(t *testing.T) {
	previousDir := imageCacheDir
	t.Cleanup(func() { imageCacheDir = previousDir })
	imageCacheDir = t.TempDir()
	entry := &imageCacheEntry{URL: "https://bad.example/blocked.png", Blocked: true, FetchedAt: time.Now()}
	entry.Name = imageCacheName(entry.URL)
	if err := writeImageEntry(entry); err != nil {
		t.Fatal(err)
	}
	stillBlocked := func(step string) {
		t.Helper()
		if stored, err := readImageEntry(entry.Name); err != nil || !stored.Blocked {
			t.Fatalf("after %s: %+v %v", step, stored, err)
		}
	}
	var refused *httpError
	if err := moderateImageCacheEntry(entry.Name, "delete", nil); !errors.As(err, &refused) || refused.Code != http.StatusConflict {
		t.Fatalf("deleting a blocked image: %v", err)
	}
	stillBlocked("deleting it")
	if err := removeImageCacheEntry(entry.Name, false); !errors.Is(err, errImageBlockKept) {
		t.Fatalf("delete after concurrent block: %v", err)
	}
	if err := batchOperations["image-cache"]["delete"].run(nil, entry.Name, noBatchRecord); !errors.Is(err, errBatchUnchanged) {
		t.Fatalf("deleting it in a batch: %v", err)
	}
	stillBlocked("deleting it in a batch")
	if err := moderateImageCacheEntry(entry.Name, "unblock", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := readImageEntry(entry.Name); err == nil {
		t.Fatal("unblocking kept the record")
	}
}
