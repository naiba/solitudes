package router

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
)

// Followed feeds are read every half hour. A feed that fails is retried
// with a growing delay (up to a day); after three failures in a row its
// followers see it marked as failing.
const (
	feedPollInterval      = 30 * time.Minute
	feedMaxRetryDelay     = 24 * time.Hour
	feedFailuresUntilWarn = 3
)

// pollDueFeeds reads every followed feed whose time has come.
func pollDueFeeds(now time.Time) {
	// Each feed is read once per pass: one whose result could not be
	// written was still due and was fetched again at once, over and over.
	var handled []string
	// Each site's share of the pass (see queuePass).
	pass := newQueuePass()
	for !draining.Load() {
		var due []model.FeedSource
		query := solitudes.System.DB.Where("next_fetch_at <= ? AND EXISTS ("+eligibleFeedFollow+")", now)
		if len(handled) > 0 {
			query = query.Where("url NOT IN ?", handled)
		}
		query = leaveOutTiredSites(query, pass, "url")
		if err := query.Order("next_fetch_at").Limit(queueBatchSize).Find(&due).Error; err != nil {
			log.Printf("followed feeds: %v", err)
			return
		}
		if len(due) == 0 {
			return
		}
		// Feeds on several sites are read at once, each site's one after
		// the other (see runGroupsAtOnce).
		var bySite queueGroups[*model.FeedSource]
		full := false
		for i := range due {
			if len(handled) >= maxQueueRowsPerPass {
				full = true
				break
			}
			handled = append(handled, due[i].URL)
			bySite.add(queueHost(due[i].URL), &due[i])
		}
		skipped := bySite.run(feedPollConcurrency, pass, func(source *model.FeedSource) {
			pollFeed(source)
		})
		for _, source := range skipped {
			handled = withoutSkipped(handled, []string{source.URL})
		}
		if full {
			return
		}
	}
}

// pollFeed reads one feed. Its next read is counted from this read: from
// the start of the pass, a feed read late in a long pass (several
// sources timing out) was read again too early.
func pollFeed(source *model.FeedSource) {
	now := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = egress.WithRetryBudget(ctx)
	feed, final, etag, lastModified, _, err := fetchFeed(ctx, source.URL, source.ETag, source.LastModified)
	// The transport owns tunnel recovery. Retrying here multiplied three
	// connection attempts into six and bypassed its DNS failure boundary.
	// Validators belong to a single document. Clear them on a redirect
	// change even when an unconditional fetch fails. Never advance to a
	// different destination on a 304 alone. Retry at most once per poll.
	var destinations []string
	destination := ""
	// The response identifies its document even on a bad status, body or parse.
	for attempt := 0; ; attempt++ {
		destination = feedDestinationDigest(final)
		if destination == source.ProtectedDestination {
			break
		}
		destinations = append(destinations, final)
		if err != nil || feed != nil {
			break
		}
		if attempt != 0 {
			err = errors.New("feed returned 304 without a validator")
			break
		}
		feed, final, etag, lastModified, _, err = fetchFeed(ctx, source.URL, "", "")
	}
	// Fetch outside the lock. A completed poll or replacement subscription
	// owns a different snapshot, including after a failed or delayed request.
	if writeErr := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := model.LockFeedSource(tx, source.URL); err != nil {
			return err
		}
		var current bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM feed_sources WHERE url=? AND created_at=? AND next_fetch_at=? FOR UPDATE)", source.URL, source.CreatedAt, source.NextFetchAt).Row().Scan(&current); err != nil || !current {
			return err
		}
		readErr := err
		for _, address := range destinations {
			if repair := tx.Transaction(func(db *gorm.DB) error { return protectRedirectedFeedLinks(db, source.URL, address) }); repair != nil {
				err = outgoingDatabaseFailure(repair)
				break
			}
		}
		if err == nil && feed != nil {
			// Keep redirect repairs on import failure, but never publish partial
			// entries with a successful validator or advance a failed first read.
			err = tx.Transaction(func(db *gorm.DB) error {
				return storeFeedFromIn(db, source.URL, final, feed, now, source.LastFetchedAt == nil)
			})
			if !errors.Is(err, errFollowBlocked) {
				err = outgoingDatabaseFailure(err)
			}
		}
		if err != nil {
			// See outgoing_failures.go: this site's failures only put the read
			// off. Counted, a proxy outage marked every followed feed failing
			// and put its next read off by up to a day.
			kind := egress.FailureStage(err)
			var parse *feedParseError
			switch {
			case errors.Is(err, errFollowBlocked), errors.Is(err, errServerBlocked):
				// A block can arrive after the proxy returned a valid feed.
				kind = "policy"
			case errors.As(err, &parse):
				kind = "parse"
			case readErr == nil && egress.IsLocal(err):
				kind = "database"
			}
			putOff, since := takeLocalFailure(err, source.LocalFailureSince, now)
			if putOff {
				return saveFeedPoll(tx, source, map[string]any{"failure_kind": kind, "last_error": err.Error(), "next_fetch_at": now.Add(localFailureRetryDelay), "local_failure_since": since}, "")
			}
			failures := source.Failures + 1
			delay := feedPollInterval << min(failures, 6)
			if delay > feedMaxRetryDelay {
				delay = feedMaxRetryDelay
			}
			state := ""
			if failures >= feedFailuresUntilWarn {
				state = model.FollowStateFailing
			}
			return saveFeedPoll(tx, source, map[string]any{"failures": failures, "failure_kind": kind, "last_error": err.Error(), "next_fetch_at": now.Add(delay), "local_failure_since": since}, state)
		}
		updates := map[string]any{"failures": 0, "failure_kind": "", "last_error": "", "next_fetch_at": now.Add(feedPollInterval), "last_fetched_at": now,
			"protected_destination": destination, "e_tag": etag, "last_modified": lastModified, "local_failure_since": nil}
		if feed != nil && feed.Title != "" {
			updates["title"] = truncateRunes(feed.Title, 120)
		}
		return saveFeedPoll(tx, source, updates, model.FollowStateActive)
	}); writeErr != nil {
		log.Printf("saving feed poll: %T", writeErr)
	}
}

