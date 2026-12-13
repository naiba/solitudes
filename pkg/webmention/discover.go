package webmention

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// MaxDocumentBytes bounds every document read while sending or verifying.
const MaxDocumentBytes = 1 << 20

// UserAgent identifies the requests so site owners can recognise them.
const UserAgent = "Solitudes-Webmention (+https://github.com/naiba/solitudes)"

// ErrNoEndpoint means the target does not accept Webmentions.
var ErrNoEndpoint = errors.New("target advertises no webmention endpoint")

// Fetch reads a document with the size limit. The caller supplies a client
// that refuses private addresses: both URLs come from untrusted documents.
func Fetch(ctx context.Context, client *http.Client, method, raw string) (*http.Response, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, raw, nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("User-Agent", UserAgent)
	request.Header.Set("Accept", "text/html, application/xhtml+xml;q=0.9, */*;q=0.1")
	response, err := client.Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, MaxDocumentBytes))
	return response, body, err
}

// IsHTML reports whether a response declares an HTML document.
func IsHTML(response *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	return err == nil && (mediaType == "text/html" || mediaType == "application/xhtml+xml")
}

// DiscoverEndpoint follows the discovery order of the specification: the
// HTTP Link header first, then the first <link> or <a> with rel=webmention.
func DiscoverEndpoint(ctx context.Context, client *http.Client, target string) (string, error) {
	response, body, err := Fetch(ctx, client, http.MethodGet, target)
	if err != nil {
		return "", err
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return "", fmt.Errorf("target answered %d", response.StatusCode)
	}
	base := response.Request.URL
	for _, header := range response.Header.Values("Link") {
		if endpoint, ok := endpointFromLinkHeader(header); ok {
			return resolveEndpoint(base, endpoint)
		}
	}
	if !IsHTML(response) {
		return "", ErrNoEndpoint
	}
	document, err := goquery.NewDocumentFromReader(strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	if href, ok := document.Find("base[href]").First().Attr("href"); ok {
		if resolved, err := base.Parse(strings.TrimSpace(href)); err == nil {
			base = resolved
		}
	}
	endpoint, found := "", false
	document.Find("link[href], a[href]").EachWithBreak(func(_ int, element *goquery.Selection) bool {
		rel, _ := element.Attr("rel")
		if !relHas(rel, "webmention") {
			return true
		}
		endpoint, _ = element.Attr("href")
		found = true
		return false
	})
	if !found {
		return "", ErrNoEndpoint
	}
	return resolveEndpoint(base, endpoint)
}

// Send notifies an endpoint that source links to target.
func Send(ctx context.Context, client *http.Client, endpoint, source, target string) error {
	form := url.Values{"source": {source}, "target": {target}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("User-Agent", UserAgent)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, MaxDocumentBytes))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("endpoint answered %d", response.StatusCode)
	}
	return nil
}

// endpointFromLinkHeader reads one Link header (RFC 8288), which may list
// several comma-separated links, each with parameters after semicolons.
func endpointFromLinkHeader(header string) (string, bool) {
	for _, link := range splitOutsideQuotes(header, ',') {
		parts := splitOutsideQuotes(link, ';')
		reference := strings.TrimSpace(parts[0])
		if !strings.HasPrefix(reference, "<") || !strings.HasSuffix(reference, ">") {
			continue
		}
		for _, parameter := range parts[1:] {
			name, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(strings.TrimSpace(name), "rel") && relHas(strings.Trim(strings.TrimSpace(value), "\""), "webmention") {
				return reference[1 : len(reference)-1], true
			}
		}
	}
	return "", false
}

func splitOutsideQuotes(text string, separator rune) []string {
	var parts []string
	quoted, angled, start := false, false, 0
	for index, character := range text {
		switch {
		case character == '"':
			quoted = !quoted
		case character == '<' && !quoted:
			angled = true
		case character == '>' && !quoted:
			angled = false
		case character == separator && !quoted && !angled:
			parts = append(parts, text[start:index])
			start = index + 1
		}
	}
	return append(parts, text[start:])
}

func relHas(rel, value string) bool {
	for _, token := range strings.Fields(rel) {
		if strings.EqualFold(token, value) {
			return true
		}
	}
	return false
}

// An empty href is a valid endpoint: the target document itself. The query
// string of the endpoint must be preserved when sending.
func resolveEndpoint(base *url.URL, raw string) (string, error) {
	endpoint, err := base.Parse(strings.TrimSpace(raw))
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return "", ErrNoEndpoint
	}
	endpoint.Fragment = ""
	return endpoint.String(), nil
}
