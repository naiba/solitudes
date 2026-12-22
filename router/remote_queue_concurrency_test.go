package router

import (
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A site's work in a queue pass stops once it has taken its share of the
// pass; what is left waits for the next pass, in order, and later batches
// of the pass leave the site out. Counted per batch, a site answering
// every request slowly took a share of each batch: a pass of 40 batches
// took forty minutes, and its later rows, given a new share, went before
// the ones left from the batch before.
func TestASlowSiteTakesOnlyItsShareOfAQueuePass(t *testing.T) {
	synctest.Test(t, checkQueueHostBudget)
}

func checkQueueHostBudget(t *testing.T) {
	// Two slow requests consume the exact allowance, independently of
	// host load. The other site's work must be free to run meanwhile.
	requestTime := queueHostBudget / 2
	pass := newQueuePass()
	var mu sync.Mutex
	var ran []string
	batch := func(items ...string) []string {
		var groups queueGroups[string]
		for _, item := range items {
			host, _, _ := strings.Cut(item, "/")
			groups.add(host, item)
		}
		return groups.run(4, pass, func(item string) {
			mu.Lock()
			ran = append(ran, item)
			mu.Unlock()
			if strings.HasPrefix(item, "slow") {
				time.Sleep(requestTime)
			}
		})
	}
	started := time.Now()
	skipped := batch("slow/1", "slow/2", "slow/3", "slow/4", "fast/1")
	if len(skipped) != 2 || skipped[0] != "slow/3" || skipped[1] != "slow/4" {
		t.Fatalf("left after the first batch: %v", skipped)
	}
	if hosts := pass.exhausted(); len(hosts) != 1 || hosts[0] != "slow" {
		t.Fatalf("sites past their share: %v", hosts)
	}
	// A later batch of the same pass starts nothing more of the slow site
	// (its query leaves the site out; a row that got through anyway stays
	// handled, not to be read again in the pass).
	if skipped := batch("slow/5", "fast/2"); len(skipped) != 0 {
		t.Fatalf("left after the second batch: %v", skipped)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(ran, " ") != "slow/1 fast/1 slow/2 fast/2" && strings.Join(ran, " ") != "fast/1 slow/1 slow/2 fast/2" {
		t.Fatalf("ran %v", ran)
	}
	if elapsed := time.Since(started); elapsed != queueHostBudget {
		t.Fatalf("the pass took %v", elapsed)
	}
}

// A queue row's site is its host and port, lowercased, a query or
// fragment right after the host aside. The database reads it the same
// way (TestPostgresQueueHostSQLMatchesQueueHost compares the two there).
func TestQueueHostIsTheSiteOfAnAddress(t *testing.T) {
	for address, want := range map[string]string{
		"https://Example.COM/inbox":    "example.com",
		"https://example.com:8443/a/b": "example.com:8443",
		"https://example.com?x=1":      "example.com",
		"https://example.com#top":      "example.com",
		"http://[2001:DB8::1]:80/a":    "[2001:db8::1]",
	} {
		if host := queueHost(address); host != want {
			t.Errorf("queueHost(%s) = %q, want %q", address, host, want)
		}
	}
}
func TestQueueAndTransportAliases(t *testing.T) {
	for _, pair := range [][2]string{{"https://[2001:db8::1]/p", "https://[2001:0db8:0:0:0:0:0:1]/p"}, {"https://bücher.example/p", "https://xn--bcher-kva.example/p"}} {
		if imageBlockAddress(pair[0]) != imageBlockAddress(pair[1]) {
			t.Error(pair)
		}
	}
	for _, a := range []string{"https://EXAMPLE.org.:443/x", "http://example.org.:80/a", "https://example.org./"} {
		if queueHost(a) != "example.org" {
			t.Error(a)
		}
	}
	for _, pair := range [][2]string{{"https://example.org", "https://example.org:80"}, {"http://example.org:443", "https://example.org"}} {
		a, _ := url.Parse(pair[0])
		b, _ := url.Parse(pair[1])
		if deliveryRedirectAllowed(a, b) == nil {
			t.Error(pair)
		}
	}
}
