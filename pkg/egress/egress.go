// Package egress is the only way this site contacts other servers. Every
// outgoing connection goes through the proxy the administrator configured,
// so the server's own address is never revealed to the sites, fediverse
// servers and services it talks to. Without a proxy nothing leaves: callers
// get ErrNoProxy instead of a direct connection.
//
// Addresses that come from readers and other sites ("public" clients) are
// resolved with DNS over HTTPS, itself through the proxy, so not even a DNS
// query leaves directly; private, loopback and reserved addresses are
// refused, and the proxy is asked to connect to the checked address, so a
// second lookup cannot swap in a different one. Services the administrator
// configured (mail, login providers, Akismet, Telegram) are named to the
// proxy as they are.
package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
	"golang.org/x/sync/singleflight"
)

// ErrNoProxy is returned by every outgoing request while no proxy is set.
var ErrNoProxy = errors.New("no outgoing proxy is configured: set one in Settings; the site never contacts other servers directly")

// LocalError is a failure on this site's side of an outgoing request: no
// proxy, a proxy that cannot be reached or that refuses the request, a
// resolver that does not answer (callers also use it for their own part,
// such as reading the key a request is signed with). The other server was never asked, so
// callers must not count it against that server (the delivery queue gave
// every server up after a proxy outage of half a day).
type LocalError struct{ Err error }

func (e *LocalError) Error() string { return e.Err.Error() }
func (e *LocalError) Unwrap() error { return e.Err }

func local(err error) error { return &LocalError{Err: err} }

// IsLocal includes ambiguous plain text at the start of a TLS tunnel.
// Give it bounded local retries without attributing it to the destination.
func IsLocal(err error) bool {
	var failure *LocalError
	return errors.As(err, &failure) || errors.Is(err, ErrNoProxy) || UnexpectedTLSResponse(err)
}

// socksTargetReplies are the SOCKS replies about the target itself; any
// other failure of a SOCKS proxy (a ruleset refusal, an authentication
// failure) is the proxy's. "General failure" is what common proxies
// (OpenSSH, Dante) answer when the target does not answer: taken for the
// proxy's, a server gone for good was retried forever.
// Tor answers it, and "TTL expired", for its own missing circuits too:
// dial checks the proxy against the resolver before taking such a reply
// for the target's.
var socksTargetReplies = []string{"general SOCKS server failure", "network unreachable", "host unreachable", "connection refused", "TTL expired"}

// ErrUnsafeAddress refuses addresses inside private or reserved networks.
var ErrUnsafeAddress = errors.New("refusing a private, loopback or reserved address, or a port other than 80 and 443")

// DefaultResolver is the DNS over HTTPS endpoint for public names. It is an
// address, so reaching it needs no lookup of its own.
const DefaultResolver = "https://1.1.1.1/dns-query"

type settings struct {
	proxy    *url.URL
	resolver string
	// resolverClient is shared by every lookup under these settings. A
	// client per lookup opened a new proxy tunnel and TLS session for each
	// host name, two extra round trips before the first delivery to every
	// new inbox. A new proxy or resolver gets a new client.
	resolverClient *http.Client
	// health is whether the proxy reached the resolver lately (see
	// proxyReachesResolver).
	health       proxyHealth
	lookups      singleflight.Group
	cacheMu      sync.Mutex
	cache        map[string]cachedAddresses
	metrics      requestMetrics
	tunnels, dns requestObservations
}

type proxyHealth struct {
	mu        sync.Mutex
	checkedAt time.Time
	reachable bool
	// checking is closed when the check under way ends; nil without one.
	checking chan struct{}
}

func newSettings(proxy *url.URL, resolver string) *settings {
	resolverTransport := transport(false)
	// Every connection here goes to the one resolver. Concurrent deliveries
	// open several at once, and the default of two idle connections per
	// host closed the rest, so each round of lookups opened new tunnels.
	resolverTransport.MaxIdleConnsPerHost = resolverIdleConnections
	s := &settings{proxy: proxy, resolver: resolver}
	s.resolverClient = &http.Client{Timeout: 10 * time.Second, Transport: tunnelRequests{pool: resolverTransport, owner: s, resolver: true}}
	return s
}

