package router

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/naiba/solitudes/pkg/egress"
)

// The fetch client, and a POST's policy wrapped around it (deliveries,
// Webmentions), follow the same number of redirects and say so when they
// stop. The fetch client stopped one redirect earlier, with the error of
// a private address: a POST's fifth redirect was refused, and the error
// kept with the delivery sent its reader looking for a private address.
func TestFetchesAndPostsFollowTheSameNumberOfRedirects(t *testing.T) {
	client := publicFetchClient()
	post := egress.PostRedirects(client.CheckRedirect)
	next := func() *http.Request {
		request := httptest.NewRequest(http.MethodPost, "https://example.com/next", nil)
		request.Response = &http.Response{StatusCode: http.StatusPermanentRedirect}
		return request
	}
	via := func(n int) []*http.Request {
		requests := make([]*http.Request, n)
		for i := range requests {
			requests[i] = httptest.NewRequest(http.MethodPost, "https://example.com/", nil)
		}
		return requests
	}
	for n := 1; n <= egress.MaxRedirects; n++ {
		if err := client.CheckRedirect(next(), via(n)); err != nil {
			t.Fatalf("fetch, redirect %d: %v", n, err)
		}
		if err := post(next(), via(n)); err != nil {
			t.Fatalf("POST, redirect %d: %v", n, err)
		}
	}
	for name, check := range map[string]func(*http.Request, []*http.Request) error{"fetch": client.CheckRedirect, "POST": post} {
		if err := check(next(), via(egress.MaxRedirects+1)); !errors.Is(err, egress.ErrTooManyRedirects) {
			t.Fatalf("%s, redirect %d: %v, want too many redirects", name, egress.MaxRedirects+1, err)
		}
	}
}

// A delivery follows a redirect within the server it was addressed to,
// never down to plain http: it is signed again for the new address, and
// signed for another host, an inbox could have this site's author sign
// a private message for any server it named.
func TestADeliveryFollowsRedirectsWithinItsServerOnly(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		allowed  bool
	}{
		{"https://social.example/inbox", "https://social.example/users/a/inbox", true},
		{"http://social.example/inbox", "https://social.example/inbox", true},
		{"https://social.example/inbox", "https://SOCIAL.example/inbox/", true},
		{"https://social.example/inbox", "http://social.example/inbox", false},
		{"https://social.example/inbox", "https://elsewhere.example/inbox", false},
		{"https://social.example/inbox", "https://sub.social.example/inbox", false},
	} {
		from, _ := url.Parse(tc.from)
		to, _ := url.Parse(tc.to)
		if err := deliveryRedirectAllowed(from, to); (err == nil) != tc.allowed {
			t.Errorf("%s -> %s: %v, want allowed %t", tc.from, tc.to, err, tc.allowed)
		}
	}
}
