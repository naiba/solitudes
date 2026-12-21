package egress_test

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

// Without a proxy nothing leaves: the site never falls back to a direct
// connection, which would reveal the server's address.
func TestNoProxyMeansNoOutgoingRequest(t *testing.T) {
	egress.Configure("")
	var contacted bool
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { contacted = true }))
	defer server.Close()
	for _, public := range []bool{true, false} {
		_, err := egress.Client(5*time.Second, public).Get(server.URL)
		if !errors.Is(err, egress.ErrNoProxy) {
			t.Errorf("public=%t: err = %v, want ErrNoProxy", public, err)
		}
	}
	if _, err := egress.Dial(context.Background(), "tcp", "example.com:25"); !errors.Is(err, egress.ErrNoProxy) {
		t.Errorf("Dial: err = %v, want ErrNoProxy", err)
	}
	if contacted || egress.Configured() {
		t.Fatal("a request left without a proxy")
	}
}

func TestParseProxyAcceptsOnlyUsableProxies(t *testing.T) {
	for raw, ok := range map[string]bool{
		"socks5://127.0.0.1:1080":             true,
		"http://user:pass@proxy.example:8080": true,
		"https://proxy.example:443":           true,
		"socks5://127.0.0.1":                  false,
		"ftp://proxy.example:21":              false,
		"http://proxy.example:8080/path":      false,
		"proxy.example:8080":                  false,
		"http://proxy.example:70000":          false,
	} {
		if _, err := egress.ParseProxy(raw); (err == nil) != ok {
			t.Errorf("ParseProxy(%q) err = %v, want ok=%t", raw, err, ok)
		}
	}
}

