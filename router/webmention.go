package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/akismet"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/webmention"
)

// webmentionPath is the receiving endpoint advertised by article pages.
const webmentionPath = "/webmention"

// Each source fetch is retried with a growing delay; a source that stays
// unreachable is then dropped (pending) or left as last verified.
const maxWebmentionAttempts = 5

// maxQueuedWebmentions bounds unverified work, so a flood of notifications
// cannot make this site fetch an unbounded number of documents.
const maxQueuedWebmentions = 500

// One source host, or one sending address, may have only part of that
// queue: alone, one sender naming 500 sources that never answer kept every
// other site out for hours. Bridgy sends from one host for many people, so
// the shares are generous.
const (
	maxQueuedWebmentionsPerSourceHost = 50
	maxQueuedWebmentionsPerNotifier   = 100
)

func webmentionEndpointURL() string { return publicBaseURL() + webmentionPath }

// Reject unreachable ports before accepting work. Keep both address keys
// together below the btree tuple limit on a standard PostgreSQL page.
var webmentionPortAllowed = func(u *url.URL) bool { return u.Port() == "" || u.Port() == "80" || u.Port() == "443" }

func supportedWebmentionPair(source, target, remote string) bool {
	u, err := url.Parse(remote)
	return err == nil && webmentionPortAllowed(u) && fitsWebmentionIndex(source, target)
}
func fitsWebmentionIndex(source, target string) bool {
	return len(source)+len(target) <= 2500
}

