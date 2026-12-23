package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/webmention"
)

// maxWebmentionTargets bounds ordinary notifications per save. Withdrawals are additional.
const maxWebmentionTargets = 100

// articleOutboundLinks lists the other sites a public article links to, as
// an anonymous reader sees it.
func articleOutboundLinks(article *model.Article) []string {
	if !article.Public() {
		return nil
	}
	body := article.ContentFor(nil, accessNotice)
	var rendered string
	if article.IsShortPost() {
		rendered, _ = renderNote(article.GetIndexID(), body, "")
	} else {
		rendered = mdRender(article.GetIndexID(), body)
	}
	document, err := goquery.NewDocumentFromReader(strings.NewReader(rendered))
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var links []string
	// Protocol-relative links have the article's scheme in the reader's browser.
	resolve := articleReference(article)
	document.Find("a[href]").Each(func(_ int, anchor *goquery.Selection) {
		href, _ := anchor.Attr("href")
		href = resolve(href)
		parsed, err := url.Parse(href)
		if err != nil || validateFetchURL(href) != nil || !webmentionPortAllowed(parsed) || strings.EqualFold(parsed.Host, siteHost()) {
			return
		}
		parsed.Fragment = ""
		target := parsed.String()
		if !seen[target] {
			seen[target] = true
			links = append(links, target)
		}
	})
	return links
}

func sendArticleWebmentions(article *model.Article, withdrawn bool) error {
	queue, err := prepareArticleWebmentions(article, withdrawn)
	if err != nil {
		return err
	}
	if err := solitudes.System.DB.Transaction(queue); err != nil {
		return err
	}
	wakeOutgoingWebmentionWorker()
	return nil
}

// A target belongs to the first edition that linked to it, even if later
// editions drop the link and add it back. Resolve targets before the
// publication transaction (see outgoingWork).
func prepareArticleWebmentions(article *model.Article, withdrawn bool) (func(tx *gorm.DB) error, error) {
	db := solitudes.System.DB
	articleID := article.ID
	source := publicBaseURL() + articleVersionPath(article)
	var targets []string
	var previous []model.SentWebmention
	if !withdrawn {
		targets = articleOutboundLinks(article)
		if err := db.Select("target,article_version").Where("article_id=?", articleID).Find(&previous).Error; err != nil {
			return nil, err
		}
	}
	newLinks := make(map[string]bool, len(targets))
	for _, target := range targets {
		newLinks[target] = true
	}
	var removed []string
	for _, row := range previous {
		if !newLinks[row.Target] && (row.ArticleVersion == 0 || row.ArticleVersion == article.Version) {
			removed = append(removed, row.Target)
		}
		delete(newLinks, row.Target)
	}

	// Only notify addresses actually used. A pending POST may already have
	// reached the other site. An unrelated edit must preserve its retry time.
	var jobs []model.OutgoingWebmention
	if withdrawn || len(removed) > 0 {
		var receipts []model.OutgoingWebmention
		query := db.Select("source,target").Where("article_id=? AND NOT withdrawn AND (sent_at IS NOT NULL OR status IN ?)", articleID,
			[]string{model.OutgoingWebmentionSent, model.OutgoingWebmentionPending})
		if !withdrawn {
			query = query.Where("target IN ?", removed)
		}
		if err := query.Find(&receipts).Error; err != nil {
			return nil, err
		}
		for _, row := range receipts {
			if ok, err := allowedWebmentionTarget(row.Source, row.Target); err != nil {
				return nil, err
			} else if ok {
				jobs = append(jobs, model.OutgoingWebmention{ArticleID: &articleID, Source: row.Source, Target: row.Target, Withdrawn: true})
			}
		}
	}

	// Restoring a link on the same page supersedes a queued withdrawal
	// even while delivery is paused or the link is past the per-save cap.
	var restoring []string
	enabled := webmentionEnabled()
	if len(newLinks) > 0 && (!enabled || len(targets) > maxWebmentionTargets) {
		if err := db.Model(&model.OutgoingWebmention{}).Where("article_id=? AND source=? AND withdrawn AND status=?", articleID, source, model.OutgoingWebmentionPending).Pluck("target", &restoring).Error; err != nil {
			return nil, err
		}
	}
	var added []model.SentWebmention
	for i, target := range targets {
		if !newLinks[target] || ((!enabled || i >= maxWebmentionTargets) && !slices.Contains(restoring, target)) {
			continue
		}
		if ok, err := allowedWebmentionTarget(source, target); err != nil {
			return nil, err
		} else if ok {
			added = append(added, model.SentWebmention{ArticleID: articleID, ArticleVersion: article.Version, Target: target})
			jobs = append(jobs, model.OutgoingWebmention{ArticleID: &articleID, Source: source, Target: target})
		}
	}
	return func(tx *gorm.DB) error {
		if withdrawn || len(removed) > 0 {
			released := tx.Where("article_id=?", articleID)
			if !withdrawn {
				released = released.Where("target IN ?", removed)
			}
			if err := released.Delete(&model.SentWebmention{}).Error; err != nil {
				return err
			}
		}
		if len(added) != 0 {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&added).Error; err != nil {
				return err
			}
		}
		return storeOutgoingWebmentions(tx, jobs)
	}, nil
}