// resolverIdleConnections covers the A and AAAA lookups of the concurrent
// deliveries.
const resolverIdleConnections = 16

// replaceSettings stores next and closes the idle resolver connections of
// the settings it replaces.
func replaceSettings(next *settings) {
	if previous := current.Swap(next); previous != nil && previous.resolverClient != nil {
		previous.resolverClient.CloseIdleConnections()
	}
}

var current atomic.Pointer[settings]

// ParseProxy accepts socks5://, http:// and https:// proxies with a host and
// port, optionally with a user name and password.
func ParseProxy(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" || parsed.Port() == "" || parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" {
		return nil, errors.New("the proxy must look like socks5://host:port or http://user:password@host:port")
	}
	switch parsed.Scheme {
	case "socks5", "http", "https":
	default:
		return nil, errors.New("the proxy must use socks5://, http:// or https://")
	}
	if port, err := strconv.Atoi(parsed.Port()); err != nil || port < 1 || port > 65535 {
		return nil, errors.New("the proxy port is not valid")
	}
	return parsed, nil
}

// Configure sets the proxy; an empty value stops all outgoing requests.
func Configure(rawProxy string) error {
	if strings.TrimSpace(rawProxy) == "" {
		replaceSettings(nil)
		return nil
	}
	parsed, err := ParseProxy(rawProxy)
	if err != nil {
		return err
	}
	replaceSettings(newSettings(parsed, DefaultResolver))
	return nil
}

// Configured reports whether outgoing requests can be made.
func Configured() bool { return current.Load() != nil }

// Client returns an HTTP client whose connections all go through the proxy.
// public is for addresses from readers and other sites; see the package
// comment. Environment proxy variables are never used.
func Client(timeout time.Duration, public bool) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &proxyTransport{public: public}}
}

// Checking only at dial time lets keep-alive and multiplexed HTTP/2
// requests outlive a proxy change. Never reuse a pool across settings.
type proxyTransport struct {
	mu              sync.Mutex
	public          bool
	retryBeforeSend bool
	active          *settings
	pool            *http.Transport
}

func (p *proxyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	next := current.Load()
	if p.active != next {
		if p.pool != nil {
			p.pool.CloseIdleConnections()
		}
		p.active = next
		p.pool = nil
		if next != nil {
			p.pool = transport(p.public)
		}
	}
	pool := p.pool
	p.mu.Unlock()
	if pool == nil {
		return nil, ErrNoProxy
	}
	return (tunnelRequests{pool: pool, owner: next, retryBeforeSend: p.retryBeforeSend}).RoundTrip(r)
}
func (p *proxyTransport) CloseIdleConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pool != nil {
		p.pool.CloseIdleConnections()
	}
}

// HeaderTimeout exposes the configured header limit independently of the active pool.
func (p *proxyTransport) HeaderTimeout() time.Duration { return responseHeaderTimeout }

const responseHeaderTimeout = 30 * time.Second

func transport(public bool) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if attempt, ok := ctx.Value(dialAttemptKey{}).(context.Context); ok {
				// Either the transport or the attempt can abandon a pending dial.
				dial, cancel := context.WithCancel(attempt)
				defer cancel()
				stop := context.AfterFunc(ctx, cancel)
				defer stop()
				ctx = dial
			}
			if public {
				return DialPublic(ctx, network, address)
			}
			return Dial(ctx, network, address)
		},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		// Do not preempt the Webmention worker’s 30 second request budget.
		ResponseHeaderTimeout: responseHeaderTimeout,
		MaxIdleConns:          20,
		IdleConnTimeout:       60 * time.Second,
	}
}

// Dial connects to a service the administrator configured, naming the
// host to the proxy.
func Dial(ctx context.Context, network, address string) (net.Conn, error) {
	settings := current.Load()
	if settings == nil {
		return nil, ErrNoProxy
	}
	return settings.dial(ctx, address)
}

