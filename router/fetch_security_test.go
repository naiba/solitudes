package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

// The private addresses are on the web port, routed to a private server:
// on its own port the port check refused them first, and the test passed
// without the address check.
func TestFetchImageRejectsInternalAddresses(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Write([]byte("secret"))
	}))
	defer server.Close()
	// Through a proxy that would tunnel anywhere: the refusal must come from
	// the site, before the proxy is asked.
	proxy := egresstest.UseRouted(t, map[string][]string{"localhost": {"127.0.0.1"}}, nil,
		map[string]string{"127.0.0.1:80": server.Listener.Addr().String()})
	for _, raw := range []string{
		"http://127.0.0.1/image.png",
		"http://localhost/image.png",
		"file:///etc/passwd",
		"http://user:pass@example.com/image.png",
	} {
		if _, _, err := fetchImage(context.Background(), raw); !errors.Is(err, egress.ErrUnsafeAddress) {
			t.Errorf("fetchImage(%q): %v, want ErrUnsafeAddress", raw, err)
		}
	}
	if called || len(proxy.Targets()) != 0 {
		t.Fatalf("private HTTP server was contacted (proxy targets %v)", proxy.Targets())
	}
}

func TestEditorImageImport(t *testing.T) {
	app, _ := redirectTestApplication(t)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("data/upload", 0755); err != nil {
		t.Fatal(err)
	}
	host, hits := imageHost(t)
	const address = "93.184.215.14:80"
	proxy := egresstest.UseRouted(t, map[string][]string{"photos.example": {"93.184.215.14"}}, nil,
		map[string]string{address: host.Listener.Addr().String()})
	const photo = "http://photos.example/cat.png"
	for _, tc := range []struct {
		session, url string
		status       int
	}{
		{"editor", photo, 403},
		{"admin", "http://127.0.0.1/cat.png", 400},
		{"admin", "http://photos.example/vector.svg", 400},
		{"admin", "http://photos.example/page.png", 400},
		{"admin", "http://photos.example/missing.png", 400},
		{"admin", "", 200},
	} {
		status, _, body := redirectRequest(t, app, "POST", "/admin/fetch", `{"url":"`+tc.url+`"}`, tc.session)
		if status != tc.status {
			t.Errorf("import %q as %s: %d %s", tc.url, tc.session, status, body)
		}
		if tc.url == "" {
			var response fetchResp
			if json.Unmarshal([]byte(body), &response) != nil || response.Code != 400 || response.Msg == "" || response.Data.URL != "" {
				t.Errorf("missing URL: %s", body)
			}
		}
	}
	if files, err := os.ReadDir("data/upload"); err != nil || len(files) != 0 || hits.Load() != 3 {
		t.Fatalf("rejected imports: files %v, requests %d, err %v", files, hits.Load(), err)
	}
	status, _, body := redirectRequest(t, app, "POST", "/admin/fetch", `{"url":"`+photo+`"}`, "admin")
	var result struct {
		Code *int
		Data struct{ OriginalURL, URL string }
	}
	if status != 200 || json.Unmarshal([]byte(body), &result) != nil || result.Code == nil || *result.Code != 0 || result.Data.OriginalURL != photo {
		t.Fatalf("import response: %d %s", status, body)
	}
	name := filepath.Base(result.Data.URL)
	if result.Data.URL != "/upload/"+name || !strings.HasSuffix(name, ".png") || name == "cat.png" {
		t.Fatalf("unexpected saved filename %q", result.Data.URL)
	}
	if picture, err := os.ReadFile("data" + result.Data.URL); err != nil || !bytes.Equal(picture, pngBytes(t)) {
		t.Fatalf("incorrect stored PNG (%d bytes): %v", len(picture), err)
	}
	targets := proxy.Targets()
	if len(targets) != 4 || hits.Load() != 4 {
		t.Fatalf("expected four proxied requests, got %v and %d requests", targets, hits.Load())
	}
	for _, target := range targets {
		if target != address {
			t.Errorf("unexpected tunnel destination %q", target)
		}
	}
}
