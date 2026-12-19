package router

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
)

// Process counters contain no request URLs, identity data or provider errors.
// Count each exchange once, even when the delivery queue later retries it.
type runtimeCounters struct {
	Delivered, Deferred, Rejected                           int64
	DeliveryTime                                            time.Duration
	Verified, Malformed, BadSignature, KeyUnavailable       int64
	IdentityVerified, ProviderUnavailable, IdentityRejected int64
}

var operations struct {
	sync.Mutex
	samples runtimeCounters
}

func operationSnapshot() runtimeCounters {
	operations.Lock()
	defer operations.Unlock()
	return operations.samples
}

func countOperation(counter *int64) {
	operations.Lock()
	*counter++
	operations.Unlock()
}

func recordDelivery(elapsed time.Duration, ok, deferred bool) {
	operations.Lock()
	defer operations.Unlock()
	c := &operations.samples
	c.DeliveryTime += elapsed
	switch {
	case ok:
		c.Delivered++
	case deferred:
		c.Deferred++
	default:
		c.Rejected++
	}
}

func (c runtimeCounters) DeliverySummary() string {
	n := c.Delivered + c.Deferred + c.Rejected
	if n == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%% · %d ms", 100*float64(c.Delivered)/float64(n), (c.DeliveryTime / time.Duration(n)).Milliseconds())
}

type feedHealth struct {
	Host       string
	Failures   int
	Deferred   bool
	Last, Next string
}

type runtimeHealth struct {
	runtimeCounters
	Proxy, Available                       bool
	TunnelOK, TunnelFail, DNSOK, DNSFail   string
	Pending, Failed, Resolving, Unresolved int64
	Feeds                                  []feedHealth
}

func observationTime(unix int64) string {
	if unix == 0 {
		return "—"
	}
	return time.Unix(unix, 0).UTC().Format("01-02 15:04:05")
}

func readRuntimeHealth(ctx context.Context) runtimeHealth {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	configured, tok, tfail, dok, dfail := egress.LastObservations()
	h := runtimeHealth{runtimeCounters: operationSnapshot(), Proxy: configured,
		TunnelOK: observationTime(tok), TunnelFail: observationTime(tfail), DNSOK: observationTime(dok), DNSFail: observationTime(dfail)}
	db := solitudes.System.DB.WithContext(ctx)
	if err := db.Raw(`SELECT count(*) FILTER (WHERE NOT failed), count(*) FILTER (WHERE failed)
		FROM fediverse_deliveries`).Row().Scan(&h.Pending, &h.Failed); err != nil {
		return h
	}
	if err := db.Raw(`SELECT coalesce(sum(CASE WHEN jsonb_typeof(mention_retries)='array' THEN jsonb_array_length(mention_retries) END),0),
		coalesce(sum(mention_failures),0) FROM articles WHERE mention_next_attempt_at IS NOT NULL OR mention_failures>0`).Row().Scan(&h.Resolving, &h.Unresolved); err != nil {
		return h
	}
	// Only pass host names to the template. Paths, queries and raw errors
	// can all contain private subscription credentials.
	var sources []model.FeedSource
	if err := db.Select("url, last_fetched_at, next_fetch_at, failures, local_failure_since").
		Where("EXISTS (SELECT 1 FROM followed_sources f WHERE f.target=feed_sources.url AND f.kind=?)", model.FollowKindFeed).
		Order("failures DESC, local_failure_since NULLS LAST, next_fetch_at, url").Limit(10).Find(&sources).Error; err != nil {
		return h
	}
	for _, src := range sources {
		f := feedHealth{Host: inboxHost(src.URL), Failures: int(src.Failures), Deferred: src.LocalFailureSince != nil, Last: "—", Next: observationTime(src.NextFetchAt.Unix())}
		if src.LastFetchedAt != nil {
			f.Last = observationTime(src.LastFetchedAt.Unix())
		}
		h.Feeds = append(h.Feeds, f)
	}
	h.Available = true
	return h
}