// DialPublic connects to an address from a reader or another site: it
// resolves the name through the proxy, refuses unsafe addresses and asks
// the proxy for the checked address.
func DialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	settings := current.Load()
	if settings == nil {
		return nil, ErrNoProxy
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrUnsafeAddress
	}
	// Only the web ports, as Discourse's FinalDestination by default: a
	// proxy on the site's own host reached the host's other services
	// through its public address (a database or an admin page listening
	// on every address, kept from everyone else by the firewall), with any
	// address a member or another site gave.
	if port != "80" && port != "443" {
		return nil, ErrUnsafeAddress
	}
	addresses, err := resolve(ctx, settings, host)
	if err != nil {
		return nil, &lookupFailure{err}
	}
	for _, addr := range addresses {
		if !PublicAddress(addr) {
			return nil, ErrUnsafeAddress
		}
	}
	// Try every checked address, IPv4 first (some proxies cannot reach
	// IPv6): only the first was tried, so one dead node of a server with
	// several addresses stopped deliveries and image fetches.
	ordered := make([]netip.Addr, 0, len(addresses))
	for _, addr := range addresses {
		if addr.Unmap().Is4() {
			ordered = append(ordered, addr.Unmap())
		}
	}
	for _, addr := range addresses {
		if !addr.Unmap().Is4() {
			ordered = append(ordered, addr)
		}
	}
	// A later refusal by a peer cannot clear an earlier local outage.
	var failures []error
	for _, addr := range ordered {
		conn, err := settings.dial(ctx, net.JoinHostPort(addr.String(), port))
		if err == nil {
			return conn, nil
		}
		failures = append(failures, err)
		if ctx.Err() != nil || deadlineReached(ctx) {
			break
		}
	}
	return nil, errors.Join(failures...)
}

var reservedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	// Documentation (TEST-NET-1, -2, -3): never public.
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// IPv4-compatible addresses (deprecated) lead to IPv4 addresses
	// unchecked; site-local (deprecated) and discard-only reach nothing
	// public; a local NAT64 prefix leads into the proxy's own network.
	netip.MustParsePrefix("::/96"),
	// IPv4-translated addresses (SIIT, ::ffff:0:0:0/96) lead to IPv4
	// addresses unchecked, as IPv4-compatible ones; 5f00::/16 holds SRv6
	// segment ids, routed inside a provider's network. Both passed as
	// public, and reached internal hosts where the proxy's network
	// translates them.
	netip.MustParsePrefix("::ffff:0:0:0/96"),
	netip.MustParsePrefix("5f00::/16"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	// Reserved transition, ORCHID, benchmarking and documentation space.
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("2001:20::/28"), netip.MustParsePrefix("2001:2::/48"), netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

// PublicAddress reports whether an address is on the public internet.
func PublicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() {
		return false
	}
	for _, reserved := range reservedNetworks {
		if reserved.Contains(addr) {
			return false
		}
	}
	return true
}

// A socket deadline can fire before the context timer signals Done.
func deadlineReached(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// dial opens a tunnel to target through the configured proxy.
//
// The proxy's word that the target cannot be reached, or no word in time,
// is the target's only while the proxy can reach the resolver. A proxy
// failing itself answers every target the same way: Tor without a circuit
// answers "general failure" or "TTL expired", a proxy whose own connection
// is down answers 502. Taken for the target's word, its outage was counted
// against every server it was asked for.
func (s *settings) dial(ctx context.Context, target string) (net.Conn, error) {
	started := time.Now()
	conn, err := openProxyTunnel(ctx, s.proxy, target)
	// The transport can reuse a connection and cancel a competing dial.
	// Only an actual timeout (including the retry timer) counts as a
	// failure when cancellation interrupts the proxy handshake.
	if err == nil || ctx.Err() != context.Canceled || errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		s.metrics.tunnel.record(time.Since(started), err != nil)
		s.tunnels.record(err)
	}
	// Keep the socket error and its attribution while reporting the same
	// caller deadline regardless of which timer fired first.
	if errors.Is(err, os.ErrDeadlineExceeded) && deadlineReached(ctx) {
		err = fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
	}
	if err == nil || IsLocal(err) {
		return conn, err
	}
	if !s.proxyReachesResolver(ctx) {
		return nil, local(fmt.Errorf("%w (the proxy cannot reach the resolver either)", err))
	}
	// The proxy itself works. Preserve a dial failure even when CONNECT
	// reported it as an HTTP status, without changing its attribution.
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: err}
}

