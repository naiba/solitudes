package egress

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestResolverFailureAndCacheLifetime(t *testing.T) {
	const zero = `{"Type":1,"TTL":0,"Data":"93.184.215.14"}`
	const positive = `{"Type":1,"TTL":120,"Data":"93.184.215.15"}`
	const ipv6 = `{"Type":28,"TTL":90,"Data":"2606:2800:220:1:248:1893:25c8:1946"}`
	for _, tc := range []struct {
		name, a, aaaa string
		local         bool
		ttl           int
	}{
		{"local-first", "local", "remote", true, -1}, {"local-last", "remote", "local", true, -1}, {"no-address", "", "", false, -1}, {"both-remote", "remote", "remote", false, -1},
		{"zero", zero, "", false, 0}, {"zero-first", zero + "," + positive, ipv6, false, 0}, {"zero-last", positive + "," + zero, "", false, 0}, {"partial", positive, "local", false, 30}, {"no-v6", positive, "", false, 120}, {"both", positive, ipv6, false, 90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				value := tc.a
				if r.URL.Query().Get("type") == "AAAA" {
					value = tc.aaaa
				}
				switch value {
				case "local":
					w.WriteHeader(503)
				case "remote":
					io.WriteString(w, `{"Status":2}`)
				default:
					io.WriteString(w, `{"Answer":[`+value+`]}`)
				}
			}))
			defer server.Close()
			host := tc.name + ".example"
			s := &settings{resolverClient: server.Client(), resolver: server.URL}
			start := time.Now()
			addresses, err := resolve(t.Context(), s, host)
			if IsLocal(err) != tc.local || (err != nil) != (tc.ttl < 0) || (len(addresses) == 0) != (tc.ttl < 0) {
				t.Errorf("%v %v local=%t", addresses, err, IsLocal(err))
			}
			entry, cached := s.cache[host]
			duration := time.Duration(tc.ttl) * time.Second
			if cached != (tc.ttl > 0) || cached && (entry.expires.Before(start.Add(duration)) || entry.expires.After(time.Now().Add(duration))) {
				t.Errorf("cached %t expires %s", cached, entry.expires.Sub(start))
			}
		})
	}
}

func TestMixedPublicDialOutcomes(t *testing.T) {
	for _, statuses := range [][2]int{{407, 502}, {502, 407}, {502, 502}, {407, 200}} {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			i := 0
			if strings.Contains(r.Host, "2606:") {
				i = 1
			}
			w.WriteHeader(statuses[i])
		}))
		u, _ := url.Parse(proxy.URL)
		s := &settings{proxy: u}
		s.health.checkedAt = time.Now()
		s.health.reachable = true
		previous := current.Swap(s)
		s.cache = map[string]cachedAddresses{}
		s.cache["several.test"] = cachedAddresses{addresses: []netip.Addr{netip.MustParseAddr("93.184.215.14"), netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946")}, expires: time.Now().Add(time.Minute)}
		conn, err := DialPublic(t.Context(), "tcp", "several.test:80")
		if conn != nil {
			conn.Close()
		}
		current.Store(previous)
		proxy.Close()
		if brokenConnection(err) != (statuses == [2]int{502, 502}) {
			t.Errorf("a policy refusal must stop recovery even when another address fails transiently: %v %v", statuses, err)
		}
		var unreachable *net.OpError
		if statuses == [2]int{502, 502} && !errors.As(err, &unreachable) {
			t.Errorf("an unanswered destination must remain a network failure: %v", err)
		}
		if (err == nil) != (statuses[1] == 200) || IsLocal(err) != (statuses[1] != 200 && (statuses[0] == 407 || statuses[1] == 407)) {
			t.Error(statuses, err, IsLocal(err))
		}
	}
}

func TestTLSMismatchDoesNotRestartDNSOrMixedDialFailures(t *testing.T) {
	for _, err := range []error{
		&lookupFailure{http.ErrSchemeMismatch},
		errors.Join(http.ErrSchemeMismatch, ErrUnsafeAddress),
		errors.Join(http.ErrSchemeMismatch, errors.New("refused by policy")),
	} {
		if brokenConnection(err) {
			t.Errorf("unexpected tunnel retry for %v", err)
		}
	}
}