// Services the administrator configured are named to the proxy as they are,
// with the proxy's credentials.
func TestTrustedRequestsGoThroughTheProxyByName(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer service.Close()
	proxy := egresstest.Use(t, nil, nil)
	if err := egress.Configure(strings.Replace(proxy.URL, "http://", "http://user:secret@", 1)); err != nil {
		t.Fatal(err)
	}
	response, err := egress.Client(5*time.Second, false).Get(service.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	target := strings.TrimPrefix(service.URL, "http://")
	if string(body) != "ok" || len(proxy.Targets()) != 1 || proxy.Targets()[0] != target {
		t.Fatalf("body %q, proxy targets %v", body, proxy.Targets())
	}
	if got := proxy.Headers()[0].Get("Proxy-Authorization"); got != "Basic "+base64.StdEncoding.EncodeToString([]byte("user:secret")) {
		t.Fatalf("proxy credentials %q", got)
	}
}

// Addresses from readers and other sites are resolved through the proxy
// and the proxy is asked for the checked address, never the name: a second
// lookup at the proxy could otherwise answer with a private address.
func TestPublicRequestsResolveThroughTheProxyAndRefusePrivateAddresses(t *testing.T) {
	proxy := egresstest.Use(t, map[string][]string{
		"public.example":   {"93.184.215.14"},
		"internal.example": {"10.0.0.5"},
		"mixed.example":    {"93.184.215.14", "127.0.0.1"},
	}, func(string) bool { return false })
	client := egress.Client(5*time.Second, true)
	if _, err := client.Get("http://public.example/page"); err == nil || errors.Is(err, egress.ErrUnsafeAddress) {
		t.Fatalf("a public address must reach the proxy (refused there in this test): %v", err)
	}
	if targets := proxy.Targets(); len(targets) != 1 || targets[0] != "93.184.215.14:80" {
		t.Fatalf("proxy asked for %v, want the resolved public address", targets)
	}
	for _, raw := range []string{"http://internal.example/", "http://mixed.example/", "http://127.0.0.1/", "http://[::1]/", "http://169.254.169.254/latest"} {
		if _, err := client.Get(raw); !errors.Is(err, egress.ErrUnsafeAddress) {
			t.Errorf("%s: err = %v, want ErrUnsafeAddress", raw, err)
		}
	}
	if len(proxy.Targets()) != 1 {
		t.Fatalf("a private address reached the proxy: %v", proxy.Targets())
	}
}

// Public requests go to the web ports only. A proxy on the site's own
// host reached the host's other services through its public address (a
// database or an admin page listening on every address), which the
// firewall keeps from everyone else.
func TestPublicRequestsGoToWebPortsOnly(t *testing.T) {
	proxy := egresstest.Use(t, map[string][]string{"public.example": {"93.184.215.14"}}, func(string) bool { return false })
	client := egress.Client(5*time.Second, true)
	for _, raw := range []string{"http://public.example:5432/", "https://public.example:8443/", "http://93.184.215.14:6379/"} {
		if _, err := client.Get(raw); !errors.Is(err, egress.ErrUnsafeAddress) {
			t.Errorf("%s: err = %v, want ErrUnsafeAddress", raw, err)
		}
	}
	if targets := proxy.Targets(); len(targets) != 0 {
		t.Fatalf("another port reached the proxy: %v", targets)
	}
	for _, raw := range []string{"http://public.example/", "https://public.example:443/"} {
		if _, err := client.Get(raw); errors.Is(err, egress.ErrUnsafeAddress) {
			t.Errorf("%s was refused as unsafe", raw)
		}
	}
	if targets := proxy.Targets(); strings.Join(targets, " ") != "93.184.215.14:80 93.184.215.14:443" {
		t.Fatalf("proxy asked for %v", targets)
	}
}

// A server with several addresses is reached if any of them answers: only
// the first was tried, so one dead node stopped deliveries and images.
// IPv4 goes first, as some proxies cannot reach IPv6.
func TestPublicRequestsTryEveryCheckedAddress(t *testing.T) {
	proxy := egresstest.Use(t, map[string][]string{
		"several.example": {"2606:2800:220:1:248:1893:25c8:1946", "93.184.215.14", "93.184.215.15"},
	}, func(string) bool { return false })
	client := egress.Client(5*time.Second, true)
	if _, err := client.Get("http://several.example/"); err == nil || errors.Is(err, egress.ErrUnsafeAddress) {
		t.Fatalf("the proxy refuses every target in this test: %v", err)
	}
	want := []string{"93.184.215.14:80", "93.184.215.15:80", "[2606:2800:220:1:248:1893:25c8:1946]:80"}
	if targets := proxy.Targets(); strings.Join(targets, " ") != strings.Join(want, " ") {
		t.Fatalf("proxy asked for %v, want %v", targets, want)
	}
}

// A failed AAAA query does not throw away the IPv4 addresses: a resolver
// that could not answer for IPv6 made the whole name unreachable.
func TestPublicRequestsKeepAddressesWhenOneRecordTypeFails(t *testing.T) {
	proxy := egresstest.Use(t, map[string][]string{
		"ipv4only.example": {"93.184.215.16", egresstest.FailAAAA},
		"broken.example":   {egresstest.FailAAAA},
	}, func(string) bool { return false })
	client := egress.Client(5*time.Second, true)
	if _, err := client.Get("http://ipv4only.example/"); err == nil {
		t.Fatal("the proxy refuses every target in this test")
	}
	if targets := proxy.Targets(); len(targets) != 1 || targets[0] != "93.184.215.16:80" {
		t.Fatalf("proxy asked for %v, want the IPv4 address", targets)
	}
	if _, err := client.Get("http://broken.example/"); err == nil {
		t.Fatal("a name without any address must fail")
	}
	if len(proxy.Targets()) != 1 {
		t.Fatalf("a name without addresses reached the proxy: %v", proxy.Targets())
	}
}

// Lookups share one connection to the resolver: a new client per name
// opened a new proxy tunnel and TLS session for every host, which made the
// first delivery to each of hundreds of inboxes wait for two extra round
// trips.
func TestLookupsReuseTheResolverConnection(t *testing.T) {
	names := map[string][]string{}
	for i := 0; i < 20; i++ {
		names["name"+strconv.Itoa(i)+".example"] = []string{"93.184.215.14"}
	}
	proxy := egresstest.Use(t, names, func(string) bool { return false })
	client := egress.Client(5*time.Second, true)
	for host := range names {
		if _, err := client.Get("http://" + host + "/"); err == nil || errors.Is(err, egress.ErrUnsafeAddress) {
			t.Fatalf("%s: the proxy refuses every target in this test: %v", host, err)
		}
	}
	if len(proxy.Targets()) != len(names) {
		t.Fatalf("proxy targets %v, want one per name", proxy.Targets())
	}
	// A and AAAA are asked at the same time, so two connections; one not
	// yet put back when the next lookup starts adds another now and then.
	// One per name was 20.
	if tunnels := proxy.ResolverTunnels(); tunnels < 1 || tunnels > 6 {
		t.Fatalf("%d tunnels to the resolver for %d names, want at most 6", tunnels, len(names))
	}
}

// Concurrent deliveries resolve many names at once. The resolver
// connections they open are kept for the next names: with the default of
// two idle connections per host, every round of parallel lookups closed
// and reopened most of them.
func TestConcurrentLookupsKeepTheirResolverConnections(t *testing.T) {
	const parallel, rounds = 8, 3
	// Keep the first A and AAAA requests in flight together. With immediate
	// answers the transport can cancel competing dials, so counting CONNECTs
	// after a quiet period measured scheduling instead of pool reuse.
	var queries atomic.Int32
	ready := make(chan struct{})
	resolver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if queries.Add(1) == 2*parallel {
			close(ready)
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		if r.URL.Query().Get("type") == "A" {
			io.WriteString(w, `{"Answer":[{"Type":1,"TTL":60,"Data":"93.184.215.14"}]}`)
		} else {
			io.WriteString(w, `{"Status":0}`)
		}
	}))
	defer resolver.Close()
	resolverHost := resolver.Listener.Addr().String()
	proxy := egresstest.Use(t, nil, func(target string) bool { return target == resolverHost })
	egress.SetResolverForTest(resolver.URL)
	client := egress.Client(5*time.Second, true)
	defer client.CloseIdleConnections()
	for round := 0; round < rounds; round++ {
		var lookups sync.WaitGroup
		for i := 0; i < parallel; i++ {
			lookups.Go(func() {
				host := "host" + strconv.Itoa(round*parallel+i) + ".example"
				resp, err := client.Get("http://" + host + "/")
				if err == nil {
					resp.Body.Close()
					t.Errorf("expected the proxy to refuse %s", host)
				} else if !egress.IsLocal(err) || egress.FailureStage(err) != "proxy" {
					t.Errorf("expected a proxy refusal for %s, got %v", host, err)
				}
			})
		}
		lookups.Wait()
		var tunnels, targets int
		for _, target := range proxy.Targets() {
			switch target {
			case resolverHost:
				tunnels++
			case "93.184.215.14:80":
				targets++
			default:
				t.Fatalf("unexpected proxy target %q", target)
			}
		}
		want := (round + 1) * parallel
		if targets != want || int(queries.Load()) != 2*want || tunnels != 2*parallel {
			t.Fatalf("round %d: targets=%d queries=%d resolver tunnels=%d, want %d, %d and %d", round+1, targets, queries.Load(), tunnels, want, 2*want, 2*parallel)
		}
	}
}

