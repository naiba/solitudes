package egress_test

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func dropConnection(w http.ResponseWriter) {
	c, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		c.Close()
	}
}

func TestTunnelReadRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		drops, status, tunnels int
	}{{"immediate", 0, 200, 1}, {"second exit", 1, 200, 2}, {"third exit", 2, 200, 3}, {"bounded", 4, 0, 3}, {"status", 0, 503, 1}, {"permission", 0, 403, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("If-None-Match") != "current" || r.URL.Path != "/feed" || r.Host != "reader.example" {
					t.Error("request changed on retry")
				}
				if int(calls.Add(1)) <= tc.drops {
					dropConnection(w)
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, "response")
			}))
			defer site.Close()
			const target = "93.184.215.14:80"
			proxy := egresstest.UseRouted(t, map[string][]string{"reader.example": {"93.184.215.14"}}, func(address string) bool { return address == target }, map[string]string{target: site.Listener.Addr().String()})
			client := egress.Client(3*time.Second, true)
			defer client.CloseIdleConnections()
			req, _ := http.NewRequest("GET", "http://reader.example/feed", nil)
			req.Header.Set("If-None-Match", "current")
			resp, err := client.Do(req)
			if resp != nil {
				body, readErr := io.ReadAll(resp.Body)
				resp.Body.Close()
				if readErr != nil || string(body) != "response" || resp.StatusCode != tc.status {
					t.Errorf("response %v %s %v", resp.StatusCode, body, readErr)
				}
			}
			if (err != nil) != (tc.status == 0) || int(calls.Load()) != tc.tunnels || len(proxy.Targets()) != tc.tunnels || egress.IsLocal(err) {
				t.Fatalf("HTTP %d, wanted %d attempts, calls=%d tunnels=%v error=%v", tc.status, tc.tunnels, calls.Load(), proxy.Targets(), err)
			}
		})
	}
}

func TestResolverTunnelRecovery(t *testing.T) {
	var queries atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("type") == "AAAA" {
			fmt.Fprint(w, `{"Status":0}`)
			return
		}
		if queries.Add(1) < 3 {
			dropConnection(w)
			return
		}
		fmt.Fprint(w, `{"Answer":[{"Type":1,"TTL":30,"Data":"93.184.215.14"}]}`)
	}))
	defer s.Close()
	proxy := egresstest.Use(t, nil, func(target string) bool { return target == s.Listener.Addr().String() })
	egress.SetResolverForTest(s.URL)
	_, err := egress.Client(4*time.Second, true).Get("http://reader.example/feed")
	targets := proxy.Targets()
	if err == nil || !egress.IsLocal(err) || queries.Load() != 3 || len(targets) < 4 || len(targets) > 5 || targets[len(targets)-1] != "93.184.215.14:80" {
		t.Fatalf("queries %d targets %v err %v", queries.Load(), targets, err)
	}
}

func TestProxyNeverRepeatsAcceptedWrite(t *testing.T) {
	var calls atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || string(b) != "one-use" {
			t.Error("body", err)
		}
		calls.Add(1)
		dropConnection(w)
	}))
	defer site.Close()
	proxy := egresstest.Use(t, nil, nil)
	_, err := egress.Client(3*time.Second, false).Post(site.URL, "text/plain", strings.NewReader("one-use"))
	if err == nil || calls.Load() != 1 || len(proxy.Targets()) != 1 {
		t.Fatal(err, calls.Load(), proxy.Targets())
	}
}

func TestTunnelRetriesPlaintextDuringTLSHandshake(t *testing.T) {
	var handshakes atomic.Int32
	var nonHTTP atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "service.example:443" {
			t.Error("unexpected destination or unencrypted request")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		conn, stream, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		var record [5]byte
		if _, err := io.ReadFull(stream, record[:]); err != nil || record[0] != 22 {
			t.Errorf("expected TLS handshake, got %x, %v", record, err)
			return
		}
		if _, err := io.CopyN(io.Discard, stream, int64(binary.BigEndian.Uint16(record[3:]))); err != nil {
			t.Error(err)
			return
		}
		handshakes.Add(1)
		if nonHTTP.Load() {
			io.WriteString(conn, "unavailable")
			return
		}
		io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
	}))
	defer proxy.Close()
	if err := egress.Configure(proxy.URL); err != nil {
		t.Fatal(err)
	}
	defer egress.Configure("")
	for _, tc := range []struct {
		method   string
		client   *http.Client
		attempts int32
		nonHTTP  bool
	}{
		{"GET", egress.Client(3*time.Second, false), 3, true},
		{"GET", egress.Client(3*time.Second, false), 3, false},
		{"HEAD", egress.Client(3*time.Second, false), 3, false},
		{"POST", egress.Client(3*time.Second, false), 1, false},
		{"POST", egress.ClientWithConnectRetry(3 * time.Second), 3, false},
	} {
		start := handshakes.Load()
		nonHTTP.Store(tc.nonHTTP)
		var body io.Reader
		if tc.method == "POST" {
			body = strings.NewReader("one-use")
		}
		req, err := http.NewRequest(tc.method, "https://service.example/send", body)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tc.client.Do(req)
		stats := egress.Snapshot()
		if errors.Is(err, http.ErrSchemeMismatch) == tc.nonHTTP || !egress.UnexpectedTLSResponse(err) || egress.FailureStage(err) != "tls" || !egress.IsLocal(err) || handshakes.Load()-start != tc.attempts || int32(stats.TLS.Failed) != handshakes.Load() || stats.Response.Count != 0 {
			t.Fatalf("%s handshakes=%d, err=%v, metrics=%+v", tc.method, handshakes.Load()-start, err, stats)
		}
	}
}