// Sending is retried with a growing delay (10 minutes times the square of
// the attempts made) for about nine hours. A target without an endpoint
// or an endpoint that refuses (4xx other than 408 and 429) is final.
const maxOutgoingWebmentionAttempts = 6

// outgoingWebmentionTimeout bounds each request of a notification.
var outgoingWebmentionTimeout = 30 * time.Second

// endpointTurnWait bounds the wait for a shared endpoint's turn (see
// sendWhenItsTurn).
var endpointTurnWait = 2 * time.Minute

// queueOutgoingWebmentions stores one pending notification per target. The
// queue lives in the database: sends used to run in a goroutine and were
// lost on restart, leaving no trace of what reached whom.
// The source is an article (articleID) or a member's reply page (commentID).
func queueOutgoingWebmentions(source string, articleID, commentID *string, targets map[string]bool) error {
	queue, err := prepareOutgoingWebmentions(source, articleID, commentID, targets)
	if err != nil {
		return err
	}
	if err := solitudes.System.DB.Transaction(queue); err != nil {
		return err
	}
	wakeOutgoingWebmentionWorker()
	return nil
}

func allowedWebmentionTarget(source, target string) (bool, error) {
	if !supportedWebmentionPair(source, target, target) {
		return false, nil
	}
	blocked, err := lookupBlockedURL(target)
	if err != nil {
		return false, fmt.Errorf("queue webmention from %s to %s: %w", source, target, err)
	}
	return !blocked, nil
}

// prepareOutgoingWebmentions looks the targets up now and returns the
// function that queues the notifications in tx, the transaction that saves
// what they announce. A target that cannot be looked up, or queued, fails
// the whole save: skipped with a log line, the site was never told while
// the content was kept here. The caller wakes the worker once tx is
// committed.
func prepareOutgoingWebmentions(source string, articleID, commentID *string, targets map[string]bool) (func(tx *gorm.DB) error, error) {
	var allowed []string
	for target := range targets {
		if ok, err := allowedWebmentionTarget(source, target); err != nil {
			return nil, err
		} else if ok {
			allowed = append(allowed, target)
		}
	}
	return func(tx *gorm.DB) error {
		rows := make([]model.OutgoingWebmention, 0, len(allowed))
		for _, target := range allowed {
			rows = append(rows, model.OutgoingWebmention{ArticleID: articleID, CommentID: commentID, Source: source, Target: target})
		}
		return storeOutgoingWebmentions(tx, rows)
	}, nil
}

// A new notification supersedes any in-flight result without erasing
// evidence that an earlier attempt reached the recipient.
func storeOutgoingWebmentions(tx *gorm.DB, rows []model.OutgoingWebmention) error {
	if len(rows) == 0 {
		return nil
	}
	now := time.Now()
	for i := range rows {
		rows[i].Status, rows[i].NextAttemptAt = model.OutgoingWebmentionPending, now
	}
	again := outgoingWebmentionRestart()
	again["withdrawn"] = gorm.Expr("excluded.withdrawn")
	again["article_id"], again["comment_id"], again["updated_at"] = gorm.Expr("excluded.article_id"), gorm.Expr("excluded.comment_id"), now
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "source"}, {Name: "target"}},
		DoUpdates: clause.Assignments(again),
	}).CreateInBatches(rows, 100).Error
}

