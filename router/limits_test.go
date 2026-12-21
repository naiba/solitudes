package router

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func useLimits(t *testing.T, upload, remote, cache int) {
	t.Helper()
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "example.test"
	config.Limits.UploadMB, config.Limits.RemoteImageMB, config.Limits.ImageCacheMB = upload, remote, cache
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
}

// The upload limit used to be a 50 MB constant; it now follows Settings, for
// the request body bound and for each file.
func TestUploadLimitFollowsTheSetting(t *testing.T) {
	useLimits(t, 1, 0, 0)
	app := chi.NewRouter()
	app.Use(requestLifecycle(nil, nil))
	app.Post("/account/upload", serveEndpoint(func(w http.ResponseWriter, r *http.Request) error {
		if _, err := multipartForm(r); err != nil {
			return newHTTPError(http.StatusRequestEntityTooLarge)
		}
		return writeStatus(w, http.StatusNoContent)
	}))
	for _, tc := range []struct {
		size int
		want int
	}{{512 << 10, http.StatusNoContent}, {3 << 20, http.StatusRequestEntityTooLarge}} {
		body, contentType := multipartUpload(t, tc.size)
		request := httptest.NewRequest(http.MethodPost, "/account/upload", body)
		request.Header.Set("Content-Type", contentType)
		result := httptest.NewRecorder()
		app.ServeHTTP(result, request)
		if result.Code != tc.want {
			t.Errorf("%d byte upload with a 1 MB limit: status %d, want %d", tc.size, result.Code, tc.want)
		}
	}
	if uploadLimitBytes() != 1<<20 || uploadRequestLimitBytes() != 2<<20 {
		t.Fatalf("limits %d / %d", uploadLimitBytes(), uploadRequestLimitBytes())
	}
}

// A remote image above the setting is refused and recorded as too large.
func TestRemoteImageLimitFollowsTheSetting(t *testing.T) {
	picture := append(pngBytes(t), bytes.Repeat([]byte{0}, 2<<20)...)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(picture)
	}))
	t.Cleanup(host.Close)
	app := imageProxyApp(t)
	solitudes.System.Config().Limits.RemoteImageMB = 1
	egresstest.Use(t, nil, nil)
	raw := host.URL + "/big.png"
	if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusBadGateway {
		t.Fatalf("2 MB image with a 1 MB limit: %d", response.StatusCode)
	}
	entry, err := readImageEntry(imageCacheName(raw))
	if err != nil || entry.FailureKind != "size" || entry.Type != "" {
		t.Fatalf("entry %+v, %v", entry, err)
	}
	solitudes.System.Config().Limits.RemoteImageMB = 5
	removeImageCacheEntry(imageCacheName(raw), false)
	if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusOK {
		t.Fatalf("2 MB image with a 5 MB limit: %d", response.StatusCode)
	}
}

// Above the cache limit the least recently viewed images go first; blocked
// records stay.
func TestImageCachePrunesToTheSetting(t *testing.T) {
	useLimits(t, 0, 5, 16)
	previous := imageCacheDir
	imageCacheDir = t.TempDir()
	t.Cleanup(func() { imageCacheDir = previous })
	now := time.Now()
	entries := map[string]*imageCacheEntry{}
	for i, name := range []string{"oldest", "middle", "newest"} {
		entry := &imageCacheEntry{URL: "https://images.example/" + name, Type: "image/png", Size: 7 << 20,
			FetchedAt: now, AccessedAt: now.Add(time.Duration(i) * time.Hour)}
		entry.Name = imageCacheName(entry.URL)
		if err := writeImageEntry(entry); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(imageDataPath(entry.Name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		entries[name] = entry
	}
	blocked := &imageCacheEntry{URL: "https://images.example/blocked", Blocked: true, FetchedAt: now.Add(-48 * time.Hour)}
	blocked.Name = imageCacheName(blocked.URL)
	if err := writeImageEntry(blocked); err != nil {
		t.Fatal(err)
	}
	pruneImageCache()
	for name, kept := range map[string]bool{"oldest": false, "middle": true, "newest": true} {
		if _, err := readImageEntry(entries[name].Name); (err == nil) != kept {
			t.Errorf("%s kept = %v, want %v (21 MB in a 16 MB cache)", name, err == nil, kept)
		}
	}
	if _, err := readImageEntry(blocked.Name); err != nil {
		t.Error("a blocked record was pruned")
	}
}
