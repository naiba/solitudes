package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/usercontent"
)

// Fediverse addresses are stable ids, independent of usernames and slugs:
// a renamed account or article keeps its followers and its threads.
func actorID(accountID string) string         { return publicBaseURL() + "/ap/users/" + accountID }
func actorKeyID(accountID string) string      { return actorID(accountID) + "#main-key" }
func instanceActorID() string                 { return publicBaseURL() + "/ap/actor" }
func articleObjectID(articleID string) string { return publicBaseURL() + "/ap/articles/" + articleID }
func commentObjectID(commentID string) string { return publicBaseURL() + "/ap/comments/" + commentID }

// An article that left the public was deleted on other servers, with its
// comments, and Mastodon keeps a tombstone for each deleted object id: a
// later Create with that id is dropped there, silently. Published again,
// the article and its comments take ids carrying its federation
// generation (model.Article.FederationGeneration). The first publication
// uses the plain object ID.
func articleObjectIDOf(article *model.Article) string {
	return withFederationGeneration(articleObjectID(article.ID), article.FederationGeneration)
}

// Independent moderation and article republication both invalidate a
// comment's previous URI. Neither counter ever moves backwards.
func publishedCommentID(cm *model.Comment, article *model.Article) string {
	generation := cm.FederationGeneration
	if article != nil {
		generation += article.FederationGeneration
	}
	return withFederationGeneration(commentObjectID(cm.ID), generation)
}
func withFederationGeneration(id string, generation int) string {
	if generation == 0 {
		return id
	}
	return id + "/g" + strconv.Itoa(generation)
}

// splitObjectGeneration reads what follows /ap/articles/ or /ap/comments/:
// an id, or an id and its generation ("id/g2").
func splitObjectGeneration(rest string) (id string, generation int, ok bool) {
	id, suffix, found := strings.Cut(rest, "/")
	if !found {
		return id, 0, true
	}
	generation, ok = parseFederationGeneration(suffix)
	return id, generation, ok
}

// parseFederationGeneration reads "g2" as 2; ok is false for anything else.
func parseFederationGeneration(text string) (int, bool) {
	digits, found := strings.CutPrefix(text, "g")
	generation, err := strconv.Atoi(digits)
	if !found || err != nil || generation < 1 || strconv.Itoa(generation) != digits {
		return 0, false
	}
	return generation, true
}
func sharedInboxURL() string { return publicBaseURL() + "/inbox" }

// maxActivityBytes bounds a received activity and a fetched document.
const maxActivityBytes = 1 << 20

// maxRemoteCommentRunes bounds the text kept from a remote reply.
const maxRemoteCommentRunes = 5000

// newFediverseClient builds the HTTP client for remote servers. Tests swap it
// for one that reaches local test servers; production refuses private addresses.
var newFediverseClient = sharedFediverseClient

// Keep the proxy-aware transport across WebFinger, actor and feed reads.
// Individual callers can close their client without draining the shared
// pool. proxyTransport rotates it whenever proxy settings change.
var remotePool = publicFetchClient()

func sharedFediverseClient() *http.Client {
	c := *remotePool
	c.Transport = requestTransport(remotePool.Transport.RoundTrip)
	return &c
}

// A 15-second client deadline used to cut short the feed worker's
// 30-second budget. Keep the default for calls without a bounded context.
func remoteReadClient(ctx context.Context) *http.Client {
	c := *newFediverseClient()
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 30*time.Second {
		c.Timeout = 0
	}
	return &c
}

// A reader actor can sign public replies, consent to quotes and vote. It never
// grants publishing, follow, messaging or timeline permissions.
func hasActorIdentity(a *model.Account) bool {
	return accountFederates(a) || a != nil && a.Role == model.RoleUser && a.ReaderIdentity && a.EmailVerifiedAt != nil && a.DisabledAt == nil && derefOrEmpty(a.Username) != ""
}

func hasFederatedIdentity(a *model.Account) bool { return activityPubEnabled() && hasActorIdentity(a) }

func isReaderActor(a *model.Account) bool {
	return hasFederatedIdentity(a) && a.Role == model.RoleUser && a.FederationPausedAt == nil
}

// isFederated checks full author permissions, including the site switch.
func isFederated(account *model.Account) bool {
	return activityPubEnabled() && accountFederates(account)
}

// accountFederates is isFederated without the site's switch.
func accountFederates(account *model.Account) bool {
	return account != nil && account.Username != nil && *account.Username != "" && account.DisabledAt == nil && account.Role.CanPublish()
}

// isSuspendedActor reports whether an account is a paused actor: an author
// who federated and may not publish any more. Its actor is still served,
// marked suspended, so other servers hide it instead of forgetting it.
func isSuspendedActor(account *model.Account) bool {
	return activityPubEnabled() && accountSuspended(account)
}

func accountSuspended(account *model.Account) bool {
	return account != nil && account.FederationPausedAt != nil && account.Username != nil && *account.Username != "" && !hasActorIdentity(account)
}

// mayWithdraw reports whether what an account published may need taking
// back from other servers: it federates or is paused, whether or not the
// site's ActivityPub switch is on. A withdrawal made while the switch was
// off was skipped, and a Create still queued (waiting for a retry, or
// retried by an administrator) sent what was taken down once it was back
// on. Queued, the Delete goes out when the switch is on again.
func mayWithdraw(account *model.Account) bool {
	// Loss of permission while federation is off precedes pause reconciliation.
	return account != nil && derefOrEmpty(account.Username) != ""
}

// wantsActivityJSON reports whether a request asks for an ActivityPub
// document rather than the HTML page at the same address.
func wantsActivityJSON(httpRequest *http.Request) bool {
	if !activityPubEnabled() {
		return false
	}
	accept := httpRequest.Header.Get("Accept")
	return strings.Contains(accept, activitypub.ContentType) || strings.Contains(accept, "application/ld+json")
}

func writeActivityJSON(writer http.ResponseWriter, status int, document any) error {
	body, err := json.Marshal(document)
	if err != nil {
		return err
	}
	writer.Header().Set("Content-Type", activitypub.ContentType+"; charset=utf-8")
	writer.Header().Set("Vary", "Accept")
	writer.WriteHeader(status)
	_, err = writer.Write(body)
	return err
}

// actorKey returns the key pair of an actor, creating it on first use. Two
// concurrent first uses keep whichever key was stored first.
func actorKey(accountID string) (model.ActorKey, error) {
	var key model.ActorKey
	err := solitudes.System.DB.Take(&key, "account_id = ?", accountID).Error
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return key, err
	}
	publicPEM, privatePEM, err := activitypub.GenerateKey()
	if err != nil {
		return key, err
	}
	key = model.ActorKey{AccountID: accountID, PublicKeyPEM: publicPEM, PrivateKeyPEM: privatePEM}
	if err := solitudes.System.DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&key).Error; err != nil {
		return key, err
	}
	return key, solitudes.System.DB.Take(&key, "account_id = ?", accountID).Error
}