// proxyHealthTTL is how long the answer of proxyReachesResolver holds: one
// check covers the failures of a pass of deliveries.
const proxyHealthTTL = 30 * time.Second

// proxyReachesResolver reports whether the proxy can open a tunnel to the
// resolver, an address this site reaches through it all the time.
//
// One check serves every failure waiting for it, and each waits only as
// long as its own deadline allows; one that cannot wait takes its failure
// for the target's, as before the check existed, and the check goes on for
// the failures after it. The check held a lock for up to ten seconds, past
// any caller's deadline: when the proxy failed, every failing request (an
// image a visitor waited for, an inbox answering within twenty seconds)
// queued behind it.
func (s *settings) proxyReachesResolver(ctx context.Context) bool {
	s.health.mu.Lock()
	if !s.health.checkedAt.IsZero() && time.Since(s.health.checkedAt) < proxyHealthTTL {
		reachable := s.health.reachable
		s.health.mu.Unlock()
		return reachable
	}
	done := s.health.checking
	if done == nil {
		// An expired caller cannot use a new probe. Keep cached results
		// above, but do not open an extra tunnel after its last attempt.
		if ctx.Err() != nil || deadlineReached(ctx) {
			s.health.mu.Unlock()
			return true
		}
		done = make(chan struct{})
		s.health.checking = done
		go s.checkProxy(done)
	}
	s.health.mu.Unlock()
	select {
	case <-done:
		s.health.mu.Lock()
		defer s.health.mu.Unlock()
		return s.health.reachable
	case <-ctx.Done():
		return true
	}
}

// checkProxy opens a tunnel to the resolver and records whether it could.
func (s *settings) checkProxy(done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := openProxyTunnel(ctx, s.proxy, resolverAddress(s.resolver))
	if conn != nil {
		conn.Close()
	}
	s.health.mu.Lock()
	s.health.reachable, s.health.checkedAt, s.health.checking = err == nil, time.Now(), nil
	s.health.mu.Unlock()
	close(done)
}

// resolverAddress is the host and port of a resolver URL.
func resolverAddress(resolver string) string {
	parsed, err := url.Parse(resolver)
	if err != nil {
		return resolver
	}
	if parsed.Port() != "" {
		return parsed.Host
	}
	port := "443"
	if parsed.Scheme == "http" {
		port = "80"
	}
	return net.JoinHostPort(parsed.Hostname(), port)
}