var outgoingWebmentionWake = make(chan struct{}, 1)

func wakeOutgoingWebmentionWorker() {
	select {
	case outgoingWebmentionWake <- struct{}{}:
	default:
	}
}

// sendDueWebmentions works through the pending queue. Switched off, the
// queue waits and is sent once Webmention is back on.
func sendDueWebmentions(client *http.Client) {
	defer client.CloseIdleConnections()
	// Each request has the time its context gives it (looking up the
	// endpoint, sending: outgoingWebmentionTimeout). The fetch client's
	// own, shorter, time ended them first, and an endpoint taking more
	// than 15 seconds never received a notification given 30.
	untimed := *client
	untimed.Timeout = 0
	client = &untimed
	if !webmentionEnabled() {
		return
	}
	// Each notification is sent once per pass: one whose result could not
	// be written was still due and was sent again at once, over and over.
	var handled []string
	// Each site's share of the pass (see queuePass).
	pass := newQueuePass()
	// Notifications are grouped by the target's site, where the endpoint
	// is looked up; they are posted to the endpoint's, which may serve many
	// sites (a service receiving for many blogs). Each endpoint's server
	// gets one notification at a time: grouped by target only, the sites
	// sharing an endpoint had it notified at once.
	endpoints := &serverLocks{}
	for !draining.Load() && webmentionEnabled() {
		var due []model.OutgoingWebmention
		query := solitudes.System.DB.Where("status = '"+model.OutgoingWebmentionPending+"' AND next_attempt_at <= ?", time.Now())
		if len(handled) > 0 {
			query = query.Where("id NOT IN ?", handled)
		}
		query = leaveOutTiredSites(query, pass, "target")
		if err := query.Order("next_attempt_at").Limit(queueBatchSize).Find(&due).Error; err != nil {
			log.Printf("outgoing webmention queue: %v", err)
			return
		}
		if len(due) == 0 {
			return
		}
		// Several sites are notified at once, each site one notification
		// after the other (see runGroupsAtOnce).
		var bySite queueGroups[*model.OutgoingWebmention]
		full := false
		for i := range due {
			if len(handled) >= maxQueueRowsPerPass {
				full = true
				break
			}
			handled = append(handled, due[i].ID)
			bySite.add(queueHost(due[i].Target), &due[i])
		}
		skipped := bySite.run(outgoingWebmentionConcurrency, pass, func(row *model.OutgoingWebmention) {
			if webmentionEnabled() {
				sendOutgoingWebmention(client, row, endpoints)
			}
		})
		for _, row := range skipped {
			handled = withoutSkipped(handled, []string{row.ID})
		}
		if full {
			return
		}
	}
}

// A queued link can be withdrawn while waiting behind another request.
// Check before discovery and again under the endpoint lock, including redirects.
func outgoingWebmentionCurrent(row *model.OutgoingWebmention) bool {
	var count int64
	if err := solitudes.System.DB.Model(&model.OutgoingWebmention{}).Where("id=? AND updated_at=? AND status=?", row.ID, row.UpdatedAt, model.OutgoingWebmentionPending).Count(&count).Error; err != nil {
		log.Printf("checking outgoing webmention %s: %v", row.ID, err)
		return false
	}
	return count > 0
}