type documentStatusError struct {
	address string
	status  int
}

func (e *documentStatusError) Error() string {
	return fmt.Sprintf("%s answered %d", e.address, e.status)
}

func transientStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 && status < 600
}

// A third-party outage can interrupt an Announce without implicating
// this site's proxy. Keep policy failures and invalid documents terminal.
func retryDocumentFetch(err error) bool {
	var response *documentStatusError
	var network *net.OpError
	var timeout net.Error
	var request *url.Error
	if errors.As(err, &response) {
		return transientStatus(response.status)
	}
	// An EOF before headers is a lost connection. An incomplete JSON
	// document alone is not evidence that the network failed.
	return egress.IsLocal(err) || errors.As(err, &network) ||
		errors.As(err, &timeout) && timeout.Timeout() ||
		errors.As(err, &request) && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF))
}

// signedFetch reads a remote ActivityPub document, signed by the instance
// actor so servers with authorized fetch answer it.
func signedFetch(ctx context.Context, rawURL string) (activitypub.Object, int, error) {
	if err := validateFetchURL(rawURL); err != nil {
		return nil, 0, err
	}
	// Reading or using this site's own key fails on this site's side.
	// Returned bare, the inbox answered a sender it could not look up 401,
	// and the discussion fetcher gave its request up.
	key, err := actorKey("")
	if err != nil {
		return nil, 0, &egress.LocalError{Err: err}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Accept", activitypub.ContentType+", application/ld+json; profile=\"https://www.w3.org/ns/activitystreams\"")
	request.Header.Set("User-Agent", fediverseUserAgent())
	client := remoteReadClient(ctx)
	defer client.CloseIdleConnections()
	response, err := signedDocument(client, request, key.PrivateKeyPEM, false)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	// A document is the word of the host that served it. Through an open
	// redirect on another host, a document claiming that host's address
	// was taken as its own, and every check of an object's host trusted
	// it. Mastodon refuses such redirects too.
	// Nor does its status speak for the address asked: another host's 404
	// or 410, passed on, let an unsigned Delete erase a live account
	// (remoteActorGone) and removed followed posts (fetchThread).
	if !sameHost(response.Request.URL.String(), rawURL) {
		return nil, 0, fmt.Errorf("%s redirected to another host", rawURL)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, response.StatusCode, &documentStatusError{rawURL, response.StatusCode}
	}
	var object activitypub.Object
	start := time.Now()
	err = json.NewDecoder(io.LimitReader(response.Body, maxActivityBytes)).Decode(&object)
	egress.RecordParsing(start, err)
	if err != nil {
		return nil, response.StatusCode, err
	}
	return object, response.StatusCode, nil
}

func fediverseUserAgent() string {
	return "Solitudes/" + solitudes.BuildVersion + " (+" + publicBaseURL() + "/)"
}

// Recheck inbox ownership on every use. Treat untrusted
// routing information as a cache miss, even during the normal cache TTL.
func trustedInboxes(actor *model.RemoteActor) bool {
	return sameHost(actor.ID, actor.Inbox) && validateFetchURL(actor.Inbox) == nil && (actor.SharedInbox == "" || sameHost(actor.ID, actor.SharedInbox) && validateFetchURL(actor.SharedInbox) == nil)
}

// remoteActor returns a cached remote actor, fetching it when it is unknown,
// older than a day, or when refresh is set (a signature failed: the key may
// have rotated).
func remoteActor(ctx context.Context, id string, refresh bool) (*model.RemoteActor, error) {
	var actor model.RemoteActor
	err := solitudes.System.DB.Take(&actor, "id = ?", id).Error
	if err == nil && !refresh && trustedInboxes(&actor) && time.Since(actor.FetchedAt) < 24*time.Hour {
		return &actor, nil
	}
	// A cached actor that could not be read is this site's failure (see
	// outgoingDatabaseFailure): the inbox asks the sender to try again.
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, outgoingDatabaseFailure(err)
	}
	document, _, err := signedFetch(ctx, id)
	if err != nil {
		return nil, err
	}
	return storeRemoteActorDocument(id, document)
}

// storeRemoteActorDocument keeps the account document read from id, which
// must describe the account at that address.
func storeRemoteActorDocument(id string, document activitypub.Object) (*model.RemoteActor, error) {
	if document.String("id") != id {
		return nil, fmt.Errorf("actor document %q does not describe %q", document.String("id"), id)
	}
	key := document.Embedded("publicKey")
	actor := model.RemoteActor{Emojis: emojiTags(document), ID: id, Inbox: document.String("inbox"), PreferredUsername: document.String("preferredUsername"),
		Name: document.String("name"), URL: activitypub.ID(document["url"]), FetchedAt: time.Now()}
	if key != nil && activitypub.ID(key["owner"]) == id {
		actor.KeyID, actor.PublicKeyPEM = key.String("id"), key.String("publicKeyPem")
	}
	if followers := activitypub.ID(document["followers"]); validateFetchURL(followers) == nil {
		actor.Followers = followers
	}
	if following := activitypub.ID(document["following"]); validateFetchURL(following) == nil {
		actor.Following = following
	}
	if endpoints := document.Embedded("endpoints"); endpoints != nil {
		actor.SharedInbox = endpoints.String("sharedInbox")
	}
	if icon := document.Embedded("icon"); icon != nil {
		actor.Icon = webURLOrEmpty(activitypub.ID(icon["url"]))
	}
	actor.URL = webURLOrEmpty(actor.URL)
	if actor.URL == "" {
		actor.URL = id
	}
	// An actor cannot delegate a signed delivery to an unrelated host.
	if validateFetchURL(actor.Inbox) != nil || !sameHost(id, actor.Inbox) {
		return nil, errors.New("actor has no usable inbox")
	}
	if actor.SharedInbox != "" && (validateFetchURL(actor.SharedInbox) != nil || !sameHost(id, actor.SharedInbox)) {
		actor.SharedInbox = ""
	}
	// Not kept for this site's failure, the actor is asked for again
	// (see outgoingDatabaseFailure); what the database refuses as data
	// stays the document's fault.
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// A document fetched before self-deletion may still be useful for
		// verifying the request, but must not repopulate the actor cache.
		if gone, err := deletedActor(tx, id); err != nil || gone {
			return err
		}
		var previous model.RemoteActor
		if err := tx.Clauses(lockForUpdate).Select("id,inbox,shared_inbox").Where("id=?", id).Find(&previous).Error; err != nil {
			return err
		}
		if err := tx.Save(&actor).Error; err != nil {
			return err
		}
		// The sources page reads its own snapshot. Refresh display fields
		// without modifying acceptance or the outstanding Follow activity.
		if err := tx.Model(&model.FollowedSource{}).Where("kind=? AND target=?", model.FollowKindFediverse, id).Updates(map[string]any{"emojis": actor.Emojis, "name": remoteDisplayName(&actor), "handle": remoteHandle(&actor), "url": actor.URL, "icon": actor.Icon}).Error; err != nil {
			return err
		}
		// Fanout and Reject use the follower snapshot. Clear a removed
		// shared inbox in the same commit as the validated actor refresh.
		return refreshDeliveryInboxes(tx, previous, actor)
	}); err != nil {
		return nil, outgoingDatabaseFailure(err)
	}
	return &actor, nil
}