// receiveWebmention implements the receiver of W3C Webmention §3.2: validate
// the request synchronously, verify the source asynchronously and answer 202.
// It is mounted outside the browser session group: other sites post here,
// so there is no session and no same-origin header to check.
func receiveWebmention(writer http.ResponseWriter, httpRequest *http.Request) error {
	source := strings.TrimSpace(formValue(httpRequest, "source"))
	target := strings.TrimSpace(formValue(httpRequest, "target"))
	if validateFetchURL(source) != nil || validateFetchURL(target) != nil {
		return writeText(writer, http.StatusBadRequest, "source and target must be http(s) URLs")
	}
	// A different escaping of the same local article is still a self-link.
	if webmention.SameDocument(source, target) || sameArticleLink(source, target) {
		return writeText(writer, http.StatusBadRequest, "source and target must differ")
	}
	// A failed lookup asks the sender to try again (the specification
	// lets a receiver answer 503 like any server).
	if blocked, err := lookupBlockedURL(source); err != nil {
		log.Printf("webmention: %v", err)
		writer.Header().Set("Retry-After", "60")
		return writeText(writer, http.StatusServiceUnavailable, "try again later")
	} else if blocked {
		return writeText(writer, http.StatusForbidden, "responses from this site are not accepted")
	}
	article, ok, err := webmentionTargetArticle(target)
	if err != nil {
		log.Printf("webmention: %v", err)
		writer.Header().Set("Retry-After", "60")
		return writeText(writer, http.StatusServiceUnavailable, "try again later")
	}
	if !ok {
		return writeText(writer, http.StatusBadRequest, "target is not an article on this site that accepts responses")
	}
	// Keep a canonical address for backlink verification.
	target = canonicalWebmentionTarget(target)
	commentID := commentTargetID(target)
	version := articleLinkVersion(target)
	if !supportedWebmentionPair(source, target, source) {
		return writeText(writer, http.StatusBadRequest, "unsupported Webmention address or length")
	}
	sourceHost := webmentionSourceHost(source)
	// No host name is longer (RFC 1035); one that is overflowed the
	// source_host column and the notification failed with a 500.
	if len(sourceHost) > 253 {
		return writeText(writer, http.StatusBadRequest, "the source host name is too long")
	}
	quotaFull := errors.New("verification queue full")
	// The quotas are counted and the notification queued under one lock:
	// counted first and queued after, notifications arriving together all
	// passed the count, and the queue grew past its quotas by as many.
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", webmentionQueueLock).Error; err != nil {
			return err
		}
		// A slug can be reassigned. Serialize with publication and find the
		// original response by article and document, even if it was visible.
		locked, err := readPreparedArticle(tx, article.ID, true)
		if err != nil {
			return err
		}
		if locked == nil || !locked.Public() || locked.Slug != article.Slug {
			return newHTTPError(http.StatusBadRequest, "target changed or is no longer public")
		}
		articleVersion := version
		if commentID != "" {
			var comment model.Comment
			err := publicArticleCommentPages(tx).Select("comments.version").Where("comments.id=? AND comments.article_id=?", commentID, article.ID).Take(&comment).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(http.StatusBadRequest)
			}
			if err != nil {
				return err
			}
			if articleVersion == 0 {
				articleVersion = comment.Version
			}
		}
		if articleVersion == 0 {
			articleVersion = locked.Version
		}
		var prior []model.Webmention
		if err := tx.Select("id,source,target").Where("article_id=? AND source_digest=? AND remote_actor_id=''", article.ID, model.WebmentionSourceDigest(source, "")).Find(&prior).Error; err != nil {
			return err
		}
		var existing model.Webmention
		for _, row := range prior {
			if !webmention.SameDocument(source, row.Source) || commentID != commentTargetID(row.Target) || version != articleLinkVersion(row.Target) {
				continue
			}
			// A verifier may have completed or removed it during the lookup.
			err := tx.Clauses(lockForUpdate).Select("id,source,needs_check").Take(&existing, "id=?", row.ID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				break
			}
			if err != nil {
				return err
			}
			source = existing.Source
			if !fitsWebmentionIndex(source, target) {
				return newHTTPError(http.StatusBadRequest)
			}
			break
		}
		pending := existing.NeedsCheck
		// Only a still-pending check already occupies a queue slot.
		if !pending {
			var queued, fromHost, fromNotifier int64
			if err := tx.Model(&model.Webmention{}).Where(activeWebmentionCheck).Count(&queued).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.Webmention{}).Where(activeWebmentionCheck+" AND source_host = ?", sourceHost).Count(&fromHost).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.Webmention{}).Where(activeWebmentionCheck+" AND notifier_ip = ?", requestIP(httpRequest)).Count(&fromNotifier).Error; err != nil {
				return err
			}
			if queued >= maxQueuedWebmentions || fromHost >= maxQueuedWebmentionsPerSourceHost || fromNotifier >= maxQueuedWebmentionsPerNotifier {
				return quotaFull
			}
		}
		// With comments closed the response is still accepted and kept, held
		// until comments open again. Only a new response is held: a repeated
		// notification keeps the row's earlier decision.
		mention := model.Webmention{ArticleID: article.ID, ArticleVersion: articleVersion, Source: source, SourceHost: sourceHost, Target: target,
			Status: model.WebmentionPending, NeedsCheck: true, NextCheckAt: time.Now(), HeldWhileClosed: locked.DisableComment,
			NotifierIP: requestIP(httpRequest)}
		if commentID != "" {
			mention.TargetCommentID = &commentID
		}
		// A repeated notification means the source changed: check it again but keep
		// showing the verified version (and keep a moderator's hiding) meanwhile.
		// It starts over (see webmentionRecheck).
		again := webmentionRecheck()
		// A new slot belongs to its requester. A duplicate cannot transfer an
		// occupied slot (and its moderation IP) to another notifier.
		if !pending {
			again["notifier_ip"] = mention.NotifierIP
		}
		again["updated_at"], again["source_host"] = time.Now(), sourceHost
		if existing.ID != "" {
			again["target"] = target
			return tx.Model(&existing).Updates(again).Error
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "article_id"}, {Name: "source"}, {Name: "target"}},
			DoUpdates: clause.Assignments(again),
			// A like or boost from the fediverse shares this table and its
			// (article, source, target) key, with an activity id for a source: a
			// Webmention naming it must not queue it for a page check, which
			// always dropped it (see moderateWebmentionByID).
			Where: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "webmentions.remote_actor_id = ''"}}},
		}).Create(&mention).Error
	})
	if errors.Is(err, quotaFull) {
		writer.Header().Set("Retry-After", "3600")
		return writeText(writer, http.StatusTooManyRequests, "too many webmentions are waiting for verification")
	}
	if err != nil {
		return err
	}
	wakeWebmentionWorker()
	return writeText(writer, http.StatusAccepted, "Accepted: the source will be verified shortly.")
}

