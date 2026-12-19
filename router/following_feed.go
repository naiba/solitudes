package router

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/url"
	"time"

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

func runFeedPoller() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		// Without an outgoing proxy nothing is fetched (it would reveal the
		// server's address); the feeds wait.
		if egress.Configured() {
			pollDueFeeds(time.Now())
		}
		<-ticker.C
	}
}

// pollDueFeeds reads every followed feed whose time has come.
func pollDueFeeds(now time.Time) {
	// Each feed is read once per pass: one whose result could not be
	// written was still due and was fetched again at once, over and over.
	var handled []string
	// Each site's share of the pass (see queuePass).
	pass := newQueuePass()
	for {
		var due []model.FeedSource
		query := solitudes.System.DB.Where("next_fetch_at <= ? AND EXISTS (SELECT 1 FROM followed_sources f WHERE f.target = feed_sources.url AND f.kind='feed' AND f.state IN ('active','failing') AND "+activeFollowerCondition+")", now)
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
	feed, final, etag, lastModified, _, err := fetchFeed(ctx, source.URL, source.ETag, source.LastModified)
	// Retry only a broken GET before response headers. Status, policy,
	// certificate and parsing failures keep their original attribution.
	var request *url.Error
	var connection *net.OpError
	repeated := ctx.Err() == nil && errors.As(err, &request) && !errors.Is(err, egress.ErrNoProxy) &&
		(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || request.Timeout() || errors.As(err, &connection))
	if repeated {
		feed, final, etag, lastModified, _, err = fetchFeed(ctx, source.URL, source.ETag, source.LastModified)
	}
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
		if repeated || attempt != 0 {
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
			putOff, since := takeLocalFailure(err, source.LocalFailureSince, now)
			if putOff {
				return saveFeedPoll(tx, source, map[string]any{"last_error": err.Error(), "next_fetch_at": now.Add(localFailureRetryDelay), "local_failure_since": since}, "")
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
			return saveFeedPoll(tx, source, map[string]any{"failures": failures, "last_error": err.Error(), "next_fetch_at": now.Add(delay), "local_failure_since": since}, state)
		}
		updates := map[string]any{"failures": 0, "last_error": "", "next_fetch_at": now.Add(feedPollInterval), "last_fetched_at": now,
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