// Never show a warning or a recovery for a poll whose result didn't commit.
func saveFeedPoll(tx *gorm.DB, source *model.FeedSource, updates map[string]any, state string) error {
	result := tx.Model(source).Updates(updates)
	if result.Error != nil || result.RowsAffected == 0 || state == "" {
		return result.Error
	}
	follows := tx.Model(&model.FollowedSource{}).Where("target = ? AND kind = ?", source.URL, model.FollowKindFeed)
	if state == model.FollowStateActive {
		follows = follows.Where("state = ?", model.FollowStateFailing)
	}
	return follows.Updates(map[string]any{"state": state, "last_error": updates["last_error"]}).Error
}

const eligibleFeedFollow = "SELECT f.id FROM followed_sources f WHERE f.target=feed_sources.url AND f.kind='feed' AND f.state IN ('active','failing') AND " + activeFollowerCondition

// Never accept a feed URL from this form. Bringing the existing due date
// forward is atomic. An in-flight worker owns a date already in the past.
func refreshFeed(w http.ResponseWriter, r *http.Request) error {
	id, err := uuid.Parse(routeParam(r, "id"))
	if err != nil {
		return writeStatus(w, 404)
	}
	db := solitudes.System.DB.WithContext(r.Context())
	const available = "EXISTS (" + eligibleFeedFollow + " AND f.id=?)"
	// Concurrent requests can reach the row out of order. Evaluate the
	// clock again when PostgreSQL rechecks the row after a lock wait.
	result := db.Model(&model.FeedSource{}).Where("next_fetch_at > clock_timestamp() AND "+available, id).
		Update("next_fetch_at", gorm.Expr("clock_timestamp()"))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		// A subscription removed since the dashboard loaded has no worker
		// waiting for it. Only a real pending poll may be shown as queued.
		var count int64
		if err := db.Model(&model.FeedSource{}).Where(available, id).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return writeStatus(w, http.StatusNotFound)
		}
		return writeStatus(w, http.StatusConflict)
	}
	select {
	case feedWake <- struct{}{}:
	default:
	}
	return writeStatus(w, http.StatusAccepted)
}