// webmentionTargetArticle accepts a public local comment permalink or a public article,
// its current one or one it had before it was renamed; hidden articles
// never reveal their existence. Closed comments do not refuse a response
// (it is held instead, see receiveWebmention). An address with a query is
// another page; a fragment is a place in the article.
//
// A lookup that failed is an error, not a refusal: taken for one, a
// database hiccup deleted verified responses at their next check.
func webmentionTargetArticle(target string) (*model.Article, bool, error) {
	u, err := url.Parse(target)
	if err != nil || u.RawQuery != "" || u.ForceQuery {
		return nil, false, nil
	}
	home, err := url.Parse(publicBaseURL())
	if err != nil || webmention.DocumentHost(u) != webmention.DocumentHost(home) {
		return nil, false, nil
	}
	if id := replyPermalinkID(u); id != "" {
		var article model.Article
		err := publicArticleCommentPages(solitudes.System.DB).Select("articles.*").Where("comments.id=?", id).Take(&article).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return &article, true, nil
	}
	slug, version, valid := articleLinkParts(u.EscapedPath())
	if !valid || siteurl.IsSystemPath(u.EscapedPath()) {
		return nil, false, nil
	}
	var article model.Article
	if err := solitudes.System.DB.Take(&article, "slug = ?", slug).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, err
		}
		// A live slug takes precedence over its old redirect. Intake resolves
		// one target here. Rechecks use all addresses still owned by the article.
		renamed, err := renamedArticle(solitudes.System.DB, slug)
		if err != nil || renamed == nil {
			return nil, false, err
		}
		article = *renamed
	}
	if !article.Public() {
		return nil, false, nil
	}
	if exists, err := articleVersionExists(solitudes.System.DB, &article, version); err != nil || !exists {
		return nil, false, err
	}
	if strings.HasPrefix(u.Fragment, "comment-") {
		id := commentFragmentID(u)
		if id == "" {
			return nil, false, nil
		}
		var count int64
		if err := publicArticleCommentPages(solitudes.System.DB).Where("comments.id=? AND comments.article_id=?", id, article.ID).Count(&count).Error; err != nil || count == 0 {
			return nil, false, err
		}
	}
	return &article, true, nil
}

// canonicalWebmentionTarget is how a target accepted by
// webmentionTargetArticle is stored: this site's address and its path.
func canonicalWebmentionTarget(target string) string {
	u, err := url.Parse(target)
	if err != nil {
		return target
	}
	address := publicBaseURL() + u.EscapedPath()
	if id := commentFragmentID(u); id != "" {
		address += "#comment-" + id
	}
	return address
}

// webmentionTargetAliases are the other addresses of a stored target: the
// same page under the other scheme. A target sent as http:// is stored as
// this site's https:// address (canonicalWebmentionTarget), while the
// source still links the http:// one; compared by scheme as well, every
// such response was removed at its first check as no longer linking here.
func webmentionTargetAliases(target string) []string {
	u, err := url.Parse(target)
	if err != nil {
		return nil
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "http"
	case "http":
		u.Scheme = "https"
	default:
		return nil
	}
	return []string{u.String()}
}

var webmentionWake = make(chan struct{}, 1)

func wakeWebmentionWorker() {
	select {
	case webmentionWake <- struct{}{}:
	default:
	}
}

// Keep accepted rechecks durable while private, outside both the worker
// budget and intake quotas. Publication makes them eligible immediately.
const activeWebmentionCheck = "needs_check AND (status <> 'verified' OR EXISTS (SELECT 1 FROM articles a WHERE a.id=webmentions.article_id AND a.visibility = 'public'))"

func verifyDueWebmentions(client *http.Client) {
	defer client.CloseIdleConnections()
	// Switched off, nothing is checked, as nothing is sent (see
	// sendDueWebmentions): the checks went on, verifying and showing
	// responses while Webmention was off. They wait for it to be on.
	if !webmentionEnabled() {
		return
	}
	// Each source is fetched once per pass: one whose result could not be
	// written was still due and was fetched again at once, over and over.
	var handled []string
	// Each site's share of the pass (see queuePass).
	pass := newQueuePass()
	for !draining.Load() && webmentionEnabled() {
		var due []model.Webmention
		query := solitudes.System.DB.Where(activeWebmentionCheck+" AND next_check_at <= ? AND remote_actor_id = ''", time.Now())
		if len(handled) > 0 {
			query = query.Where("id NOT IN ?", handled)
		}
		query = leaveOutTiredSites(query, pass, "source")
		if err := query.Order("next_check_at").Limit(queueBatchSize).Find(&due).Error; err != nil {
			log.Printf("webmention queue: %v", err)
			return
		}
		if len(due) == 0 {
			return
		}
		// Sources on several sites are fetched at once, each site's one
		// after the other (see runGroupsAtOnce).
		var bySite queueGroups[*model.Webmention]
		full := false
		for i := range due {
			if len(handled) >= maxQueueRowsPerPass {
				full = true
				break
			}
			handled = append(handled, due[i].ID)
			bySite.add(queueHost(due[i].Source), &due[i])
		}
		skipped := bySite.run(webmentionCheckConcurrency, pass, func(mention *model.Webmention) {
			if !webmentionEnabled() {
				return
			}
			if err := verifyWebmention(client, mention); err != nil {
				log.Printf("webmention %s: %v", mention.ID, err)
			}
		})
		for _, mention := range skipped {
			handled = withoutSkipped(handled, []string{mention.ID})
		}
		if full {
			return
		}
	}
}

