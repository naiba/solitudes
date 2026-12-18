package model

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"golang.org/x/net/idna"
)

// ErrBlockTargetHost is a block target whose server name cannot be written
// as activities write it (see NormalizeBlockHost).
var ErrBlockTargetHost = errors.New("the server name is not a valid domain name")

// NormalizeBlockHost writes a server name as activities and actor ids
// name it: in lower case, without a final dot, and in ASCII (punycode,
// "xn--…") when it was written in other letters. Kept in Unicode, a
// block of "例子.测试" never matched "xn--fsqu00a.xn--0zwm56d", the name
// every activity uses, and blocked nothing.
func NormalizeBlockHost(host string) (string, error) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return "", ErrBlockTargetHost
	}
	if net.ParseIP(host) != nil {
		return host, nil
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrBlockTargetHost, err)
	}
	// The lookup profile maps internationalized names, but permits empty
	// labels and overlong names that cannot be used for a DNS lookup.
	if len(ascii) > 253 {
		return "", ErrBlockTargetHost
	}
	for _, label := range strings.Split(ascii, ".") {
		if len(label) == 0 || len(label) > 63 {
			return "", ErrBlockTargetHost
		}
	}
	return ascii, nil
}

// NormalizeBlockTarget writes a block target as activities name it, so
// the blocks match (see NormalizeBlockHost): a server by its name alone,
// without a port (a block covers the whole server; "example.social:8080"
// was stored with its port and matched nothing); an account's address
// with its scheme and server so written and without the default port or
// a fragment. Written as typed, "https://spam.example./" was stored as
// "spam.example." and blocked nothing, and an account typed with
// capitals or ":443" was never matched. An error when the server name is
// not a domain name.
func NormalizeBlockTarget(kind, target string) (string, error) {
	target = strings.TrimSpace(target)
	if kind == FediverseBlockDomain {
		if host, _, err := net.SplitHostPort(target); err == nil {
			target = host
		}
		return NormalizeBlockHost(strings.Trim(target, "[]"))
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed.Host == "" {
		return "", ErrBlockTargetHost
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Fragment, parsed.RawFragment = "", ""
	host, err := NormalizeBlockHost(parsed.Hostname())
	if err != nil {
		return "", err
	}
	port := parsed.Port()
	if (parsed.Scheme == "https" && port == "443") || (parsed.Scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	parsed.Host = host
	return parsed.String(), nil
}
