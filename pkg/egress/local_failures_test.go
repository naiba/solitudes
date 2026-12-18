package egress_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

// closedAddress is a local address nothing listens on.
func closedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	return address
}

// A failure on this site's side (no proxy, a proxy that cannot be reached
// or refuses, a resolver that does not answer) is told apart from the
// other server not answering: the delivery queue counted a proxy outage
// against every server and, after half a day, gave all of them up.
func TestFailuresOnThisSitesSideAreToldApart(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { egress.Configure("") })
	dial := func(address string) error {
		t.Helper()
		conn, err := egress.DialPublic(ctx, "tcp", address)
		if conn != nil {
			conn.Close()
		}
		return err
	}
	egress.Configure("")
	if err := dial("93.184.215.10:443"); !egress.IsLocal(err) {
		t.Errorf("no proxy: %v is not this site's", err)
	}
	closed := closedAddress(t)
	for _, scheme := range []string{"http", "socks5"} {
		if err := egress.Configure(scheme + "://" + closed); err != nil {
			t.Fatal(err)
		}
		if err := dial("93.184.215.10:443"); err == nil || !egress.IsLocal(err) {
			t.Errorf("%s proxy that cannot be reached: %v is not this site's", scheme, err)
		}
	}
	// A proxy answers with a gateway status when it cannot reach the
	// server: that is the server's failure, while the proxy still reaches
	// the resolver. Other refusals are the proxy's.
	for status, local := range map[int]bool{http.StatusProxyAuthRequired: true, http.StatusForbidden: true,
		http.StatusBadGateway: false, http.StatusServiceUnavailable: false, http.StatusGatewayTimeout: false} {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == testResolverAddress {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(status)
		}))
		useProxy(t, proxy.URL)
		err := dial("93.184.215.10:443")
		proxy.Close()
		if err == nil || egress.IsLocal(err) != local {
			t.Errorf("CONNECT answered %d: %v, this site's: %v, want %v", status, err, egress.IsLocal(err), local)
		}
	}
	// A name that does not exist is the server's; a resolver that does not
	// answer is this site's.
	egresstest.Use(t, map[string][]string{"known.example": {"93.184.215.14"}}, nil)
	if err := dial("unknown.example:443"); err == nil || egress.IsLocal(err) {
		t.Errorf("a name without addresses: %v, this site's: %v", err, egress.IsLocal(err))
	}
	egress.SetResolverForTest("http://" + closed + "/dns-query")
	if err := dial("other.example:443"); err == nil || !egress.IsLocal(err) {
		t.Errorf("a resolver that does not answer: %v is not this site's", err)
	}
}