// webmentionQueueLock is the advisory lock key of the Webmention queue.
const webmentionQueueLock int64 = 0x5745424d454e54

// webmentionSourceHost is the host a source counts against for the queue
// quota (stored as Webmention.SourceHost): lower case, without a port or
// a trailing dot. Compared as written, evil.example, evil.example. and
// evil.example:443 were three hosts with a quota each.
func webmentionSourceHost(source string) string {
	parsed, err := url.Parse(source)
	if err != nil {
		return ""
	}
	host := strings.ToLower(parsed.Host)
	host = webmentionHostPort.ReplaceAllString(host, "")
	return strings.TrimRight(host, ".")
}

var webmentionHostPort = regexp.MustCompile(`:[0-9]*$`)

var errWebmentionPaused = errors.New("webmention paused")

// Check every hop, including a POST released from the endpoint lock.
// A pause keeps the queue slot and spends no attempt.
func webmentionClient(client *http.Client) *http.Client {
	c := *client
	c.Transport = requestTransport(func(req *http.Request) (*http.Response, error) {
		if !webmentionEnabled() {
			return nil, errWebmentionPaused
		}
		return transportOf(client).RoundTrip(req)
	})
	return guardedFetch(&c, false)
}

var errWebmentionSourceUnavailable = errors.New("source temporarily unavailable")

