package egress_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func TestTunnelObservationsDistinguishCancellationFromTimeout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cause    error
		failures int64
	}{
		{"unused connection", context.Canceled, 0},
		{"attempt timed out", context.DeadlineExceeded, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect || r.Host != "reader.example:80" {
					t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				cancel(tc.cause)
				<-r.Context().Done()
			}))
			defer proxy.Close()
			if err := egress.Configure(proxy.URL); err != nil {
				t.Fatal(err)
			}
			defer egress.Configure("")
			conn, err := egress.Dial(ctx, "tcp", "reader.example:80")
			if err == nil {
				conn.Close()
				t.Fatal("canceled CONNECT returned a connection")
			}
			active, success, failure, _, _ := egress.LastObservations()
			tunnel := egress.Snapshot().Tunnel
			if !active || success != 0 || (failure != 0) != (tc.failures != 0) || tunnel.Count != tc.failures || tunnel.Failed != tc.failures {
				t.Fatalf("success=%d failure=%d tunnel=%+v", success, failure, tunnel)
			}
		})
	}
}

func TestProxyObservationsFollowActiveSettings(t *testing.T) {
	if err := egress.Configure(""); err != nil {
		t.Fatal(err)
	}
	empty := func(configured bool) {
		t.Helper()
		ok, ts, tf, ds, df := egress.LastObservations()
		if ok != configured || ts != 0 || tf != 0 || ds != 0 || df != 0 {
			t.Fatalf("expected empty snapshot, configured=%v, got %v %d %d %d %d", configured, ok, ts, tf, ds, df)
		}
	}
	empty(false)
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer service.Close()
	const allowed = "93.184.215.14:80"
	proxy := egresstest.UseRouted(t, map[string][]string{"page.example": {"93.184.215.14"}, "refused.example": {"93.184.215.15"}},
		func(target string) bool { return target == allowed }, map[string]string{allowed: strings.TrimPrefix(service.URL, "http://")})
	empty(true)
	if len(proxy.Targets()) != 0 || proxy.ResolverTunnels() != 0 {
		t.Fatal("snapshot sent traffic")
	}
	client := egress.Client(5*time.Second, true)
	defer client.CloseIdleConnections()
	before := time.Now().Unix()
	response, err := client.Get("http://page.example/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	ok, ts, tf, ds, df := egress.LastObservations()
	if response.StatusCode != 204 || !ok || ts < before || tf != 0 || ds < before || df != 0 {
		t.Fatalf("successful request: %d %v %d %d %d %d", response.StatusCode, ok, ts, tf, ds, df)
	}
	// Fail a real CONNECT and a name lookup independently. Neither erases the
	// last success, even while the health page is reading these observations.
	var failures sync.WaitGroup
	for _, host := range []string{"refused.example", "missing.example"} {
		failures.Go(func() {
			if resp, err := client.Get("http://" + host + "/"); err == nil {
				resp.Body.Close()
				t.Errorf("unexpected response from %s", host)
			}
		})
	}
	if active, success, _, lookup, _ := egress.LastObservations(); !active || success < ts || lookup < ds {
		t.Error("lost previous success")
	}
	failures.Wait()
	ok, ts, tf, ds, df = egress.LastObservations()
	after := time.Now().Unix()
	for _, stamp := range []int64{ts, tf, ds, df} {
		if !ok || stamp < before || stamp > after {
			t.Errorf("missing or stale observation: %v %d %d %d %d", ok, ts, tf, ds, df)
		}
	}
	if len(proxy.Targets()) != 2 {
		t.Errorf("unexpected target tunnels: %v", proxy.Targets())
	}
	egresstest.Use(t, nil, func(string) bool { return false })
	empty(true)
	if err := egress.Configure(""); err != nil {
		t.Fatal(err)
	}
	empty(false)
}