func TestPublicAddress(t *testing.T) {
	for raw, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700:4700::1111": true,
		"127.0.0.1": false, "10.0.0.1": false, "169.254.169.254": false, "100.64.0.1": false, "240.0.0.1": false,
		"192.168.1.1": false, "::ffff:127.0.0.1": false, "::1": false, "2001:db8::1": false, "fd00::1": false, "0.0.0.0": false,
		// Documentation, local NAT64, IPv4-compatible, site-local and
		// discard addresses reach nothing public.
		"192.0.2.10": false, "198.51.100.10": false, "203.0.113.10": false, "64:ff9b:1::a00:1": false, "::a00:1": false,
		"fec0::1": false, "100::1": false,
		"2001:20::1": false, "2001:2::1": false, "3fff::1": false, "192.88.99.1": false,
		// IPv4-translated (SIIT) addresses lead to IPv4 addresses
		// unchecked; 5f00::/16 is SRv6 segment ids, inside a provider's
		// network.
		"::ffff:0:a00:1": false, "::ffff:0:7f00:1": false, "5f00::1": false,
	} {
		if got := egress.PublicAddress(netip.MustParseAddr(raw)); got != want {
			t.Errorf("PublicAddress(%s) = %t, want %t", raw, got, want)
		}
	}
}
func TestExistingClientFollowsProxyChanges(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer s.Close()
	p := egresstest.Use(t, nil, nil)
	c := egress.Client(time.Second*5, false)
	defer c.CloseIdleConnections()
	get := func() error {
		resp, err := c.Get(s.URL)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	if err := get(); err != nil {
		t.Fatal(err)
	}
	if err := egress.Configure(""); err != nil {
		t.Fatal(err)
	}
	if err := get(); !errors.Is(err, egress.ErrNoProxy) {
		t.Errorf("after removal: %v", err)
	}
	if err := egress.Configure(p.URL); err != nil {
		t.Fatal(err)
	}
	if err := get(); err != nil || len(p.Targets()) != 2 {
		t.Errorf("new tunnels %v %v", p.Targets(), err)
	}
}

func TestProxyRejectsUntrustedTLSCertificates(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("request sent with an untrusted certificate") }))
	defer server.Close()
	const host = "example.com"
	const address = "93.184.215.14"
	routes := map[string]string{host + ":443": server.Listener.Addr().String(), address + ":443": server.Listener.Addr().String()}
	proxy := egresstest.UseRouted(t, map[string][]string{host: {address}}, func(target string) bool { return routes[target] != "" }, routes)
	for _, public := range []bool{false, true} {
		_, err := egress.Client(5*time.Second, public).Get("https://" + host)
		var badCert *tls.CertificateVerificationError
		if !errors.As(err, &badCert) {
			t.Errorf("public=%t: want TLS verification failure, got %v", public, err)
		}
	}
	if targets := proxy.Targets(); len(targets) != 2 || targets[0] != host+":443" || targets[1] != address+":443" {
		t.Fatalf("proxy targets %v", targets)
	}
	if err := egress.Configure(server.URL); err != nil {
		t.Fatal(err)
	}
	_, err := egress.Client(5*time.Second, false).Get("https://" + host)
	var badCert *tls.CertificateVerificationError
	if !errors.As(err, &badCert) || !egress.IsLocal(err) {
		t.Errorf("HTTPS proxy must fail locally for untrusted certificate: %v", err)
	}
}
