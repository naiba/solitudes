package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/mmcdole/gofeed"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

// maxFeedBytes bounds a fetched feed or the page that names it.
const maxFeedBytes = 4 << 20

// followError is a refusal the member can act on; Key names its message.
type followError struct{ Key string }

func (e *followError) Error() string { return e.Key }

var (
	errFollowNotFound = &followError{"following_error_not_found"}
	errFollowLocal    = &followError{"following_error_local"}
	errFollowBlocked  = &followError{"following_error_blocked"}
	errFollowInvalid  = &followError{"following_error_invalid"}
)

// followCandidate is what an address the member typed resolves to.
type followCandidate struct {
	Emojis string
	Kind   string
	Target string
	Name   string
	Handle string
	URL    string
	Icon   string
	// A follow-back applies only to the accepted request the member saw.
	followBack *model.FediverseFollower
	// feed is the parsed feed, stored at once so the reading page is not
	// empty until the first poll.
	feed      *gofeed.Feed
	feedFinal string
	feedETag  string
	feedLast  string
}

var fediverseHandlePattern = regexp.MustCompile(`^@?([^@\s/]+)@([^@\s/]+\.[^@\s/]+)$`)

// actorTypes are the ActivityStreams types a member can follow.
var actorTypes = map[string]bool{"Person": true, "Service": true, "Application": true, "Group": true, "Organization": true}

// webfingerBase is where WebFinger is asked for a handle's account. Tests
// point it at a local server.
var webfingerBase = func(host string) string { return "https://" + host }

// resolveFollowTarget turns what a member typed into something to follow: a
// fediverse handle (@user@host) or the address of an account, a site that
// names its account or feed, or a feed itself.
func resolveFollowTarget(ctx context.Context, input string) (*followCandidate, error) {
	input = strings.TrimSpace(input)
	if input == "" || len(input) > 2048 {
		return nil, errFollowInvalid
	}
	if match := fediverseHandlePattern.FindStringSubmatch(input); match != nil && !strings.Contains(input, "://") {
		host := strings.ToLower(match[2])
		if strings.EqualFold(host, siteHost()) {
			return nil, errFollowLocal
		}
		actorURL, _, err := webfingerActor(ctx, match[1], host)
		if err != nil {
			return nil, errFollowNotFound
		}
		return actorCandidate(ctx, actorURL)
	}
	if !strings.Contains(input, "://") {
		input = "https://" + input
	}
	parsed, err := url.Parse(input)
	if err != nil || validateFetchURL(input) != nil {
		return nil, errFollowInvalid
	}
	if strings.EqualFold(parsed.Host, siteHost()) {
		return nil, errFollowLocal
	}
	if blocked, err := lookupBlockedURL(input); err != nil {
		return nil, err
	} else if blocked {
		return nil, errFollowBlocked
	}
	// The address is read once, as an account, a feed or a page. It was
	// read as an account and then again as a feed or page, and an account
	// read again to be stored.
	document, page, err := readFollowAddress(ctx, input)
	if err != nil {
		return nil, errFollowNotFound
	}
	// An ActivityPub account answers its own address with its actor. A
	// document naming another address is read from there, its own word.
	if document != nil {
		if id := document.String("id"); id != input {
			return actorCandidate(ctx, id)
		}
		return actorCandidateFrom(ctx, input, document)
	}
	return discoverFromFetched(ctx, page, true)
}

// fetchedPage is a feed or page read from an address.
type fetchedPage struct {
	feed               *gofeed.Feed
	original, final    string
	etag, lastModified string
	// body is the page when it is not a feed, to look for links in.
	body []byte
}