// webURLOrEmpty keeps only absolute http(s) URLs from remote documents.
func webURLOrEmpty(raw string) string {
	if validateFetchURL(raw) != nil {
		return ""
	}
	return raw
}

// remoteDisplayName names a remote author as the fediverse does:
// display name, falling back to @user@host.
func remoteDisplayName(actor *model.RemoteActor) string {
	if name := strings.TrimSpace(actor.Name); name != "" {
		return truncateRunes(name, 64)
	}
	host := ""
	if parsed, err := url.Parse(actor.ID); err == nil {
		host = parsed.Host
	}
	return truncateRunes("@"+actor.PreferredUsername+"@"+host, 64)
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

// fediverseHandle is the @username@domain of a local account.
func fediverseHandle(account *model.Account) string {
	if account == nil || account.Username == nil {
		return ""
	}
	return "@" + *account.Username + "@" + siteHost()
}

func siteHost() string {
	parsed, err := url.Parse(publicBaseURL())
	if err != nil {
		return ""
	}
	return parsed.Host
}

func avatarPNG(seed string) string {
	return "https://api.dicebear.com/9.x/lorelei/png?seed=" + url.QueryEscape(seed)
}

func profileURL(account *model.Account) string {
	return publicBaseURL() + profilePath(account)
}

// actorDocument describes a local account as an ActivityPub Person.
func actorDocument(account *model.Account) (map[string]any, error) {
	key, err := actorKey(account.ID)
	if err != nil {
		return nil, err
	}
	id := actorID(account.ID)
	if isSuspendedActor(account) {
		return suspendedActorDocument(account, key), nil
	}
	document := map[string]any{
		"@context":          []any{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
		"id":                id,
		"type":              "Person",
		"preferredUsername": *account.Username,
		"name":              account.Nickname,
		"summary":           usercontent.FediverseIntroductionHTML(account.Bio),
		"url":               profileURL(account),
		"inbox":             id + "/inbox",
		"outbox":            id + "/outbox",
		"followers":         id + "/followers",
		// Mastodon-compatible servers read the featured (pinned) collection
		// of every actor; GoToSocial logged an error for the missing link.
		"featured":                  id + "/featured",
		"following":                 id + "/following",
		"endpoints":                 map[string]any{"sharedInbox": sharedInboxURL()},
		"manuallyApprovesFollowers": account.ApproveFollowers,
		"discoverable":              true,
		"attributionDomains":        []string{siteHost()},
		"published":                 account.CreatedAt.UTC().Format(time.RFC3339),
		"icon":                      map[string]any{"type": "Image", "mediaType": "image/png", "url": avatarPNG(account.ID)},
		"publicKey":                 map[string]any{"id": actorKeyID(account.ID), "owner": id, "publicKeyPem": key.PublicKeyPEM},
	}
	if !account.Role.CanPublish() {
		// Provisioning readers must not republish bios or linked profiles.
		document["summary"], document["discoverable"], document["manuallyApprovesFollowers"] = "", false, true
		delete(document, "attributionDomains")
		return document, nil
	}
	document["@context"] = []any{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1", recommendationTerms()}
	document["featuredTags"] = id + "/featuredTags"
	document["featuredCollections"] = id + "/featuredCollections"
	if len(account.Aliases) > 0 {
		document["alsoKnownAs"] = account.Aliases
	}
	if account.MovedTo != "" {
		document["movedTo"] = account.MovedTo
	}
	var attachments []any
	for _, link := range profileLinks(account.Links) {
		attachments = append(attachments, map[string]any{"type": "PropertyValue", "name": "Link",
			"value": "<a href=\"" + html.EscapeString(link) + "\" rel=\"me nofollow noopener\" target=\"_blank\">" + html.EscapeString(link) + "</a>"})
	}
	if attachments != nil {
		document["attachment"] = attachments
	}
	return document, nil
}

// suspendedActorDocument describes a paused actor the way Mastodon
// describes a suspended account: its addresses and key only, with
// "suspended" set. Mastodon hides such an account and shows it again when an
// update arrives without the flag.
func suspendedActorDocument(account *model.Account, key model.ActorKey) map[string]any {
	id := actorID(account.ID)
	return map[string]any{
		"@context": []any{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1",
			map[string]any{"toot": "http://joinmastodon.org/ns#", "suspended": "toot:suspended"}},
		"id": id, "type": "Person", "preferredUsername": *account.Username, "name": *account.Username,
		"url": profileURL(account), "inbox": id + "/inbox", "outbox": id + "/outbox", "followers": id + "/followers",
		"following": id + "/following", "featured": id + "/featured", "endpoints": map[string]any{"sharedInbox": sharedInboxURL()},
		"manuallyApprovesFollowers": true, "discoverable": false, "suspended": true,
		"published": account.CreatedAt.UTC().Format(time.RFC3339),
		"publicKey": map[string]any{"id": actorKeyID(account.ID), "owner": id, "publicKeyPem": key.PublicKeyPEM},
	}
}

// profileLinks returns the owner's http(s) links, one per line.
func profileLinks(raw string) []string {
	var links []string
	for _, line := range strings.Split(raw, "\n") {
		if link := strings.TrimSpace(line); validateFetchURL(link) == nil {
			links = append(links, link)
		}
	}
	return links
}

// actorAccountByID returns an active or paused actor.
func actorAccountByID(id string) (*model.Account, error) {
	// An id that is no uuid names nobody: asked of the database, it failed
	// (22P02), which callers take for a failed lookup to retry.
	if _, err := uuid.Parse(id); err != nil {
		return nil, gorm.ErrRecordNotFound
	}
	var account model.Account
	if err := solitudes.System.DB.Take(&account, "id = ?", id).Error; err != nil {
		return nil, err
	}
	if !hasFederatedIdentity(&account) && !isSuspendedActor(&account) {
		return nil, gorm.ErrRecordNotFound
	}
	return &account, nil
}

func federatedAccountByID(id string) (*model.Account, error) {
	var account model.Account
	if err := solitudes.System.DB.Take(&account, "id = ?", id).Error; err != nil {
		return nil, err
	}
	if !isFederated(&account) {
		return nil, gorm.ErrRecordNotFound
	}
	return &account, nil
}

func fediverseActor(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := actorAccountByID(routeParam(httpRequest, "id"))
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		writer.Header().Set("Retry-After", "60")
		return writeStatus(writer, http.StatusServiceUnavailable)
	}
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	if !wantsActivityJSON(httpRequest) {
		return redirectResponse(writer, httpRequest, profilePath(account), http.StatusFound)
	}
	document, err := actorDocument(account)
	if err != nil {
		return err
	}
	return writeActivityJSON(writer, http.StatusOK, document)
}

// instanceActor signs fetches for the whole site. Servers require the key
// owner to be a dereferenceable actor.
func instanceActor(writer http.ResponseWriter, httpRequest *http.Request) error {
	key, err := actorKey("")
	if err != nil {
		return err
	}
	id := instanceActorID()
	return writeActivityJSON(writer, http.StatusOK, map[string]any{
		"@context":                  []any{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
		"id":                        id,
		"type":                      "Application",
		"preferredUsername":         siteHost(),
		"name":                      solitudes.System.Config().Site.SpaceName,
		"url":                       publicBaseURL() + "/",
		"inbox":                     sharedInboxURL(),
		"outbox":                    id + "/outbox",
		"featured":                  id + "/featured",
		"manuallyApprovesFollowers": true,
		"publicKey":                 map[string]any{"id": id + "#main-key", "owner": id, "publicKeyPem": key.PublicKeyPEM},
	})
}

// Count actors, not delivery inboxes. Several followers can share one inbox.
func fediverseFollowerCount(ctx context.Context, accountID string) (int64, error) {
	var count int64
	err := acceptedFollowers(solitudes.System.DB.WithContext(ctx), accountID).Count(&count).Error
	return count, err
}

// The outbox lists public activities. Authors can hide the members of
// both relationship collections while keeping their counts public.
func fediverseCollection(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := actorAccountByID(routeParam(httpRequest, "id"))
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		writer.Header().Set("Retry-After", "60")
		return writeStatus(writer, http.StatusServiceUnavailable)
	}
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	kind := routeParam(httpRequest, "collection")
	writer.Header().Set("Cache-Control", "no-store")
	switch kind {
	case "followers", "following":
		return relationshipCollection(writer, httpRequest, account, kind)
	case "outbox":
		return publicOutbox(writer, httpRequest, account)
	case "featured":
		return featuredPosts(writer, httpRequest, account)
	case "featuredTags", "featuredCollections", "recommendations":
		return recommendations(writer, httpRequest, account, kind)
	default:
		return writeStatus(writer, 404)
	}
}

// webfinger resolves acct:username@host (and the actor or profile URL) to
// the actor, which is how Mastodon finds an account typed into its search.
func webfinger(writer http.ResponseWriter, httpRequest *http.Request) error {
	resource := strings.TrimSpace(queryValue(httpRequest, "resource"))
	var account model.Account
	db := solitudes.System.DB
	var err error
	switch {
	case strings.HasPrefix(resource, "acct:"):
		user, host, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(resource, "acct:"), "@"), "@")
		if !strings.EqualFold(host, siteHost()) {
			return writeStatus(writer, http.StatusNotFound)
		}
		// The instance actor signs our fetches; GoToSocial webfingers it by
		// its preferredUsername (the host) before trusting the signature, and
		// a 404 here made it answer every signed fetch with 401.
		if strings.EqualFold(user, siteHost()) {
			return writeInstanceWebfinger(writer)
		}
		err = accountByHandle(db, &account, user)
	case resource == instanceActorID():
		return writeInstanceWebfinger(writer)
	case strings.HasPrefix(resource, actorID("")):
		err = db.Take(&account, "id = ?", strings.TrimPrefix(resource, actorID(""))).Error
	case strings.HasPrefix(resource, publicBaseURL()+"/users/"):
		err = db.Take(&account, "id = ?", strings.TrimPrefix(resource, publicBaseURL()+"/users/")).Error
	case strings.HasPrefix(resource, publicBaseURL()+"/@"):
		err = accountByHandle(db, &account, strings.TrimPrefix(resource, publicBaseURL()+"/@"))
	default:
		return writeStatus(writer, http.StatusBadRequest)
	}
	if err != nil || (!hasFederatedIdentity(&account) && !isSuspendedActor(&account)) {
		return writeStatus(writer, http.StatusNotFound)
	}
	body, err := json.Marshal(map[string]any{
		"subject": "acct:" + *account.Username + "@" + siteHost(),
		"aliases": []string{actorID(account.ID), profileURL(&account)},
		"links": []any{
			map[string]any{"rel": "self", "type": activitypub.ContentType, "href": actorID(account.ID)},
			map[string]any{"rel": "http://webfinger.net/rel/profile-page", "type": "text/html", "href": profileURL(&account)},
			map[string]any{"rel": "http://ostatus.org/schema/1.0/subscribe", "template": publicBaseURL() + "/authorize_interaction?uri={uri}"},
		},
	})
	if err != nil {
		return err
	}
	writer.Header().Set("Content-Type", "application/jrd+json; charset=utf-8")
	writer.Header().Set("Access-Control-Allow-Origin", "*")
	_, err = writer.Write(body)
	return err
}