func TestServicePostDoesNotRetryUntrustedCertificate(t *testing.T) {
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("untrusted service received the request")
	}))
	defer site.Close()
	proxy := egresstest.Use(t, nil, func(target string) bool { return target == site.Listener.Addr().String() })
	_, err := egress.ClientWithConnectRetry(3*time.Second).Post(site.URL, "text/plain", strings.NewReader("one-use"))
	var cert *tls.CertificateVerificationError
	if !errors.As(err, &cert) || egress.IsLocal(err) || len(proxy.Targets()) != 1 || egress.Snapshot().Retried != 0 {
		t.Fatalf("expected a single failed certificate check, got %v, %v", proxy.Targets(), err)
	}
}

func TestCanceledReadDoesNotTryAnotherExit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer service.Close()
	proxy := egresstest.Use(t, nil, nil)
	r, _ := http.NewRequestWithContext(ctx, "GET", service.URL, nil)
	_, err := egress.Client(time.Second, false).Do(r)
	if !errors.Is(err, context.Canceled) || len(proxy.Targets()) != 1 {
		t.Fatal(err, proxy.Targets())
	}
}

func TestRetryBudgetAcrossRedirect(t *testing.T) {
	var first, second atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			if first.Add(1) <= 2 {
				dropConnection(w)
				return
			}
			http.Redirect(w, r, "/redirected", http.StatusFound)
			return
		}
		second.Add(1)
		dropConnection(w)
	}))
	defer site.Close()
	egresstest.Use(t, nil, nil)
	r, err := http.NewRequestWithContext(egress.WithRetryBudget(t.Context()), "GET", site.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = egress.Client(3*time.Second, false).Do(r)
	if err == nil || first.Load() != 3 || second.Load() != 1 {
		t.Fatalf("err=%v, requests=%d,%d", err, first.Load(), second.Load())
	}
	m := egress.Snapshot()
	if m.Retried != 1 || m.Recovered != 1 || m.Response.Failed != 3 || m.Response.Count != 4 {
		t.Errorf("expected a single recovered request before redirect, got %+v", m)
	}
}

func TestRetryExhaustedResolver(t *testing.T) {
	var a, aaaa atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("type") == "AAAA" {
			aaaa.Add(1)
		} else {
			a.Add(1)
		}
		dropConnection(w)
	}))
	defer s.Close()
	proxy := egresstest.Use(t, nil, func(target string) bool { return target == s.Listener.Addr().String() })
	egress.SetResolverForTest(s.URL)
	_, err := egress.Client(4*time.Second, true).Get("http://reader.example/feed")
	m := egress.Snapshot()
	if !egress.IsLocal(err) || egress.FailureStage(err) != "dns" || a.Load() != 3 || aaaa.Load() != 3 || len(proxy.Targets()) != 6 || m.Retried != 2 || m.Recovered != 0 || m.DNS.Failed != 1 {
		t.Fatalf("A %d AAAA %d targets %v err %v metrics %+v", a.Load(), aaaa.Load(), proxy.Targets(), err, m)
	}
}

func TestRetryAbandonsSlowTunnels(t *testing.T) {
	// A returned timeout must also interrupt CONNECT on the socket. Otherwise
	// every replacement exit leaves the previous proxy request running.
	var opened atomic.Int32
	closed := make(chan struct{}, 4)
	stop := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "reader.example:80" {
			t.Errorf("unexpected request while retrying a slow tunnel: %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		opened.Add(1)
		select {
		case <-r.Context().Done():
			closed <- struct{}{}
		case <-stop:
		}
	}))
	defer proxy.Close()
	defer close(stop)
	if err := egress.Configure(proxy.URL); err != nil {
		t.Fatal(err)
	}
	defer egress.Configure("")
	_, err := egress.Client(time.Second, false).Get("http://reader.example/feed")
	if !errors.Is(err, context.DeadlineExceeded) || opened.Load() != 3 {
		t.Fatalf("attempts=%d err=%v", opened.Load(), err)
	}
	deadline := time.After(time.Second)
	for i := range 3 {
		select {
		case <-closed:
		case <-deadline:
			t.Fatalf("only %d of 3 abandoned tunnels closed", i)
		}
	}
}
