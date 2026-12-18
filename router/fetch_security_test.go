package router

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
