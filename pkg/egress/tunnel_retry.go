package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"syscall"
	"time"
)

// A DNS lookup already has its own bounded recovery. Repeating the entire
// request after it fails would multiply the number of resolver connections.
type lookupFailure struct{ cause error }

func (e *lookupFailure) Error() string { return e.cause.Error() }
func (e *lookupFailure) Unwrap() error { return e.cause }

// A gateway failure during CONNECT is different from an HTTP response
// received from the destination. Never retry a response, including 429.
type tunnelUnavailable struct{ cause error }

func (e *tunnelUnavailable) Error() string { return e.cause.Error() }
func (e *tunnelUnavailable) Unwrap() error { return e.cause }

// UnexpectedTLSResponse identifies a non-TLS first record, before any
// application data was sent. Later protocol errors and certificate failures
// must not be mistaken for a broken tunnel.
func UnexpectedTLSResponse(err error) bool {
	var record tls.RecordHeaderError
	return errors.Is(err, http.ErrSchemeMismatch) || errors.As(err, &record) && record.Conn != nil
}

func brokenConnection(err error) bool {
	var cert *tls.CertificateVerificationError
	var dns *lookupFailure
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrNoProxy) || errors.Is(err, ErrUnsafeAddress) || errors.As(err, &cert) || errors.As(err, &dns) {
		return false
	}
	// DialPublic joins the outcomes for every checked address. One bad
	// gateway must not turn another address's access refusal into a retry.
	var group interface{ Unwrap() []error }
	if errors.As(err, &group) {
		for _, cause := range group.Unwrap() {
			if !brokenConnection(cause) {
				return false
			}
		}
		return len(group.Unwrap()) > 0
	}
	var gateway *tunnelUnavailable
	var timeout net.Error
	return UnexpectedTLSResponse(err) || errors.As(err, &gateway) || errors.As(err, &timeout) && timeout.Timeout() || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ETIMEDOUT)
}

// FailureStage reports a safe category without exposing an address or credentials.
func FailureStage(err error) string {
	var lookup *lookupFailure
	var cert *tls.CertificateVerificationError
	var tunnel *tunnelUnavailable
	switch {
	case errors.As(err, &lookup):
		return "dns"
	case errors.As(err, &cert), UnexpectedTLSResponse(err):
		return "tls"
	case errors.Is(err, ErrUnsafeAddress):
		return "policy"
	case IsLocal(err) || errors.As(err, &tunnel):
		return "proxy"
	default:
		return "origin"
	}
}

// LoginClient keeps the login provider's pre-send retry policy.
func LoginClient(timeout time.Duration) *http.Client {
	return ClientWithConnectRetry(timeout)
}

// ClientWithConnectRetry can reconnect for a service POST only until
// GotConn. A lost response may mean a code was consumed or a message sent.
func ClientWithConnectRetry(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &proxyTransport{retryBeforeSend: true}}
}

type retryBudgetKey struct{}
type dialAttemptKey struct{}

// WithRetryBudget shares two extra attempts across redirects and reads of
// the same feed. A new destination still receives its initial request.
func WithRetryBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryBudgetKey{}, new(atomic.Int32))
}

type tunnelRequests struct {
	pool                      *http.Transport
	owner                     *settings
	resolver, retryBeforeSend bool
}

func (t tunnelRequests) CloseIdleConnections() { t.pool.CloseIdleConnections() }

func (t tunnelRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	read := (req.Method == http.MethodGet || req.Method == http.MethodHead) && (req.Body == nil || req.Body == http.NoBody)
	exchange := t.retryBeforeSend && req.Method == http.MethodPost && req.GetBody != nil
	limit := 1
	if read || exchange {
		limit = 3
	}
	for attempt := 1; ; attempt++ {
		r := req
		pool := t.pool
		if attempt > 1 {
			if exchange {
				// No connection was acquired. Keep a successful new tunnel
				// available for the remaining calls to this service.
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				r = req.Clone(req.Context())
				r.Body = body
			} else {
				// Retry reads on a fresh tunnel without disrupting other readers.
				pool = t.pool.Clone()
				pool.DisableKeepAlives = true
			}
			if attempt == 2 {
				t.owner.metrics.retried.Add(1)
			}
		}
		budget, _ := req.Context().Value(retryBudgetKey{}).(*atomic.Int32)
		resp, err, acquired := t.attempt(pool, r, attempt < limit && (budget == nil || budget.Load() < 2))
		if pool != t.pool {
			pool.CloseIdleConnections()
		}
		if err == nil {
			if attempt > 1 && resp.StatusCode < 400 {
				t.owner.metrics.recovered.Add(1)
			}
			return resp, nil
		}
		if attempt >= limit || acquired && (exchange || UnexpectedTLSResponse(err)) || req.Context().Err() != nil || deadlineReached(req.Context()) {
			return nil, err
		}
		if current.Load() != t.owner || !brokenConnection(err) || budget != nil && budget.Add(1) > 2 {
			return nil, err
		}
	}
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error { defer b.cancel(); return b.ReadCloser.Close() }

func (t tunnelRequests) attempt(pool *http.Transport, r *http.Request, reserve bool) (*http.Response, error, bool) {
	ctx := r.Context()
	var connected atomic.Bool
	var startedTLS, startedResponse atomic.Int64
	var timer *time.Timer
	var cancel context.CancelFunc
	// Leave part of the original budget for a new tunnel. Once connected,
	// a slow origin and its response body keep the caller's full deadline.
	if until, ok := ctx.Deadline(); reserve && ok {
		var stop context.CancelCauseFunc
		ctx, stop = context.WithCancelCause(ctx)
		cancel = func() { stop(context.Canceled) }
		timer = time.AfterFunc(time.Until(until)/2, func() { stop(context.DeadlineExceeded) })
	}
	began := time.Now()
	trace := &httptrace.ClientTrace{
		TLSHandshakeStart: func() { startedTLS.Store(time.Since(began).Nanoseconds() + 1) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if start := startedTLS.Swap(0); start > 0 {
				t.owner.metrics.tls.record(time.Since(began)-time.Duration(start-1), err != nil)
			}
		},
		GotConn: func(httptrace.GotConnInfo) {
			connected.Store(true)
			startedResponse.Store(time.Since(began).Nanoseconds() + 1)
			if timer != nil && !t.resolver {
				timer.Stop()
			}
		},
	}
	// Transport detaches DialContext from request cancellation. Carry the
	// attempt's lifetime explicitly so a timed-out CONNECT cannot linger.
	dial := context.WithValue(ctx, dialAttemptKey{}, ctx)
	resp, err := pool.RoundTrip(r.WithContext(httptrace.WithClientTrace(dial, trace)))
	if timer != nil {
		timer.Stop()
		if err != nil {
			if errors.Is(context.Cause(ctx), context.DeadlineExceeded) && r.Context().Err() == nil {
				err = context.DeadlineExceeded
			}
			cancel()
		} else {
			resp.Body = &cancelBody{resp.Body, cancel}
		}
	}
	if start := startedResponse.Load(); start > 0 && !t.resolver {
		t.owner.metrics.response.record(time.Since(began)-time.Duration(start-1), err != nil || resp.StatusCode >= 400)
	}
	return resp, err, connected.Load()
}
