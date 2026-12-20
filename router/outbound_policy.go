package router

import (
	"errors"
	"net/http"

	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

var errServerBlocked = errors.New("server blocked")

type requestTransport func(*http.Request) (*http.Response, error)

func (f requestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func transportOf(client *http.Client) http.RoundTripper {
	if client.Transport == nil {
		return http.DefaultTransport
	}
	return client.Transport
}

// Check the actual destination on every hop. A queued URL or an allowed
// first hop says nothing about a later redirect or a newly blocked host.
func guardedFetch(client *http.Client, image bool) *http.Client {
	c := *client
	// Apply the same redirect boundary to clients with a custom transport.
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer")
		if err := egress.CheckRedirectCount(via); err != nil {
			return err
		}
		if err := validateFetchURL(req.URL.String()); err != nil {
			return err
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(req, via)
		}
		return nil
	}
	c.Transport = requestTransport(func(req *http.Request) (*http.Response, error) {
		raw := req.URL.String()
		if image {
			if imageAddressBlocked(raw) || imageBlockedNow(imageCacheName(raw)) {
				return nil, errImageBlocked
			}
		} else {
			blocked, err := lookupBlockedURL(raw)
			if err != nil {
				return nil, &egress.LocalError{Err: err}
			}
			if blocked {
				return nil, errServerBlocked
			}
		}
		return transportOf(client).RoundTrip(req)
	})
	return &c
}

// HTTP signatures bind both host and request-target. Sign each authorized
// hop anew. Discovery can continue to another feed host without credentials.
func signedDocument(client *http.Client, req *http.Request, key string, discovery bool) (*http.Response, error) {
	sign := func(r *http.Request) error {
		if err := activitypub.Sign(r, nil, instanceActorID()+"#main-key", key); err != nil {
			return &egress.LocalError{Err: err}
		}
		return nil
	}
	if err := sign(req); err != nil {
		return nil, err
	}
	c := guardedFetch(client, false)
	check := c.CheckRedirect
	c.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if err := check(next, via); err != nil {
			return err
		}
		next.Header.Del("Signature")
		next.Header.Del("Date")
		if !sameHost(req.URL.String(), next.URL.String()) {
			if !discovery || req.URL.Scheme == "https" && next.URL.Scheme != "https" {
				return errUnsafeFetchURL
			}
			return nil
		}
		return sign(next)
	}
	return c.Do(req)
}