func nodeinfoDiscovery(writer http.ResponseWriter, httpRequest *http.Request) error {
	return writeJSON(writer, http.StatusOK, map[string]any{"links": []any{map[string]any{
		"rel": "http://nodeinfo.diaspora.software/ns/schema/2.1", "href": publicBaseURL() + "/nodeinfo/2.1"}}})
}

func nodeinfo(writer http.ResponseWriter, httpRequest *http.Request) error {
	var users, posts int64
	if err := solitudes.System.DB.Model(&model.Account{}).Where("username IS NOT NULL AND disabled_at IS NULL").Count(&users).Error; err != nil {
		return err
	}
	if err := solitudes.System.DB.Model(&model.Article{}).Where("visibility = ?", model.VisibilityPublic).Count(&posts).Error; err != nil {
		return err
	}
	return writeJSON(writer, http.StatusOK, map[string]any{
		"version":           "2.1",
		"software":          map[string]any{"name": "solitudes", "version": solitudes.BuildVersion, "repository": "https://github.com/naiba/solitudes"},
		"protocols":         []string{"activitypub"},
		"services":          map[string]any{"inbound": []string{}, "outbound": []string{}},
		"openRegistrations": false,
		"usage":             map[string]any{"users": map[string]any{"total": users}, "localPosts": posts},
		"metadata":          map[string]any{"nodeName": solitudes.System.Config().Site.SpaceName},
	})
}

