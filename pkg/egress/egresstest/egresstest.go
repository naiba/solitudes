// Package egresstest provides a local proxy and DNS over HTTPS resolver so
// tests can exercise the outgoing proxy path without touching the network.
package egresstest

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/naiba/solitudes/pkg/egress"
)

// Proxy is a local HTTP CONNECT proxy. It records every requested target
// and opens a tunnel only to targets the test allows.
type Proxy struct {
	URL     string
	mu      sync.Mutex
	targets []string
	allow   func(target string) bool
	headers []http.Header
	// resolverTunnels counts tunnels opened to the resolver, so tests can
	// check that lookups reuse a connection.
	resolverTunnels int
}

// ResolverTunnels reports how many tunnels were opened to the resolver.
func (p *Proxy) ResolverTunnels() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resolverTunnels
}

// Targets lists what the site asked the proxy to connect to.
func (p *Proxy) Targets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

// Headers lists the request headers of each CONNECT.
func (p *Proxy) Headers() []http.Header {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]http.Header(nil), p.headers...)
}

// FailAAAA, listed among a name's addresses, makes the resolver answer the
// AAAA query for that name with a server error.
const FailAAAA = "fail:AAAA"

// Use configures the site to go through a local proxy and a local resolver
// answering from names (host -> addresses). Tunnels open only to the
// resolver and to targets allow accepts (nil allows every target).
func Use(t *testing.T, names map[string][]string, allow func(target string) bool) *Proxy {
	return UseRouted(t, names, allow, nil)
}

// UseRouted is Use with routes: a tunnel to a target listed (a public
// "address:port") is opened to the local address it maps to, so a test
// server can stand for a public one, which the site checks addresses
// against.
func UseRouted(t *testing.T, names map[string][]string, allow func(target string) bool, routes map[string]string) *Proxy {
	t.Helper()
	resolver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, kind := strings.TrimSuffix(r.URL.Query().Get("name"), "."), r.URL.Query().Get("type")
		type record struct {
			Type int
			TTL  int
			Data string
		}
		var answers []record
		for _, address := range names[name] {
			if address == FailAAAA && kind == "AAAA" {
				http.Error(w, "resolver failure", http.StatusInternalServerError)
				return
			}
			ip := net.ParseIP(address)
			if ip == nil {
				continue
			}
			if ip.To4() != nil && kind == "A" {
				answers = append(answers, record{1, 60, address})
			}
			if ip.To4() == nil && kind == "AAAA" {
				answers = append(answers, record{28, 60, address})
			}
		}
		w.Header().Set("Content-Type", "application/dns-json")
		json.NewEncoder(w).Encode(map[string]any{"Status": 0, "Answer": answers})
	}))
	t.Cleanup(resolver.Close)
	resolverHost := strings.TrimPrefix(resolver.URL, "http://")
	p := &Proxy{allow: allow}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		target := r.Host
		p.mu.Lock()
		if target != resolverHost {
			p.targets = append(p.targets, target)
			p.headers = append(p.headers, r.Header.Clone())
		} else {
			p.resolverTunnels++
		}
		p.mu.Unlock()
		if target != resolverHost && p.allow != nil && !p.allow(target) {
			http.Error(w, "target not allowed in this test", http.StatusForbidden)
			return
		}
		dialed := target
		if routed, ok := routes[target]; ok {
			dialed = routed
		}
		upstream, err := net.Dial("tcp", dialed)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			upstream.Close()
			http.Error(w, "no hijacking", http.StatusInternalServerError)
			return
		}
		client, buffered, err := hijacker.Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() {
			defer upstream.Close()
			if buffered.Reader.Buffered() > 0 {
				io.CopyN(upstream, buffered, int64(buffered.Reader.Buffered()))
			}
			io.Copy(upstream, client)
		}()
		go func() {
			defer client.Close()
			io.Copy(client, upstream)
		}()
	}))
	t.Cleanup(server.Close)
	p.URL = server.URL
	if err := egress.Configure(server.URL); err != nil {
		t.Fatal(err)
	}
	egress.SetResolverForTest(resolver.URL + "/dns-query")
	t.Cleanup(func() { egress.Configure("") })
	return p
}