// verifyWebmention fetches the source and stores what it says. Per the
// specification a source that is gone or no longer links to the target
// removes the mention, which is how other sites delete their responses.
func verifyWebmention(client *http.Client, mention *model.Webmention) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The target is looked up before the source is fetched. A lookup that
	// failed is this site's failure and puts the check off: taken for a
	// target that no longer accepts responses, a database hiccup deleted
	// verified responses.
	target, accepted, err := webmentionTargetArticle(mention.Target)
	if err == nil && (!accepted || target.ID != mention.ArticleID) {
		// A comment permalink cannot be reassigned. An article backlink
		// is not a substitute for a missing or hidden comment.
		if mention.TargetCommentID != nil {
			// Stop a lost target occupying a permanent verification slot.
			return solitudes.System.DB.Model(mention).Where("updated_at=?", mention.UpdatedAt).Update("needs_check", false).Error
		}
		// A reused address is no longer evidence for this article. Verify
		// against its current URL, or leave the work paused while private.
		var original *model.Article
		original, err = readPreparedArticle(solitudes.System.DB, mention.ArticleID, false)
		// Pending notifications already own a stable article ID. Reuse of
		// the last notified alias cannot move or erase a valid current backlink.
		accepted = err == nil && original != nil && original.Public()
		if err == nil && !accepted && mention.Status == model.WebmentionVerified {
			return nil
		}
		if accepted {
			version := articleLinkVersion(mention.Target)
			accepted, err = articleVersionExists(solitudes.System.DB, original, version)
			mention.Target = publicBaseURL() + siteurl.ArticleVersionPath(original.Slug, version)
		}
	}
	if err != nil {
		err = fmt.Errorf("%w: %w", errWebmentionSourceUnavailable, &egress.LocalError{Err: err})
	}
	var found *webmention.Mention
	if err == nil && accepted {
		found, err = inspectWebmentionSource(ctx, client, mention)
		if errors.Is(err, errWebmentionPaused) {
			return nil
		}
	}
	db := solitudes.System.DB
	// Each write needs the row as it was read. A notification received
	// while the source was fetched marks the row for another check; the
	// result written over it lost that check (it waits for the next pass).
	// The time is kept apart: a write sets mention.UpdatedAt even when the
	// database refuses it, and the next write then found no row.
	readAt := mention.UpdatedAt
	unchanged := func() *gorm.DB { return db.Where("updated_at = ?", readAt) }
	// Only a change in availability of a verified reply affects its
	// local answers. Sending again after every verification would allow
	// two sites to keep notifying one another indefinitely. Commit the
	// change and its notifications together, still guarded by readAt.
	storeResponse := func(reply bool, write func(*gorm.DB) *gorm.DB) (bool, error) {
		wasReply := mention.Status == model.WebmentionVerified && mention.Type == webmention.TypeReply
		if wasReply == reply || mention.IsSpam || mention.HeldWhileClosed || mention.RemoteActorID != "" {
			result := write(unchanged())
			return result.RowsAffected > 0, result.Error
		}
		changed := false
		err := db.Transaction(func(tx *gorm.DB) error {
			if _, err := readPreparedArticle(tx, mention.ArticleID, true); err != nil {
				return err
			}
			result := write(tx.Where("updated_at = ?", readAt))
			if result.Error != nil || result.RowsAffected == 0 {
				return result.Error
			}
			changed = true
			if err := recountArticleComments(tx, mention.ArticleID); err != nil {
				return err
			}
			return syncWebmentionReplies(tx, "comments.webmention_id=?", mention.ID, reply)
		})
		return changed, err
	}
	// A response its source took back goes with its author's picture.
	remove := func() error {
		// Removing a backlink must not undo moderation. Retain only the
		// hidden binding, outside the verification queue, until a new notice.
		photo := mention.AuthorPhoto
		changed, err := storeResponse(false, func(query *gorm.DB) *gorm.DB {
			if !mention.IsSpam {
				return query.Delete(mention)
			}
			return query.Model(mention).Updates(map[string]any{
				"status": model.WebmentionPending, "needs_check": false, "attempts": 0, "local_failure_since": nil,
				"type": "mention", "author_name": "", "author_url": "", "author_photo": "", "url": "", "content": "", "published_at": nil, "notifier_ip": "",
			})
		})
		if err == nil && changed {
			forgetCachedImages([]string{photo})
		}
		return err
	}
	// failed counts a failed check: the source could not be read, or what
	// it says was refused by the database as data.
	failed := func(since *time.Time) error {
		mention.Attempts++
		if mention.Attempts >= maxWebmentionAttempts {
			if mention.Status != model.WebmentionVerified {
				return remove()
			}
			return unchanged().Model(mention).Updates(map[string]any{"needs_check": false, "attempts": 0, "local_failure_since": nil}).Error
		}
		delay := time.Duration(mention.Attempts*mention.Attempts) * time.Minute
		return unchanged().Model(mention).Updates(map[string]any{"attempts": mention.Attempts, "next_check_at": time.Now().Add(delay), "local_failure_since": since}).Error
	}
	if errors.Is(err, errWebmentionSourceUnavailable) {
		// See outgoing_failures.go: this site's failures only put the
		// check off. Counted, a proxy outage of half an hour deleted every
		// response not yet verified and dropped the edits of the others.
		putOff, since := takeLocalFailure(err, mention.LocalFailureSince, time.Now())
		if putOff {
			return unchanged().Model(mention).Updates(map[string]any{"next_check_at": time.Now().Add(localFailureRetryDelay), "local_failure_since": since}).Error
		}
		return failed(since)
	}
	if err != nil {
		return err
	}
	if found == nil || !accepted {
		return remove()
	}
	columns := []string{"status", "needs_check", "attempts", "type", "author_name", "author_url",
		"author_photo", "url", "content", "published_at", "local_failure_since"}
	verified := model.Webmention{
		Status: model.WebmentionVerified, NeedsCheck: false, Attempts: 0, Type: found.Type,
		AuthorName: found.AuthorName, AuthorURL: found.AuthorURL, AuthorPhoto: found.AuthorPhoto,
		URL: found.URL, Content: found.Content, PublishedAt: found.Published,
	}
	// Responses with text go through Akismet like comments: they used to be
	// shown as soon as the source linked here. Only new or changed text is
	// checked, so a response a moderator restored is not hidden again.
	if found.Content != "" && (mention.Status != model.WebmentionVerified || found.Content != mention.Content) {
		if spam, checked := webmentionIsSpam(mention, found); checked {
			// A check can hide a response, never show one: a response a
			// moderator hid was shown again when its author changed a word
			// and Akismet saw nothing wrong.
			verified.IsSpam = spam || mention.IsSpam
			columns = append(columns, "is_spam")
		}
	}
	// What the database refuses as data (SQLSTATE class 22) is refused at
	// every try: counted as a failed check. Returned as it was, the row
	// stayed due, fetched again at every pass and counted against the
	// queue's quota for good.
	// Written through a copy: gorm copies the written values into the
	// model, and a refused write left mention looking verified to the
	// counting below.
	written := *mention
	_, err = storeResponse(verified.Type == webmention.TypeReply && !verified.IsSpam, func(query *gorm.DB) *gorm.DB {
		return query.Model(&written).Select(columns).Updates(&verified)
	})
	if err != nil {
		if !refusedAsData(err) {
			return err
		}
		log.Printf("webmention %s refused by the database: %v", mention.ID, err)
		return failed(nil)
	}
	return nil
}