// publicFederatedArticle loads an article that may be shown to the
// fediverse: public, by a federated author. Pages and restricted articles
// never leave the site.
func publicFederatedArticle(articleID string) (*model.Article, error) {
	// Malformed remote ids are misses, not PostgreSQL errors.
	if _, err := uuid.Parse(articleID); err != nil {
		return nil, gorm.ErrRecordNotFound
	}
	var article model.Article
	if err := solitudes.System.DB.Preload("Author").Take(&article, "id = ?", articleID).Error; err != nil {
		return nil, err
	}
	// A page (another template) is not federated either: checked for
	// visibility only, /ap/articles/{page id} served pages, and replies
	// and likes of them were taken.
	if !article.Public() || article.TemplateID != solitudes.ArticleTemplateID || !isFederated(&article.Author) {
		return nil, gorm.ErrRecordNotFound
	}
	// A block added after publication must also remove the address from
	// public fetches and the copies sent to other recipients on retry.
	if len(article.FederationMentions) > 0 {
		blocks, err := loadFediverseBlockList()
		if err != nil {
			return nil, err
		}
		filterArticleMentions(&article, blocks)
	}
	return &article, nil
}

func filterArticleMentions(article *model.Article, blocks *fediverseBlockList) {
	for handle, id := range article.FederationMentions {
		_, host, _ := strings.Cut(strings.TrimPrefix(handle, "@"), "@")
		if blocks.actor(id) || blocks.url("https://"+host) {
			delete(article.FederationMentions, handle)
		}
	}
}

// federatesAsArticle reports whether an article is shown to the fediverse
// (its author permitting): public, and an article rather than a page. Only
// its visibility was checked when it changed: an article turned into a
// page stayed on other servers (no Delete went out), and comments on a
// public page went out as Notes answering an address that answered 404.
func federatesAsArticle(article *model.Article) bool {
	return article.Public() && article.TemplateID == solitudes.ArticleTemplateID
}

// Receivers render these documents on their own origins. Resolve against
// the public article page before extracting any short-post attachments.
func articleReference(article *model.Article) func(string) string {
	base, _ := url.Parse(publicBaseURL() + articlePathOf(article))
	return func(ref string) string { return resolveAgainst(base, ref) }
}
func federatedArticleHTML(article *model.Article, content string) string {
	return model.ResolveHTMLLinks(articleMarkdown(article.GetIndexID(), content), articleReference(article), "", "")
}

// articleObject describes an article as an ActivityStreams Article. The
// content is the anonymous reader's view, like every machine representation.
func articleObject(article *model.Article) map[string]any {
	obj := articleBodyObject(article)
	if len(article.FederationMentions) > 0 {
		linkArticleMentions(obj, func(handle string) string { return article.FederationMentions[handle] })
	}
	return obj
}

func articleBodyObject(article *model.Article) map[string]any {
	content := article.ContentFor(nil, accessNotice)
	if article.IsShortPost() {
		obj := shortPostObject(article, content)
		addQuote(obj, article.OutgoingQuote)
		articleQuotePolicy(obj, article.Author)
		addEmojiTags(obj)
		return obj
	}
	author := actorID(*article.AuthorID)
	rendered := federatedArticleHTML(article, content)
	object := map[string]any{
		"id": articleObjectIDOf(article), "replies": articleObjectIDOf(article) + "/replies",
		"type":         "Article",
		"attributedTo": author,
		"name":         article.Title,
		"summary":      html.EscapeString(mdExcerpt(content, 300)),
		"content":      rendered,
		"mediaType":    "text/html",
		"url":          publicBaseURL() + articleVersionPath(article),
		"published":    article.CreatedAt.UTC().Format(time.RFC3339),
		"to":           []string{activitypub.PublicAudience},
		"cc":           []string{author + "/followers"},
	}
	// A fetch must carry the same revision as an Update, even in the first second.
	if article.UpdatedAt.After(article.CreatedAt) {
		object["updated"] = article.UpdatedAt.UTC().Format(activityEditTime)
	}
	articleQuotePolicy(object, article.Author)
	if tags := articleHashtags(article); tags != nil {
		object["tag"] = tags
	}
	addEmojiTags(object)
	// Use the anonymous HTML whose image URLs were already resolved above.
	if image := webURLOrEmpty(firstRenderedImage(rendered)); image != "" {
		object["image"] = map[string]any{"type": "Image", "url": image}
	}
	return object
}

// articlePathOf is the page of an article on this site.
func articlePathOf(article *model.Article) string { return siteurl.ArticlePath(article.Slug) }

func articleVersionPath(article *model.Article) string {
	return siteurl.ArticleVersionPath(article.Slug, article.Version)
}

func federatedCommentPath(article *model.Article, comment *model.Comment) string {
	return siteurl.ArticleVersionPath(article.Slug, comment.Version) + "#comment-" + comment.ID
}

// Public links identify a comment independently of its current discussion page.
func publishedArticleCommentPath(article *model.Article, id string) string {
	return articlePathOf(article) + "#comment-" + id
}

func articleHashtags(article *model.Article) []any {
	var tags []any
	for _, tag := range article.Tags {

		tags = append(tags, map[string]any{"type": "Hashtag", "name": "#" + strings.ReplaceAll(tag, " ", ""),
			"href": publicBaseURL() + "/tags/" + url.PathEscape(tag) + "/"})
	}
	return tags
}

func absoluteSiteURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	base, _ := url.Parse(publicBaseURL() + "/")
	return webURLOrEmpty(base.ResolveReference(parsed).String())
}

func fediverseArticle(writer http.ResponseWriter, httpRequest *http.Request) error {
	return servePublicArticle(writer, httpRequest, false)
}

func fediverseArticleCreate(writer http.ResponseWriter, httpRequest *http.Request) error {
	writer.Header().Set("Cache-Control", "no-store")
	return servePublicArticle(writer, httpRequest, true)
}

func servePublicArticle(writer http.ResponseWriter, httpRequest *http.Request, create bool) error {
	article, err := publicFederatedArticle(routeParam(httpRequest, "id"))
	// Remote readers may interpret a 404 as a withdrawal.
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		writer.Header().Set("Retry-After", "60")
		return writeStatus(writer, http.StatusServiceUnavailable)
	}
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	if status := generationStatus(routeParam(httpRequest, "generation"), article); status != http.StatusOK {
		return writeStatus(writer, status)
	}
	obj := articleObject(article)
	if err := addInteractionTotals(solitudes.System.DB.WithContext(httpRequest.Context()), map[string]map[string]any{article.ID: obj}); err != nil {
		return outboxUnavailable(writer)
	}
	if create {
		return writeActivityJSON(writer, http.StatusOK, withQuoteContext(articleCreateActivity(obj)))
	}
	if !wantsActivityJSON(httpRequest) {
		return redirectResponse(writer, httpRequest, siteurl.ArticlePath(article.Slug), http.StatusFound)
	}
	return writeActivityJSON(writer, http.StatusOK, withQuoteContext(obj))
}

