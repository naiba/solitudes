package usercontent

import (
	"net/url"
	"strings"

	"golang.org/x/net/idna"
)

// ReadableLinkText shortens the display label only. Keep the original URL
// for navigation, Webmention verification and redirect encoding.
func ReadableLinkText(rawURL string) string {
	const maxPathRunes = 32
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return rawURL
	}
	host := strings.TrimPrefix(parsed.Host, "www.")
	if unicodeHost, err := idna.ToUnicode(strings.TrimPrefix(parsed.Hostname(), "www.")); err == nil && !strings.Contains(unicodeHost, ":") {
		host = unicodeHost
		if port := parsed.Port(); port != "" {
			host += ":" + port
		}
	}
	path := parsed.Path
	// Only a bare trailing slash is noise; "example.com?a=1" would misstate "example.com/?a=1".
	if !parsed.ForceQuery && parsed.RawQuery == "" && parsed.Fragment == "" {
		path = strings.TrimSuffix(path, "/")
	}
	if parsed.ForceQuery || parsed.RawQuery != "" {
		path += "?" + parsed.RawQuery
	}
	if parsed.Fragment != "" {
		path += "#" + parsed.Fragment
	}
	if pathRunes := []rune(path); len(pathRunes) > maxPathRunes {
		path = string(pathRunes[:maxPathRunes-1]) + "…"
	}
	return host + path
}