// webmentionIsSpam asks Akismet about a response with text. checked is
// false when no Akismet key is set. A failed check counts as spam: the
// response is kept hidden for review rather than published unchecked.
func webmentionIsSpam(mention *model.Webmention, found *webmention.Mention) (spam, checked bool) {
	key := solitudes.System.Config().Akismet
	if key == "" {
		return false, false
	}
	kind := "pingback"
	if found.Type == webmention.TypeReply {
		kind = "reply"
	}
	ip := mention.NotifierIP
	if ip == "" {
		ip = "0.0.0.0"
	}
	spam, err := akismet.Check(&akismet.Comment{Blog: publicBaseURL(), UserIP: ip, UserAgent: "Webmention",
		CommentType: kind, Permalink: mention.Target, CommentAuthor: found.AuthorName,
		CommentAuthorURL: found.AuthorURL, CommentContent: found.Content}, key)
	if err != nil {
		log.Printf("akismet check of webmention %s: %v", mention.ID, err)
	}
	return spam, true
}

// A notification can arrive out of order. Resolve the current name and
// redirects together, excluding paths taken by another article.
func backlinkTargets(mention *model.Webmention) ([]string, error) {
	u, err := url.Parse(mention.Target)
	if err != nil {
		return nil, err
	}
	if mention.ArticleID == "" || replyPermalinkID(u) != "" {
		return append([]string{mention.Target}, webmentionTargetAliases(mention.Target)...), nil
	}
	db := solitudes.System.DB
	article, err := readPreparedArticle(db, mention.ArticleID, false)
	if err != nil {
		return nil, err
	}
	if article == nil || !article.Public() {
		return nil, errWebmentionPaused
	}
	var paths []string
	if err := db.Model(&model.RedirectRule{}).Where("article_id=?", article.ID).Pluck("source_path", &paths).Error; err != nil {
		return nil, err
	}
	names := map[string]bool{}
	var slugs []string
	for _, path := range paths {
		if slug, err := siteurl.DecodeArticleSlug(strings.TrimPrefix(path, "/")); err == nil && !siteurl.IsSystemPath(path) {
			names[slug] = true
			slugs = append(slugs, slug)
		}
	}
	if len(slugs) > 0 {
		var taken []string
		if err := db.Model(&model.Article{}).Where("slug IN ?", slugs).Pluck("slug", &taken).Error; err != nil {
			return nil, err
		}
		for _, name := range taken {
			delete(names, name)
		}
	}
	names[article.Slug] = true
	_, version, _ := articleLinkParts(u.EscapedPath())
	var targets []string
	for slug := range names {
		target := publicBaseURL() + siteurl.ArticleVersionPath(slug, version)
		if id := commentFragmentID(u); id != "" {
			target += "#comment-" + id
		}
		targets = append(targets, target)
		targets = append(targets, webmentionTargetAliases(target)...)
	}
	return targets, nil
}

// inspectWebmentionSource returns nil without an error when the source does
// not (or no longer) link to the target.
func inspectWebmentionSource(ctx context.Context, client *http.Client, mention *model.Webmention) (*webmention.Mention, error) {
	// Use the verification context, not the shorter general fetch timeout.
	direct := *client
	direct.Timeout = 0
	response, body, err := webmention.Fetch(ctx, webmentionClient(&direct), http.MethodGet, mention.Source)
	if err != nil {
		// An unsafe redirect also leaves the link unverified, not withdrawn.
		// The cause stays: whether it was this site's (egress.IsLocal)
		// decides how the failure counts.
		return nil, fmt.Errorf("%w: %w", errWebmentionSourceUnavailable, err)
	}
	switch {
	// Treat 404 as removal alongside the specification's 410. A temporary
	// refusal such as a firewall's 403 must not erase a verified response.
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone:
		return nil, nil
	// A pending, empty or partial representation cannot establish that
	// a link disappeared. Only a complete 200 is authoritative (§3.2.4).
	case response.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%w: the source answered %d", errWebmentionSourceUnavailable, response.StatusCode)
	}
	// The target page's own canonical link is not an independent response.
	targets, err := backlinkTargets(mention)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errWebmentionSourceUnavailable, &egress.LocalError{Err: err})
	}
	for _, target := range targets {
		if sameArticleLink(response.Request.URL.String(), target) {
			return nil, nil
		}
	}
	if webmention.IsHTML(response) {
		return webmention.InspectLinks(body, response.Request.URL, targets, sameArticleLink), nil
	}
	// Plain text and other documents can only mention the target. The
	// target must be a whole address there: as a substring, a longer
	// address that begins with it (".../post-2") counted as a link.
	// A malformed header cannot prove withdrawal. Media types ignore case.
	mediaType, _, parseErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if parseErr != nil {
		return nil, fmt.Errorf("%w: invalid media type", errWebmentionSourceUnavailable)
	}
	var linked bool
	switch {
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		// Webmention §3.2.2 matches decoded values, never keys or substrings.
		// An invalid response cannot prove removal of a previous backlink.
		var value any
		if json.Unmarshal(body, &value) != nil {
			return nil, fmt.Errorf("%w: invalid JSON source", errWebmentionSourceUnavailable)
		}
		linked = jsonBacklink(value, targets)
	case strings.HasPrefix(mediaType, "text/"):
		linked, err = textMentions(string(body), targets, articlePathsTaken)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errWebmentionSourceUnavailable, &egress.LocalError{Err: err})
	}
	if linked {
		source := response.Request.URL
		return &webmention.Mention{Type: webmention.TypeMention, URL: source.String(),
			AuthorName: source.Hostname(), AuthorURL: source.Scheme + "://" + source.Host + "/"}, nil
	}
	return nil, nil
}