// generationStatus answers a fetch of an object id: the current id is
// served (200); an id of an earlier generation was deleted (410), as Gone
// tells servers to forget it; an unknown one does not exist (404).
func generationStatus(text string, article *model.Article, comments ...*model.Comment) int {
	current := 0
	if article != nil {
		current = article.FederationGeneration
	}
	if len(comments) > 0 {
		current += comments[0].FederationGeneration
	}
	requested := 0
	if text != "" {
		generation, ok := parseFederationGeneration(text)
		if !ok {
			return http.StatusNotFound
		}
		requested = generation
	}
	switch {
	case requested == current:
		return http.StatusOK
	case requested < current:
		return http.StatusGone
	}
	return http.StatusNotFound
}

func withContext(object map[string]any) map[string]any {
	object["@context"] = "https://www.w3.org/ns/activitystreams"
	if object["tag"] != nil {
		object["@context"] = quoteContext
	}
	return object
}

// federatedComment loads a comment written on this site by a federated
// account on a public article: only those are fediverse posts. withdrawing
// takes a paused account's comments too (see federatedCommentArticle).
func federatedComment(commentID string, withdrawing bool) (*model.Comment, *model.Article, error) {
	if _, err := uuid.Parse(commentID); err != nil {
		return nil, nil, gorm.ErrRecordNotFound
	}
	var comment model.Comment
	if err := solitudes.System.DB.Preload("Account").Take(&comment, "id = ? AND source = '' AND is_spam = false", commentID).Error; err != nil {
		return nil, nil, err
	}
	article, err := federatedCommentArticle(&comment, nil, withdrawing)
	if err != nil {
		return nil, nil, err
	}
	return &comment, article, nil
}

// A public Note is reachable only through visible ancestors, just like
// the comment page. Check this for GET, queued delivery and republication.
func visibleCommentAncestors(db *gorm.DB, cm *model.Comment) (bool, error) {
	if cm.RemotePostID != nil && !cm.Private {
		if visible, err := postBranchVisible(db, *cm.RemotePostID); err != nil || !visible {
			return visible, err
		}
	}
	if cm.ReplyTo == nil {
		return true, nil
	}
	var visible bool
	// An article reply must reach a visible root on that same article. A
	// followed-post conversation or private message has no such constraint.
	err := db.Raw(`WITH RECURSIVE parents AS (
 SELECT id,reply_to,is_spam,held_while_closed,private,article_id,remote_post_id,direct_to,private_to FROM comments WHERE id=?
 UNION SELECT p.id,p.reply_to,p.is_spam,p.held_while_closed,p.private,p.article_id,p.remote_post_id,p.direct_to,p.private_to
 FROM comments p JOIN parents a ON p.id=a.reply_to
 ) SELECT coalesce(bool_and(NOT is_spam AND NOT held_while_closed AND (NOT private OR ?)
 AND (? OR (article_id IS NOT DISTINCT FROM ? AND remote_post_id IS NULL AND direct_to='' AND private_to='')))
 AND bool_or(reply_to IS NULL),false) FROM parents`, *cm.ReplyTo, cm.Private, cm.ArticleID == nil, cm.ArticleID).Row().Scan(&visible)
	return visible, err
}

// federatedCommentArticle decides whether a comment, saved or about to be
// (see saveAndSend), is a fediverse post: gorm.ErrRecordNotFound when it
// is not. It returns the article the comment is on, nil for a reply to a
// followed post or a private message. article, when given, is the
// comment's article as it is being saved; its author is read if missing.
//
// withdrawing (a Delete) takes the comments of a paused account too: they
// stay on other servers while it is paused, and a comment deleted then
// was never withdrawn there (Mastodon takes a Delete from a suspended
// account).
func federatedCommentArticle(comment *model.Comment, article *model.Article, withdrawing bool) (*model.Article, error) {
	if !withdrawing {
		if visible, err := visibleCommentAncestors(solitudes.System.DB, comment); err != nil {
			return nil, err
		} else if !visible {
			return nil, gorm.ErrRecordNotFound
		}
	}
	return commentPublication(comment, article, withdrawing)
}

// A subtree being restored has already checked visibility above its root.
func commentPublication(comment *model.Comment, article *model.Article, withdrawing bool) (*model.Article, error) {
	if !withdrawing && !activityPubEnabled() {
		return nil, gorm.ErrRecordNotFound
	}
	return eligibleCommentPublication(comment, article, withdrawing)
}