func sendOutgoingWebmention(client *http.Client, row *model.OutgoingWebmention, endpoints *serverLocks) {
	db := solitudes.System.DB
	// The result is written only on the row as it was read. Queued again
	// while it was sent (the author saved the article once more), the row
	// is pending from the start; the result of the earlier send was
	// written over it as "sent", and the notice of the later edit was lost.
	save := func(updates map[string]any) {
		result := db.Model(&model.OutgoingWebmention{}).Where("id = ? AND updated_at = ?", row.ID, row.UpdatedAt).Updates(updates)
		if result.Error != nil {
			log.Printf("webmention from %s to %s: %v", row.Source, row.Target, result.Error)
		}
	}
	// Looking up the endpoint, waiting for its turn and sending each have
	// their own time. One time for all three ran out while the
	// notification waited behind others for the same endpoint, and the
	// failure was counted against the endpoint, which never saw it.
	ctx, cancel := context.WithTimeout(context.Background(), outgoingWebmentionTimeout)
	client = webmentionClient(client)
	if !outgoingWebmentionCurrent(row) {
		cancel()
		return
	}
	endpoint, err := webmention.DiscoverEndpoint(ctx, client, row.Target)
	cancel()
	if err == nil {
		err = sendWhenItsTurn(client, endpoints, endpoint, row)
	}
	if errors.Is(err, errWebmentionPaused) {
		return
	}
	// See outgoing_failures.go: this site's failures only put the send
	// off. Counted, a proxy outage of some hours failed every send.
	putOff, since := takeLocalFailure(err, row.LocalFailureSince, time.Now())
	if putOff {
		save(map[string]any{"next_attempt_at": time.Now().Add(localFailureRetryDelay), "error": err.Error(), "local_failure_since": since})
		return
	}
	row.Attempts++
	if errors.Is(err, webmention.ErrNoEndpoint) {
		save(map[string]any{"status": model.OutgoingWebmentionNoEndpoint, "attempts": row.Attempts, "endpoint": "", "error": "", "local_failure_since": nil})
		return
	}
	if err == nil {
		now := time.Now()
		save(map[string]any{"status": model.OutgoingWebmentionSent, "attempts": row.Attempts, "endpoint": endpoint, "error": "", "sent_at": now, "local_failure_since": nil})
		return
	}
	var refused *webmention.EndpointStatusError
	final := row.Attempts >= maxOutgoingWebmentionAttempts ||
		(errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500 && !transientStatus(refused.Status))
	updates := map[string]any{"attempts": row.Attempts, "endpoint": endpoint, "error": err.Error(), "local_failure_since": since}
	if final {
		log.Printf("webmention from %s to %s failed after %d attempts: %v", row.Source, row.Target, row.Attempts, err)
		updates["status"] = model.OutgoingWebmentionFailed
	} else {
		updates["next_attempt_at"] = time.Now().Add(time.Duration(row.Attempts*row.Attempts) * 10 * time.Minute)
	}
	save(updates)
}

// sendWhenItsTurn posts the notification once the endpoint's server is
// free. A wait that runs out is this site's doing (its own queue), and
// only puts the notification off.
func sendWhenItsTurn(client *http.Client, endpoints *serverLocks, endpoint string, row *model.OutgoingWebmention) error {
	// Lock each actual POST destination, including 307/308 hops. Release
	// before the next hop so two opposite redirects cannot deadlock.
	direct := *client
	direct.Timeout = 0
	direct.Transport = requestTransport(func(req *http.Request) (*http.Response, error) {
		host := queueHost(req.URL.String())
		wait, stop := context.WithTimeout(req.Context(), endpointTurnWait)
		unlock, err := endpoints.lock(wait, host)
		stop()
		if err != nil {
			return nil, &egress.LocalError{Err: fmt.Errorf("waited too long for %s, busy with other notifications: %w", host, err)}
		}
		if !outgoingWebmentionCurrent(row) {
			unlock()
			return nil, errWebmentionPaused
		}
		ctx, cancel := context.WithTimeout(req.Context(), outgoingWebmentionTimeout)
		release := func() { cancel(); unlock() }
		resp, err := transportOf(client).RoundTrip(req.WithContext(ctx))
		if err != nil {
			release()
			return nil, err
		}
		resp.Body = &endpointResponse{ReadCloser: resp.Body, release: release}
		return resp, nil
	})
	return webmention.Send(context.Background(), &direct, endpoint, row.Source, row.Target)
}

type endpointResponse struct {
	io.ReadCloser
	release func()
}

func (r *endpointResponse) Close() error { defer r.release(); return r.ReadCloser.Close() }
