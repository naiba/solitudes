package egress

import (
	"errors"
	"net/http"
)

// MaxRedirects bounds the redirects any outgoing request follows, a GET or
// a POST. Two limits once applied (5 for a POST, 4 in the fetch client it
// wraps), and a POST's fifth redirect was refused as if its address were
// private, which the error it left said.
const MaxRedirects = 5

// ErrTooManyRedirects is a request stopped after MaxRedirects redirects.
var ErrTooManyRedirects = errors.New("stopped after too many redirects")

// CheckRedirectCount refuses the redirect after MaxRedirects (via holds
// the requests made so far): the one limit every client applies.
func CheckRedirectCount(via []*http.Request) error {
	if len(via) > MaxRedirects {
		return ErrTooManyRedirects
	}
	return nil
}

// PostRedirects is the redirect policy of a POST that must reach its
// address with its body (a delivery, a Webmention). 307 and 308 keep the
// method and body: they are followed, at most MaxRedirects times and
// only where check (the client's own checks: public address, web port)
// allows. 301, 302 and 303 turn the POST into a GET without the body:
// their answer stands, and the request is not taken as received.
// Mastodon (http.rb, strict) does the same with a POST. Every redirect
// refused once, an endpoint moved to https with a 308 was never reached,
// and its notifications were retried until they failed.
func PostRedirects(check func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if request.Response == nil ||
			(request.Response.StatusCode != http.StatusTemporaryRedirect && request.Response.StatusCode != http.StatusPermanentRedirect) {
			return http.ErrUseLastResponse
		}
		if err := CheckRedirectCount(via); err != nil {
			return err
		}
		if check != nil {
			return check(request, via)
		}
		return nil
	}
}