// A pause prevents new publications. Outstanding Notes still need their
// parent and audience updated before the delivery worker resumes.
func eligibleCommentPublication(comment *model.Comment, article *model.Article, withdrawing bool) (*model.Article, error) {
	if comment.LocalOnly || comment.Source != "" || comment.IsSpam || comment.HeldWhileClosed || !(commentPublisher(comment) || withdrawing && mayWithdraw(comment.Account)) {
		return nil, gorm.ErrRecordNotFound
	}
	// A reply to a followed post has no article: it lives on its reply page.
	// A new private message answers nothing at all.
	if comment.RemotePostID != nil || comment.DirectTo != "" {
		return nil, nil
	}
	if comment.ArticleID == nil {
		return nil, gorm.ErrRecordNotFound
	}
	if article == nil {
		article = &model.Article{}
		if err := solitudes.System.DB.Preload("Author").Take(article, "id = ?", *comment.ArticleID).Error; err != nil {
			return nil, err
		}
	} else if article.Author.ID == "" && article.AuthorID != nil {
		withAuthor := *article
		if err := solitudes.System.DB.Take(&withAuthor.Author, "id = ?", *article.AuthorID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		article = &withAuthor
	}
	// Closing comments stops new ones; the comments already written stay
	// fediverse posts.
	if !federatesAsArticle(article) || comment.ReaderReply && !withdrawing && (!accountFederates(&article.Author) || article.Author.FederationPausedAt != nil) {
		return nil, gorm.ErrRecordNotFound
	}
	return article, nil
}

func commentPublisher(c *model.Comment) bool {
	if c.LocalOnly {
		return false
	}
	if c.ReaderReply {
		return c.ArticleID != nil && !c.Private && c.DirectTo == "" && c.RemotePostID == nil && hasActorIdentity(c.Account) && c.Account.FederationPausedAt == nil
	}
	return accountFederates(c.Account)
}

// Reader replies are signed by the reader but addressed to the article's
// audience. Keep that audience even if the reader later becomes an author.
func commentAudience(c *model.Comment, a *model.Article) string {
	if c.ReaderReply && a != nil && a.AuthorID != nil {
		return *a.AuthorID
	}
	return c.Account.ID
}

// commentObject describes a local comment as a Note replying to the
// article or to the comment it answers, wherever that comment came from.
// A parent that cannot be read is an error (see parentComment).
func commentObject(comment *model.Comment, article *model.Article) (map[string]any, error) {
	if comment.DirectTo != "" {
		return directMessageObject(comment)
	}
	if article == nil {
		return conversationCommentObject(comment)
	}
	inReplyTo := articleObjectIDOf(article)
	var replyMention *fediverseMention
	cc := []string{actorID(commentAudience(comment, article)) + "/followers"}
	if accountFederates(&article.Author) {
		cc = append(cc, actorID(article.Author.ID))
	}
	if comment.ReplyTo != nil {
		parent, err := parentComment(solitudes.System.DB.Preload("Account"), *comment.ReplyTo)
		if err != nil {
			return nil, err
		}
		if parent != nil {
			switch {
			case parent.RemoteID != nil:
				inReplyTo = *parent.RemoteID
				cc = append(cc, parent.RemoteAuthorURL)
				// A remote server may accept a reply from someone it does
				// not follow and then drop it unless its user is mentioned.
				// Keep routing by actor ID even without a cached handle.
				actor, err := cachedRemoteActor(parent.RemoteAuthorURL)
				if err != nil {
					return nil, err
				}
				if actor != nil {
					replyMention = &fediverseMention{actor: parent.RemoteAuthorURL, handle: remoteHandle(actor)}
				}
			case commentPublisher(parent):
				inReplyTo = publishedCommentID(parent, article)
				cc = append(cc, actorID(parent.Account.ID))
			}
		}
	}
	object := map[string]any{
		"id": publishedCommentID(comment, article), "replies": publishedCommentID(comment, article) + "/replies",
		"type":         "Note",
		"attributedTo": actorID(comment.Account.ID),
		"inReplyTo":    inReplyTo,
		"content":      fediverseCommentContent(comment),
		"url":          publicBaseURL() + federatedCommentPath(article, comment),
		"published":    comment.CreatedAt.UTC().Format(time.RFC3339),
		"to":           []string{activitypub.PublicAudience},
		"cc":           cc,
	}
	policy := *comment.Account
	if article.DisableComment || !hasActorIdentity(&policy) {
		policy.QuotePolicy = "none"
	}
	articleQuotePolicy(object, policy)
	if replyMention != nil && replyMention.handle != "" {
		object["tag"] = []any{replyMention.tag()}
	}
	if err := linkFederatedCommentMentions(comment, article, object); err != nil {
		return nil, err
	}
	if comment.Markdown {
		object["source"] = map[string]any{"content": comment.Content, "mediaType": "text/markdown"}
	}
	addEmojiTags(object)
	return object, nil
}

func fediverseComment(writer http.ResponseWriter, httpRequest *http.Request) error {
	comment, article, err := federatedComment(routeParam(httpRequest, "id"), false)
	// Only a comment not published is 404, which servers take as final; a
	// read that failed was 404 too, and a server dropped what it asked for.
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return writeStatus(writer, http.StatusNotFound)
	}
	if err != nil {
		return err
	}
	object, err := commentObject(comment, article)
	if err != nil {
		return err
	}
	// A private reply is served only to someone it was sent to, who signs
	// the request: anyone else learns nothing, not even that it exists.
	if comment.Private {
		requester, err := signedRequesterAmong(httpRequest, object["to"].([]string))
		if err != nil {
			return err
		}
		if requester == nil || personalBlock(comment.Account, requester.ID) || !wantsActivityJSON(httpRequest) {
			return writeStatus(writer, http.StatusNotFound)
		}
	}
	// Even a tombstone discloses a private message. Authorize first.
	if status := generationStatus(routeParam(httpRequest, "generation"), article, comment); status != http.StatusOK {
		return writeStatus(writer, status)
	}
	if !wantsActivityJSON(httpRequest) {
		if article == nil {
			return redirectResponse(writer, httpRequest, replyPagePath(comment), http.StatusFound)
		}
		return redirectResponse(writer, httpRequest, federatedCommentPath(article, comment), http.StatusFound)
	}
	if comment.Private {
		writer.Header().Set("Cache-Control", "private, no-store")
	}
	if err := addCommentCollections(solitudes.System.DB.WithContext(httpRequest.Context()), comment, article, object); err != nil {
		return outboxUnavailable(writer)
	}
	return writeActivityJSON(writer, http.StatusOK, withQuoteContext(object))
}

// publishedNow reports whether a local object a queued Create or Update
// carries is published now, under that id: an article public, by an
// author who federates, of the generation the id names; a comment that
// is a fediverse post (see federatedComment). Ids of other kinds (an
// actor's own Update) are taken as published.
//
// The queue trusted every withdrawal to take back what was queued about
// its object. One that did not (made while ActivityPub was switched off,
// or a delivery an administrator retried) sent what had been made
// private or deleted, and nothing withdrew it after.
func publishedNow(objectID string) (bool, error) {
	base := publicBaseURL()
	var article *model.Article
	var generation int
	switch {
	case strings.HasPrefix(objectID, statusObjectID("")):
		_, err := statusAvailable(solitudes.System.DB, strings.TrimPrefix(objectID, statusObjectID("")))
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return err == nil, err
	case strings.HasPrefix(objectID, base+"/ap/articles/"):
		id, g, ok := splitObjectGeneration(strings.TrimPrefix(objectID, base+"/ap/articles/"))
		if _, err := uuid.Parse(id); !ok || err != nil {
			return false, nil
		}
		found, err := publicFederatedArticle(id)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		article, generation = found, g
	case strings.HasPrefix(objectID, base+"/ap/comments/"):
		id, g, ok := splitObjectGeneration(strings.TrimPrefix(objectID, base+"/ap/comments/"))
		if _, err := uuid.Parse(id); !ok || err != nil {
			return false, nil
		}
		cm, found, err := federatedComment(id, false)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return publishedCommentID(cm, found) == objectID && g >= 0, nil
	default:
		// Objects queued under an obsolete site origin cannot be checked here.
		return !strings.Contains(objectID, "/ap/articles/") && !strings.Contains(objectID, "/ap/comments/"), nil
	}
	return generationStatus(generationText(generation), article) == http.StatusOK, nil
}

// generationText is how an id names a generation ("" for the first).
func generationText(generation int) string {
	if generation == 0 {
		return ""
	}
	return "g" + strconv.Itoa(generation)
}