// readFollowAddress reads an address a member wants to follow, asking for
// an ActivityPub document first, then a feed, then a page. document is set
// when the answer is an account; otherwise page holds the feed or page.
func readFollowAddress(ctx context.Context, address string) (activitypub.Object, *fetchedPage, error) {
	key, err := actorKey("")
	if err != nil {
		return nil, nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Accept", activitypub.ContentType+", application/ld+json; profile=\"https://www.w3.org/ns/activitystreams\", "+
		"application/rss+xml;q=0.9, application/atom+xml;q=0.9, application/feed+json;q=0.9, application/xml;q=0.8, text/xml;q=0.8, text/html;q=0.7, */*;q=0.5")
	request.Header.Set("User-Agent", fediverseUserAgent())
	client := remoteReadClient(ctx)
	defer client.CloseIdleConnections()
	response, err := signedDocument(client, request, key.PrivateKeyPEM, true)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("%s answered %d", address, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxFeedBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > maxFeedBytes {
		return nil, nil, errors.New("the address answered too much")
	}
	final := response.Request.URL.String()
	// An account is taken only from its own host, as signedFetch requires.
	if strings.Contains(response.Header.Get("Content-Type"), "json") && len(body) <= maxActivityBytes && sameHost(final, address) {
		var document activitypub.Object
		if json.Unmarshal(body, &document) == nil && actorTypes[document.Type()] {
			return document, nil, nil
		}
	}
	page := &fetchedPage{original: address, final: final, body: body}
	if feed, err := gofeed.NewParser().Parse(bytes.NewReader(body)); err == nil {
		page.feed, page.etag, page.lastModified, page.body = feed, response.Header.Get("ETag"), response.Header.Get("Last-Modified"), nil
	}
	return nil, page, nil
}

// webfingerActor asks the handle's server for its actor address and canonical subject.
func webfingerActor(ctx context.Context, user, host string) (string, string, error) {
	address := webfingerBase(host) + "/.well-known/webfinger?resource=" + url.QueryEscape("acct:"+user+"@"+host)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", "", err
	}
	request.Header.Set("Accept", "application/jrd+json, application/json")
	request.Header.Set("User-Agent", fediverseUserAgent())
	client := remoteReadClient(ctx)
	defer client.CloseIdleConnections()
	response, err := guardedFetch(client, false).Do(request)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", "", &documentStatusError{address: webfingerBase(host), status: response.StatusCode}
	}
	var document struct {
		Subject string
		Links   []struct{ Rel, Type, Href string } `json:"links"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 256<<10)).Decode(&document); err != nil {
		return "", "", err
	}
	for _, link := range document.Links {
		if link.Rel == "self" && (strings.Contains(link.Type, "activity+json") || strings.Contains(link.Type, "ld+json")) && validateFetchURL(link.Href) == nil {
			return link.Href, document.Subject, nil
		}
	}
	return "", "", errors.New("webfinger names no actor")
}

func actorCandidate(ctx context.Context, actorURL string) (*followCandidate, error) {
	return actorCandidateFrom(ctx, actorURL, nil)
}

func validateFollowActor(actorURL string) error {
	if actorURL == "" || validateFetchURL(actorURL) != nil {
		return errFollowNotFound
	}
	if parsed, err := url.Parse(actorURL); err == nil && strings.EqualFold(parsed.Host, siteHost()) {
		return errFollowLocal
	}
	if blocked, err := lookupBlockedActor(actorURL); err != nil {
		return err
	} else if blocked {
		return errFollowBlocked
	}
	return nil
}

// actorCandidateFrom is actorCandidate for an account whose document was
// just read from its own address (document), or is read now (nil).
func actorCandidateFrom(ctx context.Context, actorURL string, document activitypub.Object) (*followCandidate, error) {
	if err := validateFollowActor(actorURL); err != nil {
		return nil, err
	}
	var actor *model.RemoteActor
	var err error
	if document != nil {
		actor, err = storeRemoteActorDocument(actorURL, document)
	} else {
		actor, err = remoteActor(ctx, actorURL, true)
	}
	if err != nil {
		return nil, errFollowNotFound
	}
	return remoteFollowCandidate(actor), nil
}

func remoteFollowCandidate(actor *model.RemoteActor) *followCandidate {
	return &followCandidate{Kind: model.FollowKindFediverse, Target: actor.ID, Name: remoteDisplayName(actor), Emojis: actor.Emojis,
		Handle: remoteHandle(actor), URL: actor.URL, Icon: actor.Icon}
}

// remoteHandle is @user@host of a remote actor.
func remoteHandle(actor *model.RemoteActor) string {
	parsed, err := url.Parse(actor.ID)
	if err != nil || actor.PreferredUsername == "" {
		return ""
	}
	return "@" + actor.PreferredUsername + "@" + parsed.Host
}

// discoverFromPage reads an address that is not an actor: a feed, or a page
// that links to its fediverse account or its feed (rel="alternate").
func discoverFromPage(ctx context.Context, address string, followLinks bool) (*followCandidate, error) {
	feed, final, etag, lastModified, body, err := fetchFeed(ctx, address, "", "")
	if err != nil && body == nil {
		return nil, errFollowNotFound
	}
	return discoverFromFetched(ctx, &fetchedPage{original: address, feed: feed, final: final, etag: etag, lastModified: lastModified, body: body}, followLinks)
}

// discoverFromFetched is discoverFromPage for a feed or page already read.
func discoverFromFetched(ctx context.Context, page *fetchedPage, followLinks bool) (*followCandidate, error) {
	if page.feed != nil {
		return feedCandidate(page), nil
	}
	if !followLinks || page.body == nil {
		return nil, errFollowNotFound
	}
	document, err := goquery.NewDocumentFromReader(bytes.NewReader(page.body))
	if err != nil {
		return nil, errFollowNotFound
	}
	final := page.final
	base, _ := url.Parse(final)
	alternate := func(types ...string) string {
		found := ""
		document.Find(`link[rel~="alternate"][href]`).EachWithBreak(func(_ int, link *goquery.Selection) bool {
			kind := strings.ToLower(strings.TrimSpace(link.AttrOr("type", "")))
			for _, wanted := range types {
				if strings.HasPrefix(kind, wanted) {
					if href, err := base.Parse(link.AttrOr("href", "")); err == nil && validateFetchURL(href.String()) == nil {
						found = href.String()
						return false
					}
				}
			}
			return true
		})
		return found
	}
	if actor := alternate("application/activity+json"); actor != "" {
		if candidate, err := actorCandidate(ctx, actor); err == nil {
			return candidate, nil
		}
	}
	if feedURL := alternate("application/rss+xml", "application/atom+xml", "application/feed+json", "application/json"); feedURL != "" {
		if blocked, err := lookupBlockedURL(feedURL); err != nil {
			return nil, err
		} else if blocked {
			return nil, errFollowBlocked
		}
		return discoverFromPage(ctx, feedURL, false)
	}
	return nil, errFollowNotFound
}

func feedCandidate(page *fetchedPage) *followCandidate {
	// A redirect can be a temporary signed URL. Always poll the address
	// that was subscribed to, including one discovered in an HTML page.
	address, feed := page.original, page.feed
	name := strings.TrimSpace(feed.Title)
	site := publicFeedLink(feed.Link, address, page.final)
	if name == "" {
		if parsed, err := url.Parse(address); err == nil {
			name = parsed.Hostname()
		}
	}
	icon := ""
	if feed.Image != nil {
		icon = publicFeedLink(feed.Image.URL, address, page.final)
	}
	return &followCandidate{Kind: model.FollowKindFeed, Target: address, Name: truncateRunes(name, 120), URL: site, Icon: icon,
		feed: feed, feedFinal: page.final, feedETag: page.etag, feedLast: page.lastModified}
}

// fetchFeed loads a feed through the outgoing proxy. A 304 returns a nil feed
// without error only for a conditional request. A non-feed body is
// returned for the caller to look for links in.
func fetchFeed(ctx context.Context, address, etag, lastModified string) (feed *gofeed.Feed, final, newETag, newLastModified string, body []byte, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, address, "", "", nil, err
	}
	request.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/feed+json, application/xml;q=0.9, text/xml;q=0.9, text/html;q=0.8, */*;q=0.5")
	request.Header.Set("User-Agent", fediverseUserAgent())
	if etag != "" {
		request.Header.Set("If-None-Match", etag)
	}
	if lastModified != "" {
		request.Header.Set("If-Modified-Since", lastModified)
	}
	client := remoteReadClient(ctx)
	defer client.CloseIdleConnections()
	response, err := guardedFetch(client, false).Do(request)
	if err != nil {
		return nil, address, "", "", nil, err
	}
	defer response.Body.Close()
	final = response.Request.URL.String()
	if response.StatusCode == http.StatusNotModified {
		// An unconditional 304 cannot complete a failed initial import.
		if response.Request.Header.Get("If-None-Match") == "" && response.Request.Header.Get("If-Modified-Since") == "" {
			return nil, final, "", "", nil, errors.New("feed returned 304 without a validator")
		}
		return nil, final, etag, lastModified, nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, final, "", "", nil, fmt.Errorf("%s answered %d", address, response.StatusCode)
	}
	body, err = io.ReadAll(io.LimitReader(response.Body, maxFeedBytes+1))
	if err != nil {
		return nil, final, "", "", nil, err
	}
	if len(body) > maxFeedBytes {
		return nil, final, "", "", nil, errors.New("feed is too large")
	}
	start := time.Now()
	parsed, parseErr := gofeed.NewParser().Parse(bytes.NewReader(body))
	egress.RecordParsing(start, parseErr)
	if parseErr != nil {
		return nil, final, "", "", body, &feedParseError{parseErr}
	}
	// Its NUL characters (allowed in JSON Feed strings) are dropped where
	// it is stored (see model.KeepTextValid).
	return parsed, final, response.Header.Get("ETag"), response.Header.Get("Last-Modified"), nil, nil
}

// isActorDocument reports whether a fetched document is an account.
func isActorDocument(document activitypub.Object) bool { return actorTypes[document.Type()] }

type feedParseError struct{ error }

func (e *feedParseError) Unwrap() error { return e.error }