func jsonBacklink(v any, targets []string) bool {
	switch value := v.(type) {
	case string:
		return slices.Contains(targets, value)
	case []any:
		for _, child := range value {
			if jsonBacklink(child, targets) {
				return true
			}
		}
	case map[string]any:
		for _, child := range value {
			if jsonBacklink(child, targets) {
				return true
			}
		}
	}
	return false
}

var textAddress = regexp.MustCompile(`https?://[^\s<>"'\[\]{}]+`)

// Match intake's single path decoding, without changing the identity of
// external documents. Encoded separators never cross route boundaries.
func articleLinkKey(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.User != nil || u.ForceQuery || u.RawQuery != "" {
		return ""
	}
	if replyPermalinkID(u) != "" {
		return webmention.DocumentKey(u)
	}
	slug, version, valid := articleLinkParts(u.EscapedPath())
	if !valid {
		return ""
	}
	u.RawPath = siteurl.ArticleVersionPath(slug, version)
	if id := commentFragmentID(u); id != "" {
		return webmention.DocumentKey(u) + "#comment-" + id
	}
	return webmention.DocumentKey(u)
}
func sameArticleLink(address, target string) bool {
	key := articleLinkKey(address)
	return key != "" && key == articleLinkKey(target)
}

// Fetch all occupied prefixes in one query per distinct punctuated URL.
// A private article or redirect may own an intermediate path too.
func articlePathsTaken(candidates []string) (bool, error) {
	var paths, slugs []string
	for _, candidate := range candidates {
		if slug, suffix, ok := strings.Cut(strings.TrimPrefix(candidate, "/"), "/"); ok {
			name, err := siteurl.DecodeArticleSlug(slug)
			if err != nil || strings.Contains(suffix, "/") {
				return true, nil
			}
			// Sentence punctuation after /vN can only extend a manual redirect.
			paths = append(paths, siteurl.ArticlePath(name)+"/"+suffix)
			continue
		}
		slug, err := siteurl.DecodeArticleSlug(strings.TrimPrefix(candidate, "/"))
		if err != nil {
			return true, nil
		}
		slugs = append(slugs, slug)
		paths = append(paths, siteurl.ArticlePath(slug))
	}
	var taken bool
	err := solitudes.System.DB.Raw(`SELECT EXISTS(SELECT 1 FROM articles WHERE slug IN ?) OR EXISTS(SELECT 1 FROM redirect_rules WHERE source_path IN ?)`, slugs, paths).Row().Scan(&taken)
	return taken, err
}

