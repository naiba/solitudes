package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/siteurl"
)

// Fediverse addresses are stable ids, independent of usernames and slugs:
// a renamed account or article keeps its followers and its threads.
func actorID(accountID string) string         { return publicBaseURL() + "/ap/users/" + accountID }
func actorKeyID(accountID string) string      { return actorID(accountID) + "#main-key" }
func instanceActorID() string                 { return publicBaseURL() + "/ap/actor" }
func articleObjectID(articleID string) string { return publicBaseURL() + "/ap/articles/" + articleID }
func commentObjectID(commentID string) string { return publicBaseURL() + "/ap/comments/" + commentID }
func sharedInboxURL() string                  { return publicBaseURL() + "/inbox" }

// maxActivityBytes bounds a received activity and a fetched document.
const maxActivityBytes = 1 << 20

// maxRemoteCommentRunes bounds the text kept from a remote reply.
const maxRemoteCommentRunes = 5000

// newFediverseClient builds the HTTP client for remote servers. Tests swap it
// for one that reaches local test servers; production refuses private addresses.
var newFediverseClient = publicFetchClient

// isFederated reports whether an account is an ActivityPub actor. Authors
// federate once they have a username; readers also have to opt in, because
// their comments become public posts under their handle.
func isFederated(account *model.Account) bool {
	return account != nil && account.Username != nil && *account.Username != "" && account.DisabledAt == nil &&
		(account.Role.CanPublish() || account.FederationEnabled)
}

// wantsActivityJSON reports whether a request asks for an ActivityPub
// document rather than the HTML page at the same address.
func wantsActivityJSON(httpRequest *http.Request) bool {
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

// signedFetch reads a remote ActivityPub document, signed by the instance
// actor so servers with authorized fetch answer it.
func signedFetch(ctx context.Context, rawURL string) (activitypub.Object, int, error) {
	if err := validateFetchURL(rawURL); err != nil {
		return nil, 0, err
	}
	key, err := actorKey("")
	if err != nil {
		return nil, 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Accept", activitypub.ContentType+", application/ld+json; profile=\"https://www.w3.org/ns/activitystreams\"")
	request.Header.Set("User-Agent", fediverseUserAgent())
	if err := activitypub.Sign(request, nil, instanceActorID()+"#main-key", key.PrivateKeyPEM); err != nil {
		return nil, 0, err
	}
	client := newFediverseClient()
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, response.StatusCode, fmt.Errorf("%s answered %d", rawURL, response.StatusCode)
	}
	var object activitypub.Object
	if err := json.NewDecoder(io.LimitReader(response.Body, maxActivityBytes)).Decode(&object); err != nil {
		return nil, response.StatusCode, err
	}
	return object, response.StatusCode, nil
}

func fediverseUserAgent() string {
	return "Solitudes/" + solitudes.BuildVersion + " (+" + publicBaseURL() + "/)"
}

