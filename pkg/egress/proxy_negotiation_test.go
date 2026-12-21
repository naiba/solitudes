package egress

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestExpiredTunnelDoesNotStartResolverProbe(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	proxyURL, err := ParseProxy(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := newSettings(proxyURL, DefaultResolver)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	if !s.proxyReachesResolver(ctx) {
		t.Fatal("an expired caller without a health result was charged a local outage")
	}
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	if s.health.checking != nil || !s.health.checkedAt.IsZero() {
		t.Fatal("a timed-out CONNECT started an extra resolver tunnel")
	}
}

// A proxy can accept TCP and never acknowledge the protocol handshake.
func TestProxyNegotiationDeadline(t *testing.T) {
	for _, scheme := range []string{"https", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan error, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				c, err := openProxyTunnel(ctx, &url.URL{Scheme: scheme, Host: listener.Addr().String()}, "example.org:443")
				if c != nil {
					c.Close()
				}
				done <- err
			}()
			c, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			select {
			case err := <-done:
				var timeout net.Error
				if !errors.As(err, &timeout) || !timeout.Timeout() {
					t.Errorf("expected negotiation timeout: %v", err)
				}
			case <-time.After(18 * time.Second):
				t.Fatal("no independent negotiation deadline")
			}
		})
	}
}