// openProxyTunnel opens a tunnel to target. Failures reaching or using the
// proxy are this site's (LocalError); the proxy's word that the target
// cannot be reached, or no word in time, is the target's (see dial).
func openProxyTunnel(ctx context.Context, proxyURL *url.URL, target string) (net.Conn, error) {
	// A TCP dial deadline ends at accept. Bound SOCKS, TLS and CONNECT as
	// well, even when the transport detached the request's cancellation.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	direct := &net.Dialer{Timeout: 10 * time.Second}
	if proxyURL.Scheme == "socks5" {
		var auth *proxy.Auth
		if proxyURL.User != nil {
			password, _ := proxyURL.User.Password()
			auth = &proxy.Auth{User: proxyURL.User.Username(), Password: password}
		}
		dialer, err := proxy.SOCKS5("tcp", proxyURL.Host, auth, proxyDialer{direct})
		if err != nil {
			return nil, local(fmt.Errorf("outgoing proxy: %w", err))
		}
		conn, err := dialer.(proxy.ContextDialer).DialContext(ctx, "tcp", target)
		if err != nil {
			err = fmt.Errorf("outgoing proxy: %w", err)
			if IsLocal(err) || ctx.Err() != nil {
				return nil, err
			}
			for _, reply := range socksTargetReplies {
				if strings.Contains(err.Error(), reply) {
					return nil, &tunnelUnavailable{err}
				}
			}
			return nil, local(err)
		}
		return conn, nil
	}
	conn, err := direct.DialContext(ctx, "tcp", proxyURL.Host)
	if err != nil {
		return nil, local(fmt.Errorf("outgoing proxy: %w", err))
	}
	if proxyURL.Scheme == "https" {
		secured := tls.Client(conn, &tls.Config{ServerName: proxyURL.Hostname(), MinVersion: tls.VersionTLS12})
		if err := secured.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, local(fmt.Errorf("outgoing proxy: %w", err))
		}
		conn = secured
	}
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	// A deadline alone does not interrupt ReadResponse on early cancellation.
	interrupt := context.AfterFunc(ctx, func() { conn.Close() })
	defer interrupt()
	request := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		request += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username()+":"+password)) + "\r\n"
	}
	if _, err := io.WriteString(conn, request+"\r\n"); err != nil {
		conn.Close()
		return nil, local(fmt.Errorf("outgoing proxy: %w", err))
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		// No answer in time: the proxy is still waiting for the target.
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return nil, fmt.Errorf("outgoing proxy: %w", err)
		}
		return nil, local(fmt.Errorf("outgoing proxy: %w", err))
	}
	if response.StatusCode != http.StatusOK {
		conn.Close()
		err := fmt.Errorf("outgoing proxy refused the connection: %s", response.Status)
		// A gateway status is the proxy saying the target did not answer.
		switch response.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, &tunnelUnavailable{err}
		}
		return nil, local(err)
	}
	if !interrupt() {
		return nil, ctx.Err()
	}
	conn.SetDeadline(time.Time{})
	return &tunnel{Conn: conn, reader: reader}, nil
}

// proxyDialer connects to a SOCKS proxy; failing to, it is this site's
// failure.
type proxyDialer struct{ dialer *net.Dialer }

func (d proxyDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d proxyDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := d.dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, local(err)
	}
	return conn, nil
}

// tunnel returns bytes the CONNECT reply reader already buffered first.
type tunnel struct {
	net.Conn
	reader *bufio.Reader
}

func (t *tunnel) Read(p []byte) (int, error) { return t.reader.Read(p) }

type cachedAddresses struct {
	addresses []netip.Addr
	expires   time.Time
}