// Prefer the longest occupied address, trimming punctuation one byte at a
// time only as far as a possible target. Never trim escaped punctuation.
func textMentions(text string, targets []string, taken func([]string) (bool, error)) (bool, error) {
	keys := map[string]bool{}
	for _, target := range targets {
		if key := articleLinkKey(target); key != "" {
			keys[key] = true
		}
	}
	possible := map[string][]string{}
	for _, address := range textAddress.FindAllString(text, -1) {
		// Balanced parentheses belong to the slug. Only an unmatched closing
		// parenthesis ends a URL wrapped in prose.
		depth := 0
		for i, r := range address {
			if r == '(' {
				depth++
			} else if r == ')' {
				depth--
				if depth < 0 {
					address = address[:i]
					break
				}
			}
		}
		if keys[articleLinkKey(address)] {
			return true, nil
		}
		end := len(strings.TrimRight(address, ".,;:!?"))
		if end == len(address) {
			continue
		}
		// The entire slug may consist of punctuation. The empty prefix
		// (and single or double dot) need not itself be a routable slug.
		baseURL, err := url.Parse(address[:end])
		if err != nil || baseURL.User != nil {
			continue
		}
		baseURL.RawPath = ""
		base := webmention.DocumentKey(baseURL)
		prefix := strings.TrimSuffix(base, "?")
		// Only look up paths that extend a real target. Bound the suffix by
		// the maximum routable path, even for a long run of punctuation.
		relevant := false
		for key := range keys {
			if strings.HasPrefix(key, prefix) {
				relevant = true
				break
			}
		}
		if !relevant {
			continue
		}
		var paths []string
		for i := min(len(address), end+siteurl.MaxPathLength); i >= end; i-- {
			candidate := address[:i]
			if keys[articleLinkKey(candidate)] {
				if len(paths) == 0 {
					return true, nil
				}
				possible[paths[0]] = paths
				break
			}
			u, err := url.Parse(candidate)
			if err != nil {
				break
			}
			// A trailing question mark in prose starts a query, not a
			// longer path. Counting it would make the target block itself.
			if !u.ForceQuery && u.RawQuery == "" {
				paths = append(paths, u.EscapedPath())
			}
		}
	}
	for _, paths := range possible {
		occupied, err := taken(paths)
		if err != nil {
			return false, err
		}
		if !occupied {
			return true, nil
		}
	}
	return false, nil
}

// articleWebmentions is what the article templates show: responses with text
// in date order, and reactions (likes, reposts, bookmarks) as groups of faces.
type articleWebmentions struct {
	ResponseCount, LikeCount, RepostCount, BookmarkCount int
	Responses                                            []model.Webmention
	Likes                                                []model.Webmention
	Reposts                                              []model.Webmention
	Bookmarks                                            []model.Webmention
}

func (m articleWebmentions) Count() int {
	return m.ResponseCount + m.LikeCount + m.RepostCount + m.BookmarkCount
}

// Keep every signed activity for Undo, but count one like and one repost per
// federated actor. Webmentions without a verified actor keep their own IDs.
const visibleArticleReaction = visibleWebmentionTarget + ` AND status='verified' AND NOT is_spam AND NOT held_while_closed AND
 (type NOT IN ('like','repost') OR coalesce(remote_actor_id,'')='' OR NOT EXISTS (
 SELECT 1 FROM webmentions earlier WHERE earlier.article_id=webmentions.article_id
 AND earlier.remote_actor_id=webmentions.remote_actor_id AND earlier.type=webmentions.type
 AND earlier.status='verified' AND NOT earlier.is_spam AND NOT earlier.held_while_closed
 AND (earlier.created_at,earlier.id)<(webmentions.created_at,webmentions.id)))`

func loadArticleWebmentions(db *gorm.DB, articleID string) (articleWebmentions, error) {
	var rows []struct {
		model.Webmention
		Total int
	}
	var grouped articleWebmentions
	// Replies are already in the discussion. Bound each remaining group
	// independently, counting all rows before selecting its newest window.
	err := db.Raw(`SELECT * FROM (
 SELECT w.*, count(*) OVER (PARTITION BY category) AS total,
 row_number() OVER (PARTITION BY category ORDER BY coalesce(published_at,created_at) DESC,id DESC) AS position
 FROM (SELECT *, CASE WHEN type IN ('like','repost','bookmark') THEN type ELSE 'responses' END AS category
 FROM webmentions WHERE article_id=? AND type<>'reply' AND `+visibleArticleReaction+`) w
 ) ranked WHERE position<=500 ORDER BY position DESC`, articleID).Scan(&rows).Error
	if err != nil {
		return grouped, err
	}
	for _, row := range rows {
		switch row.Type {
		case webmention.TypeLike:
			grouped.LikeCount = row.Total
			grouped.Likes = append(grouped.Likes, row.Webmention)
		case webmention.TypeRepost:
			grouped.RepostCount = row.Total
			grouped.Reposts = append(grouped.Reposts, row.Webmention)
		case webmention.TypeBookmark:
			grouped.BookmarkCount = row.Total
			grouped.Bookmarks = append(grouped.Bookmarks, row.Webmention)
		default:
			grouped.ResponseCount = row.Total
			grouped.Responses = append(grouped.Responses, row.Webmention)
		}
	}
	return grouped, nil
}
