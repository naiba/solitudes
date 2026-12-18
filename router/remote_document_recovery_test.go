package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"testing"

	"github.com/naiba/solitudes/pkg/egress"
)

func TestAnnounceDocumentFailures(t *testing.T) {
	for _, tc := range []struct {
		err   error
		retry bool
	}{
		{nil, false},
		{context.Canceled, false},
		{context.DeadlineExceeded, true},
		{&net.OpError{Op: "read", Net: "tcp", Err: io.ErrUnexpectedEOF}, true},
		{&url.Error{Op: "Get", Err: io.EOF}, true},
		{&url.Error{Op: "Get", Err: io.ErrUnexpectedEOF}, true},
		// Without a transport failure these can be empty or truncated JSON.
		{io.EOF, false},
		{io.ErrUnexpectedEOF, false},
		{&json.SyntaxError{}, false},
		{&url.Error{Op: "Get", Err: egress.ErrUnsafeAddress}, false},
		{&url.Error{Op: "Get", Err: errUnsafeFetchURL}, false},
		{&egress.LocalError{Err: io.EOF}, true},
	} {
		if retryDocumentFetch(tc.err) != tc.retry {
			t.Errorf("%T (%v): want retry %t", tc.err, tc.err, tc.retry)
		}
	}
	for status, retry := range map[int]bool{
		0: false, 301: false, 400: false, 401: false, 403: false, 404: false,
		407: false, 408: true, 409: false, 410: false, 428: false, 429: true, 430: false,
		499: false, 500: true, 503: true, 599: true, 600: false,
	} {
		err := fmt.Errorf("fetch author: %w", &documentStatusError{status: status, address: "https://origin.test/actor"})
		if retryDocumentFetch(err) != retry {
			t.Errorf("%v: want retry %t", err, retry)
		}
	}
}
