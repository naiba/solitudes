package egress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolverSharesMissAcrossCallersAndIsolatesSettings(t *testing.T) {
	var hits atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) <= 2 {
			started <- struct{}{}
		}
		<-release
		if r.URL.Query().Get("type") == "A" {
			io.WriteString(w, `{"Answer":[{"Type":1,"TTL":90,"Data":"93.184.215.14"}]}`)
		} else {
			io.WriteString(w, "{}")
		}
	}))
	defer server.Close()
	first := &settings{resolverClient: server.Client(), resolver: server.URL}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := resolve(ctx, first, "SHARED.test."); done <- err }()
	<-started
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancellation %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("lookup blocked a canceled caller")
	}
	close(release)
	if a, err := resolve(t.Context(), first, "shared.test"); err != nil || len(a) != 1 || hits.Load() != 2 {
		t.Errorf("second caller got %v, %v after %d requests", a, err, hits.Load())
	}
	if first.dns.success.Load() == 0 || first.dns.failure.Load() != 0 {
		t.Error("missing successful resolution sample")
	}
	next := &settings{resolverClient: server.Client(), resolver: server.URL}
	if _, err := resolve(t.Context(), next, "shared.test"); err != nil || hits.Load() != 4 {
		t.Errorf("fresh settings reused an old result: %d, %v", hits.Load(), err)
	}
}
