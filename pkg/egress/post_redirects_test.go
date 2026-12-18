package egress_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/naiba/solitudes/pkg/egress"
)

// A POST follows 307 and 308 only, a limited number of times; the answer
// of any other redirect stands.
func TestPostRedirectsFollowOnlyWhatKeepsThePost(t *testing.T) {
	var hops atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loop":
			hops.Add(1)
			http.Redirect(w, r, "/loop", http.StatusPermanentRedirect)
		case "/found":
			http.Redirect(w, r, "/landing", http.StatusFound)
		case "/landing":
			t.Error("a 302 was followed")
		}
	}))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = egress.PostRedirects(nil)
	if _, err := client.Post(server.URL+"/loop", "text/plain", strings.NewReader("body")); err == nil || hops.Load() != egress.MaxRedirects+1 {
		t.Fatalf("a redirect loop: %v after %d requests", err, hops.Load())
	}
	response, err := client.Post(server.URL+"/found", "text/plain", strings.NewReader("body"))
	if err != nil || response.StatusCode != http.StatusFound {
		t.Fatalf("a 302: %v %v", response, err)
	}
	response.Body.Close()
	refused := errors.New("refused")
	client.CheckRedirect = egress.PostRedirects(func(*http.Request, []*http.Request) error { return refused })
	if _, err := client.Post(server.URL+"/loop", "text/plain", strings.NewReader("body")); !errors.Is(err, refused) {
		t.Fatalf("a redirect the check refuses: %v", err)
	}
}