func resolve(ctx context.Context, settings *settings, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return []netip.Addr{addr}, nil
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A visitor giving up must not cancel another worker's lookup. Share
	// only this proxy's in-flight work, with its own bounded lifetime.
	result := settings.lookups.DoChan(host, func() (any, error) {
		settings.cacheMu.Lock()
		entry, ok := settings.cache[host]
		settings.cacheMu.Unlock()
		if ok && time.Now().Before(entry.expires) {
			return entry.addresses, nil
		}
		lookupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		started := time.Now()
		addresses, err := lookupFamilies(lookupCtx, settings, host)
		settings.metrics.dns.record(time.Since(started), err != nil)
		settings.dns.record(err)
		return addresses, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case answer := <-result:
		if answer.Err != nil {
			return nil, answer.Err
		}
		return answer.Val.([]netip.Addr), nil
	}
}

func lookupFamilies(ctx context.Context, settings *settings, host string) ([]netip.Addr, error) {
	// A and AAAA are asked at the same time; answers are still combined in
	// that order.
	kinds := []string{"A", "AAAA"}
	type lookupResult struct {
		addresses []netip.Addr
		ttl       int
		err       error
	}
	results := make([]lookupResult, len(kinds))
	var lookups sync.WaitGroup
	for i, kind := range kinds {
		lookups.Add(1)
		go func() {
			defer lookups.Done()
			found, answerTTL, err := lookup(ctx, settings.resolverClient, settings.resolver, host, kind)
			results[i] = lookupResult{found, answerTTL, err}
		}()
	}
	lookups.Wait()
	var addresses []netip.Addr
	ttl := 300
	// One record type failing keeps the other's answers: a resolver that
	// could not answer AAAA made a name with IPv4 addresses unreachable.
	// The partial answer is kept only briefly, so the failed type is asked
	// again soon.
	var lookupErr error
	for _, result := range results {
		if result.err != nil {
			// Preserve local failures from either family when neither succeeded.
			lookupErr = errors.Join(lookupErr, result.err)
			continue
		}
		addresses = append(addresses, result.addresses...)
		if len(result.addresses) > 0 && result.ttl < ttl {
			ttl = result.ttl
		}
	}
	if len(addresses) == 0 {
		if lookupErr != nil {
			return nil, lookupErr
		}
		return nil, fmt.Errorf("no address for %s", host)
	}
	// Zero is a real lifetime. An empty family contributes no lifetime.
	if ttl <= 0 {
		return addresses, nil
	}
	if ttl < 30 || lookupErr != nil {
		ttl = 30
	}
	settings.cacheMu.Lock()
	if settings.cache == nil || len(settings.cache) >= 10000 {
		settings.cache = map[string]cachedAddresses{}
	}
	settings.cache[host] = cachedAddresses{addresses: addresses, expires: time.Now().Add(time.Duration(ttl) * time.Second)}
	settings.cacheMu.Unlock()
	return addresses, nil
}

// lookup asks a DNS over HTTPS server (JSON API) for one record type.
func lookup(ctx context.Context, client *http.Client, resolver, host, kind string) ([]netip.Addr, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, resolver+"?name="+url.QueryEscape(host)+"&type="+kind, nil)
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Accept", "application/dns-json")
	// A resolver that cannot be reached or does not answer properly is this
	// site's failure; what it says about the name is the name's.
	response, err := client.Do(request)
	if err != nil {
		return nil, 0, local(fmt.Errorf("resolve %s: %w", host, err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, 0, local(fmt.Errorf("resolve %s: resolver answered %s", host, response.Status))
	}
	var answer struct {
		Status int
		Answer []struct {
			Type int
			TTL  int
			Data string
		}
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&answer); err != nil {
		return nil, 0, local(fmt.Errorf("resolve %s: %w", host, err))
	}
	if answer.Status != 0 && answer.Status != 3 {
		return nil, 0, fmt.Errorf("resolve %s: DNS status %d", host, answer.Status)
	}
	want := 1
	if kind == "AAAA" {
		want = 28
	}
	var addresses []netip.Addr
	ttl := 0
	for _, record := range answer.Answer {
		if record.Type != want {
			continue
		}
		addr, err := netip.ParseAddr(record.Data)
		if err != nil {
			continue
		}
		addresses = append(addresses, addr)
		if len(addresses) == 1 || record.TTL < ttl {
			ttl = record.TTL
		}
	}
	return addresses, ttl, nil
}

// SetResolverForTest points name resolution at another DNS over HTTPS
// server; tests use a local one.
func SetResolverForTest(resolver string) {
	if active := current.Load(); active != nil {
		replaceSettings(newSettings(active.proxy, resolver))
	}
}

// ProbeEndpoint reports the caller's address as other servers see it.
var ProbeEndpoint = "https://1.1.1.1/cdn-cgi/trace"

// Probe connects through the given proxy (not necessarily the configured
// one) and returns the address the internet sees for it.
func Probe(ctx context.Context, rawProxy string) (string, error) {
	proxyURL, err := ParseProxy(rawProxy)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return openProxyTunnel(ctx, proxyURL, address)
		},
	}}
	defer client.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, ProbeEndpoint, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<10))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(body), "\n") {
		if address, ok := strings.CutPrefix(line, "ip="); ok {
			return strings.TrimSpace(address), nil
		}
	}
	return "", errors.New("the proxy works, but the address check gave no answer")
}