// Article anchors, notification links and reply pages all name a specific
// comment. A malformed or conflicting address must never target the article.
func publishedCommentAt(u *url.URL) (*model.Article, *model.Comment, error) {
	root, conversation := strings.CutPrefix(u.EscapedPath(), "/replies/")
	var id string
	switch {
	case u.RawQuery != "" || u.ForceQuery:
		key := "thread"
		if conversation {
			key = "focus"
		}
		id = u.Query().Get(key)
		if u.RawQuery != key+"="+id || u.Fragment != "" && commentFragmentID(u) != id {
			return nil, nil, nil
		}
		if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
			return nil, nil, nil
		}
	case conversation:
		id = replyPermalinkID(u)
	default:
		id = commentFragmentID(u)
	}
	if id == "" {
		return nil, nil, nil
	}
	cm, a, err := federatedComment(id, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if cm.Private || cm.PrivateTo != "" || cm.DirectTo != "" {
		return nil, nil, nil
	}
	if conversation {
		if a != nil && cm.ArticleID != nil && u.RawQuery == "" && id == cm.ID {
			return a, cm, nil
		}
		if cm.RemotePostID == nil {
			return nil, nil, nil
		}
		actual, err := conversationRootOf(cm)
		if err != nil || actual != root {
			return nil, nil, err
		}
	} else {
		if a == nil {
			return nil, nil, nil
		}
		u.RawQuery = ""
		u.Fragment = ""
		target, ok, err := webmentionTargetArticle(u.String())
		if err != nil || !ok || target.ID != a.ID {
			return nil, nil, err
		}
	}
	return a, cm, nil
}

// localObjectFor maps an object id or URL that a remote activity refers to
// onto an article or comment. Accept issued object generations, remote
// parent IDs and published article, thread and reply-page URLs. The
// thread or focus must belong to that article or conversation.
//
// Only a lookup that finds nothing says there is nothing: a failed one is
// an error. Taken for "nothing here", a database hiccup answered the
// inbox 202, and the reply or like was dropped for good.
func localObjectFor(ref string) (*model.Article, *model.Comment, error) {
	base := publicBaseURL()
	switch {
	// An answer to any generation of an article or comment answers it:
	// one sent before it left the public still arrives late.
	case strings.HasPrefix(ref, base+"/ap/articles/"):
		if id, generation, ok := splitObjectGeneration(strings.TrimPrefix(ref, base+"/ap/articles/")); ok {
			article, err := publicFederatedArticle(id)
			if err == nil {
				if generation > article.FederationGeneration {
					return nil, nil, nil
				}
				return article, nil, nil
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, nil, err
			}
		}
	case strings.HasPrefix(ref, base+"/ap/comments/"):
		if id, generation, ok := splitObjectGeneration(strings.TrimPrefix(ref, base+"/ap/comments/")); ok {
			comment, article, err := federatedComment(id, false)
			if err == nil {
				if generationStatus(generationText(generation), article, comment) == http.StatusNotFound {
					return nil, nil, nil
				}
				return article, comment, nil
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, nil, err
			}
		}
	case strings.HasPrefix(ref, base+"/"):
		u, err := url.Parse(ref)
		if err != nil {
			return nil, nil, nil
		}
		if strings.HasPrefix(u.Fragment, "comment-") || strings.HasPrefix(u.EscapedPath(), "/replies/") || u.Query().Has("thread") {
			return publishedCommentAt(u)
		}
		var remote model.Comment
		err = solitudes.System.DB.Take(&remote, "remote_id = ?", ref).Error
		if err == nil {
			break
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
		target, ok, err := webmentionTargetArticle(ref)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			article, err := publicFederatedArticle(target.ID)
			if err == nil {
				return article, nil, nil
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, nil, err
			}
		}
	}
	var remote model.Comment
	if err := solitudes.System.DB.Take(&remote, "remote_id = ? AND is_spam = false", ref).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	// A remote ID can outlive its visibility in the discussion.
	if remote.Private || remote.HeldWhileClosed {
		return nil, nil, nil
	}
	if ok, err := visibleCommentAncestors(solitudes.System.DB, &remote); err != nil || !ok {
		return nil, nil, err
	}
	if remote.ArticleID != nil {
		article, err := publicFederatedArticle(*remote.ArticleID)
		if err == nil {
			return article, &remote, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
	}
	// A reply received in a conversation on a member's reply page.
	if remote.RemotePostID != nil {
		return nil, &remote, nil
	}
	return nil, nil, nil
}

func decodeObject(body []byte) (activitypub.Object, error) {
	var object activitypub.Object
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	return object, nil
}

func writeInstanceWebfinger(writer http.ResponseWriter) error {
	body, err := json.Marshal(map[string]any{
		"subject": "acct:" + siteHost() + "@" + siteHost(),
		"aliases": []string{instanceActorID()},
		"links":   []any{map[string]any{"rel": "self", "type": activitypub.ContentType, "href": instanceActorID()}},
	})
	if err != nil {
		return err
	}
	writer.Header().Set("Content-Type", "application/jrd+json; charset=utf-8")
	writer.Header().Set("Access-Control-Allow-Origin", "*")
	_, err = writer.Write(body)
	return err
}

// instanceActorCollection answers the instance actor's outbox and featured
// collections, both empty. GoToSocial counts and reads them; the advertised
// outbox used to answer 404.
func instanceActorCollection(writer http.ResponseWriter, httpRequest *http.Request) error {
	kind := routeParam(httpRequest, "collection")
	if kind != "outbox" && kind != "featured" {
		return writeStatus(writer, http.StatusNotFound)
	}
	return writeActivityJSON(writer, http.StatusOK, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams", "id": instanceActorID() + "/" + kind,
		"type": "OrderedCollection", "totalItems": 0,
	})
}

// Moderation and deletion can finish during the external spam check. The
// parent must still belong to the same public branch at commit time.
func acceptsPublicReply(tx *gorm.DB, reply *model.Comment) (bool, error) {
	return acceptsReplyToParent(tx, reply, nil)
}

func acceptsReplyToParent(tx *gorm.DB, reply, expected *model.Comment) (bool, error) {
	if reply.ReplyTo == nil {
		return true, nil
	}
	var parent model.Comment
	err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Take(&parent, "id=? AND NOT (is_spam OR private OR held_while_closed)", *reply.ReplyTo).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A locally prepared reply embeds the parent generation in its payload.
	// Even an unchanged parent row ID can now name a different public object.
	if expected != nil && reply.RemoteID == nil && commentFingerprint(&parent) != commentFingerprint(expected) {
		return false, errChangedMeanwhile
	}
	if expected != nil && derefOrEmpty(parent.AccountID) != derefOrEmpty(expected.AccountID) {
		return false, nil
	}
	if derefOrEmpty(reply.ArticleID) != derefOrEmpty(parent.ArticleID) || derefOrEmpty(reply.RemotePostID) != derefOrEmpty(parent.RemotePostID) {
		return false, nil
	}
	return visibleCommentAncestors(tx, &parent)
}
