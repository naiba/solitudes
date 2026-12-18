package egress_test

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
)

// testResolver stands for the resolver in these tests: the proxies below
// tell the site it can be reached, unless a test says otherwise.
const (
	testResolver        = "https://192.0.2.53/dns-query"
	testResolverAddress = "192.0.2.53:443"
)

// socksProxy is a SOCKS5 proxy that answers every connection request with
// one reply code. It reports the resolver reachable unless failResolver.
func socksProxy(t *testing.T, reply byte, failResolver bool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				greeting := make([]byte, 2)
				if _, err := io.ReadFull(conn, greeting); err != nil {
					return
				}
				io.ReadFull(conn, make([]byte, greeting[1]))
				conn.Write([]byte{5, 0})
				request := make([]byte, 4)
				if _, err := io.ReadFull(conn, request); err != nil {
					return
				}
				var host string
				switch request[3] {
				case 1:
					address := make([]byte, 4)
					io.ReadFull(conn, address)
					host = net.IP(address).String()
				case 4:
					address := make([]byte, 16)
					io.ReadFull(conn, address)
					host = net.IP(address).String()
				case 3:
					size := make([]byte, 1)
					io.ReadFull(conn, size)
					name := make([]byte, int(size[0]))
					io.ReadFull(conn, name)
					host = string(name)
				}
				port := make([]byte, 2)
				io.ReadFull(conn, port)
				answer := reply
				if net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port)))) == testResolverAddress && !failResolver {
					answer = 0
				}
				conn.Write([]byte{5, answer, 0, 1, 0, 0, 0, 0, 0, 0})
			}()
		}
	}()
	return listener.Addr().String()
}

// useProxy configures the proxy and the test resolver.
func useProxy(t *testing.T, proxy string) {
	t.Helper()
	if err := egress.Configure(proxy); err != nil {
		t.Fatal(err)
	}
	egress.SetResolverForTest(testResolver)
}

// A SOCKS proxy's reply says whose failure it is. "General failure" is
// what common proxies (OpenSSH, Dante) answer when the target does not
// answer: taken for the proxy's, a server gone for good was retried
// forever. A ruleset refusal is the proxy's own policy.
func TestSOCKSRepliesAreToldApart(t *testing.T) {
	t.Cleanup(func() { egress.Configure("") })
	for reply, local := range map[byte]bool{
		1: false, // general SOCKS server failure
		2: true,  // connection not allowed by ruleset
		3: false, // network unreachable
		4: false, // host unreachable
		5: false, // connection refused
		6: false, // TTL expired
	} {
		useProxy(t, "socks5://"+socksProxy(t, reply, false))
		conn, err := egress.DialPublic(context.Background(), "tcp", "93.184.215.10:443")
		if conn != nil {
			conn.Close()
		}
		if err == nil || egress.IsLocal(err) != local {
			t.Errorf("SOCKS reply %d: %v, this site's: %v, want %v", reply, err, egress.IsLocal(err), local)
		}
	}
}

// A proxy that says it cannot reach the target, and cannot reach the
// resolver either, is failing itself: Tor without a circuit, or a proxy
// whose own connection is down, answers every target so. Taken for the
// target's word, its outage was counted against every server.
func TestAProxyThatReachesNothingIsThisSitesFailure(t *testing.T) {
	t.Cleanup(func() { egress.Configure("") })
	dial := func() error {
		t.Helper()
		conn, err := egress.DialPublic(context.Background(), "tcp", "93.184.215.10:443")
		if conn != nil {
			conn.Close()
		}
		return err
	}
	for _, reply := range []byte{1, 3, 4, 5, 6} {
		useProxy(t, "socks5://"+socksProxy(t, reply, true))
		if err := dial(); err == nil || !egress.IsLocal(err) {
			t.Errorf("SOCKS reply %d to every target: %v is not this site's", reply, err)
		}
	}
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		useProxy(t, proxy.URL)
		err := dial()
		proxy.Close()
		if err == nil || !egress.IsLocal(err) {
			t.Errorf("CONNECT answered %d to every target: %v is not this site's", status, err)
		}
	}
}

// The check of the proxy runs once for every failure waiting on it, and a
// caller waits for it only as long as its own deadline allows. The check
// held a lock for up to ten seconds, whatever the caller's deadline: when
// the proxy failed, every failing request (an image a visitor waited for,
// an inbox answering within twenty seconds) queued behind it.
func TestTheProxyCheckIsSharedAndKeepsCallersDeadlines(t *testing.T) {
	t.Cleanup(func() { egress.Configure("") })
	var checks atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == testResolverAddress {
			checks.Add(1)
			time.Sleep(400 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	useProxy(t, proxy.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	conn, err := egress.DialPublic(ctx, "tcp", "93.184.215.10:443")
	if conn != nil {
		conn.Close()
	}
	if err == nil || egress.IsLocal(err) {
		t.Fatalf("a caller that could not wait: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
		t.Fatalf("a caller with 100ms waited %v for the check", elapsed)
	}
	var waiting sync.WaitGroup
	for i := 0; i < 5; i++ {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			conn, err := egress.DialPublic(context.Background(), "tcp", "93.184.215.10:443")
			if conn != nil {
				conn.Close()
			}
			if err == nil || egress.IsLocal(err) {
				t.Errorf("with the proxy reaching the resolver: %v", err)
			}
		}()
	}
	waiting.Wait()
	if n := checks.Load(); n != 1 {
		t.Fatalf("the proxy was checked %d times, want once", n)
	}
}