// remoteActor returns a cached remote actor, fetching it when it is unknown,
// older than a day, or when refresh is set (a signature failed: the key may
// have rotated).
func remoteActor(ctx context.Context, id string, refresh bool) (*model.RemoteActor, error) {
	var actor model.RemoteActor
	err := solitudes.System.DB.Take(&actor, "id = ?", id).Error
	if err == nil && !refresh && time.Since(actor.FetchedAt) < 24*time.Hour {
		return &actor, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	document, _, err := signedFetch(ctx, id)
	if err != nil {
		return nil, err
	}
	if document.String("id") != id {
		return nil, fmt.Errorf("actor document %q does not describe %q", document.String("id"), id)
	}
	key := document.Embedded("publicKey")
	actor = model.RemoteActor{ID: id, Inbox: document.String("inbox"), PreferredUsername: document.String("preferredUsername"),
		Name: document.String("name"), URL: activitypub.ID(document["url"]), FetchedAt: time.Now()}
	if key != nil && activitypub.ID(key["owner"]) == id {
		actor.KeyID, actor.PublicKeyPEM = key.String("id"), key.String("publicKeyPem")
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
	if validateFetchURL(actor.Inbox) != nil {
		return nil, errors.New("actor has no usable inbox")
	}
	if actor.SharedInbox != "" && validateFetchURL(actor.SharedInbox) != nil {
		actor.SharedInbox = ""
	}
	if err := solitudes.System.DB.Save(&actor).Error; err != nil {
		return nil, err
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
	return publicBaseURL() + "/users/" + account.ID
}

// actorDocument describes a local account as an ActivityPub Person.
func actorDocument(account *model.Account) (map[string]any, error) {
	key, err := actorKey(account.ID)
	if err != nil {
		return nil, err
	}
	id := actorID(account.ID)
	document := map[string]any{
		"@context":                  []any{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
		"id":                        id,
		"type":                      "Person",
		"preferredUsername":         *account.Username,
		"name":                      account.Nickname,
		"summary":                   "<p>" + html.EscapeString(account.Bio) + "</p>",
		"url":                       profileURL(account),
		"inbox":                     id + "/inbox",
		"outbox":                    id + "/outbox",
		"followers":                 id + "/followers",
		"following":                 id + "/following",
		"endpoints":                 map[string]any{"sharedInbox": sharedInboxURL()},
		"manuallyApprovesFollowers": false,
		"discoverable":              true,
		"published":                 account.CreatedAt.UTC().Format(time.RFC3339),
		"icon":                      map[string]any{"type": "Image", "mediaType": "image/png", "url": avatarPNG(account.ID)},
		"publicKey":                 map[string]any{"id": actorKeyID(account.ID), "owner": id, "publicKeyPem": key.PublicKeyPEM},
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
	account, err := federatedAccountByID(routeParam(httpRequest, "id"))
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	if !wantsActivityJSON(httpRequest) {
		return redirectResponse(writer, httpRequest, "/users/"+account.ID, http.StatusFound)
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
		"name":                      solitudes.System.Config.Site.SpaceName,
		"url":                       publicBaseURL() + "/",
		"inbox":                     sharedInboxURL(),
		"outbox":                    id + "/outbox",
		"manuallyApprovesFollowers": true,
		"publicKey":                 map[string]any{"id": id + "#main-key", "owner": id, "publicKeyPem": key.PublicKeyPEM},
	})
}

// fediverseCollection answers the outbox, followers and following of an
// actor with their totals only: the items are not needed to follow or
// interact, and listing followers would expose who follows whom.
func fediverseCollection(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := federatedAccountByID(routeParam(httpRequest, "id"))
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	kind := routeParam(httpRequest, "collection")
	var total int64
	switch kind {
	case "followers":
		err = solitudes.System.DB.Model(&model.FediverseFollower{}).Where("account_id = ?", account.ID).Count(&total).Error
	case "outbox":
		err = solitudes.System.DB.Model(&model.Article{}).Where("author_id = ? AND visibility = ? AND template_id = ?",
			account.ID, model.VisibilityPublic, solitudes.ArticleTemplateID).Count(&total).Error
	case "following":
	default:
		return writeStatus(writer, http.StatusNotFound)
	}
	if err != nil {
		return err
	}
	return writeActivityJSON(writer, http.StatusOK, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams", "id": actorID(account.ID) + "/" + kind,
		"type": "OrderedCollection", "totalItems": total,
	})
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
		err = db.Take(&account, "username = ?", strings.ToLower(user)).Error
	case strings.HasPrefix(resource, actorID("")):
		err = db.Take(&account, "id = ?", strings.TrimPrefix(resource, actorID(""))).Error
	case strings.HasPrefix(resource, publicBaseURL()+"/users/"):
		err = db.Take(&account, "id = ?", strings.TrimPrefix(resource, publicBaseURL()+"/users/")).Error
	case strings.HasPrefix(resource, publicBaseURL()+"/@"):
		err = db.Take(&account, "username = ?", strings.ToLower(strings.TrimPrefix(resource, publicBaseURL()+"/@"))).Error
	default:
		return writeStatus(writer, http.StatusBadRequest)
	}
	if err != nil || !isFederated(&account) {
		return writeStatus(writer, http.StatusNotFound)
	}
	body, err := json.Marshal(map[string]any{
		"subject": "acct:" + *account.Username + "@" + siteHost(),
		"aliases": []string{actorID(account.ID), profileURL(&account)},
		"links": []any{
			map[string]any{"rel": "self", "type": activitypub.ContentType, "href": actorID(account.ID)},
			map[string]any{"rel": "http://webfinger.net/rel/profile-page", "type": "text/html", "href": profileURL(&account)},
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
		"metadata":          map[string]any{"nodeName": solitudes.System.Config.Site.SpaceName},
	})
}

// publicFederatedArticle loads an article that may be shown to the
// fediverse: public, by a federated author. Pages and restricted articles
// never leave the site.
func publicFederatedArticle(articleID string) (*model.Article, error) {
	var article model.Article
	if err := solitudes.System.DB.Preload("Author").Take(&article, "id = ?", articleID).Error; err != nil {
		return nil, err
	}
	if !article.Public() || !isFederated(&article.Author) {
		return nil, gorm.ErrRecordNotFound
	}
	return &article, nil
}

// articleObject describes an article as an ActivityStreams Article. The
// content is the anonymous reader's view, like every machine representation.
func articleObject(article *model.Article) map[string]any {
	content := article.ContentFor(nil, accessNotice)
	author := actorID(*article.AuthorID)
	object := map[string]any{
		"id":           articleObjectID(article.ID),
		"type":         "Article",
		"attributedTo": author,
		"name":         article.Title,
		"summary":      html.EscapeString(mdExcerpt(content, 300)),
		"content":      articleMarkdown(article.GetIndexID(), content),
		"mediaType":    "text/html",
		"url":          publicBaseURL() + siteurl.ArticlePath(article.Slug),
		"published":    article.CreatedAt.UTC().Format(time.RFC3339),
		"to":           []string{activitypub.PublicAudience},
		"cc":           []string{author + "/followers"},
	}
	if article.UpdatedAt.After(article.CreatedAt.Add(time.Minute)) {
		object["updated"] = article.UpdatedAt.UTC().Format(time.RFC3339)
	}
	var tags []any
	for _, tag := range article.Tags {
		tags = append(tags, map[string]any{"type": "Hashtag", "name": "#" + strings.ReplaceAll(tag, " ", ""),
			"href": publicBaseURL() + "/tags/" + url.PathEscape(tag) + "/"})
	}
	if tags != nil {
		object["tag"] = tags
	}
	if image := mdFirstImage(content); image != "" {
		if absolute := absoluteSiteURL(image); absolute != "" {
			object["image"] = map[string]any{"type": "Image", "url": absolute}
		}
	}
	return object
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
	article, err := publicFederatedArticle(routeParam(httpRequest, "id"))
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	if !wantsActivityJSON(httpRequest) {
		return redirectResponse(writer, httpRequest, siteurl.ArticlePath(article.Slug), http.StatusFound)
	}
	return writeActivityJSON(writer, http.StatusOK, withContext(articleObject(article)))
}

func withContext(object map[string]any) map[string]any {
	object["@context"] = "https://www.w3.org/ns/activitystreams"
	return object
}

// federatedComment loads a comment written on this site by a federated
// account on a public article: only those are fediverse posts.
func federatedComment(commentID string) (*model.Comment, *model.Article, error) {
	var comment model.Comment
	if err := solitudes.System.DB.Preload("Account").Take(&comment, "id = ? AND source = '' AND is_spam = false", commentID).Error; err != nil {
		return nil, nil, err
	}
	if !isFederated(comment.Account) || comment.ArticleID == nil {
		return nil, nil, gorm.ErrRecordNotFound
	}
	var article model.Article
	if err := solitudes.System.DB.Preload("Author").Take(&article, "id = ?", *comment.ArticleID).Error; err != nil {
		return nil, nil, err
	}
	if !article.Public() || article.DisableComment {
		return nil, nil, gorm.ErrRecordNotFound
	}
	return &comment, &article, nil
}

// commentObject describes a local comment as a Note replying to the
// article or to the comment it answers, wherever that comment came from.
func commentObject(comment *model.Comment, article *model.Article) map[string]any {
	inReplyTo := articleObjectID(article.ID)
	cc := []string{actorID(comment.Account.ID) + "/followers"}
	if isFederated(&article.Author) {
		cc = append(cc, actorID(article.Author.ID))
	}
	if comment.ReplyTo != nil {
		var parent model.Comment
		if solitudes.System.DB.Preload("Account").Take(&parent, "id = ?", *comment.ReplyTo).Error == nil {
			switch {
			case parent.RemoteID != nil:
				inReplyTo = *parent.RemoteID
				cc = append(cc, parent.RemoteAuthorURL)
			case isFederated(parent.Account):
				inReplyTo = commentObjectID(parent.ID)
				cc = append(cc, actorID(parent.Account.ID))
			}
		}
	}
	var paragraphs []string
	for _, paragraph := range strings.Split(strings.TrimSpace(comment.Content), "\n\n") {
		paragraphs = append(paragraphs, "<p>"+strings.ReplaceAll(html.EscapeString(paragraph), "\n", "<br>")+"</p>")
	}
	return map[string]any{
		"id":           commentObjectID(comment.ID),
		"type":         "Note",
		"attributedTo": actorID(comment.Account.ID),
		"inReplyTo":    inReplyTo,
		"content":      strings.Join(paragraphs, ""),
		"url":          publicBaseURL() + siteurl.ArticlePath(article.Slug) + "?thread=" + comment.ID + "#comment-" + comment.ID,
		"published":    comment.CreatedAt.UTC().Format(time.RFC3339),
		"to":           []string{activitypub.PublicAudience},
		"cc":           cc,
	}
}

func fediverseComment(writer http.ResponseWriter, httpRequest *http.Request) error {
	comment, article, err := federatedComment(routeParam(httpRequest, "id"))
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	if !wantsActivityJSON(httpRequest) {
		return redirectResponse(writer, httpRequest, siteurl.ArticlePath(article.Slug)+"?thread="+comment.ID+"#comment-"+comment.ID, http.StatusFound)
	}
	return writeActivityJSON(writer, http.StatusOK, withContext(commentObject(comment, article)))
}

// localObjectFor maps an object id or URL that a remote activity refers to
// onto a local article or comment. Servers may use the stable id or the
// public page URL they were shown.
func localObjectFor(ref string) (*model.Article, *model.Comment) {
	base := publicBaseURL()
	switch {
	case strings.HasPrefix(ref, base+"/ap/articles/"):
		if article, err := publicFederatedArticle(strings.TrimPrefix(ref, base+"/ap/articles/")); err == nil {
			return article, nil
		}
	case strings.HasPrefix(ref, base+"/ap/comments/"):
		if comment, article, err := federatedComment(strings.TrimPrefix(ref, base+"/ap/comments/")); err == nil {
			return article, comment
		}
	case strings.HasPrefix(ref, base+"/"):
		var remote model.Comment
		if solitudes.System.DB.Take(&remote, "remote_id = ?", ref).Error == nil {
			break
		}
		if target, ok := webmentionTargetArticle(ref); ok {
			if article, err := publicFederatedArticle(target.ID); err == nil {
				return article, nil
			}
		}
	}
	var remote model.Comment
	if solitudes.System.DB.Take(&remote, "remote_id = ? AND is_spam = false", ref).Error == nil && remote.ArticleID != nil {
		if article, err := publicFederatedArticle(*remote.ArticleID); err == nil {
			return article, &remote
		}
	}
	return nil, nil
}

func decodeObject(body []byte) (activitypub.Object, error) {
	var object activitypub.Object
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	return object, nil
}
