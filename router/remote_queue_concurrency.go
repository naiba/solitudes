package router

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// The queues that fetch from or post to other sites work on several sites
// at once. One request at a time, a slow or silent site held everything
// behind it for its whole timeout: 200 inboxes answering in 100 ms took
// over 24 seconds, and a few hundred slow feeds did not fit in the half
// hour between polls. Each queue serializes top-level jobs per host.
// A discussion job can fetch several replies concurrently.
var (
	deliveryConcurrency           = 8
	webmentionCheckConcurrency    = 4
	outgoingWebmentionConcurrency = 4
	feedPollConcurrency           = 4
	threadFetchConcurrency        = 4
	// threadReplyFetchConcurrency is how many replies of one discussion
	// are fetched at once.
	threadReplyFetchConcurrency = 4
)

// queueBatchSize is how many due rows a queue reads at a time, enough to
// keep its workers busy.
const queueBatchSize = 50

// queueHostBudget is the time one site's work may take in a pass of a
// queue, across the pass's batches (see queuePass); what is left waits for
// the next pass, still in order. A site answering every request slowly,
// just within the timeout, held each batch for its whole list: 50
// Webmentions from one such site took a pass over twelve minutes, and
// every other site waited behind it.
var queueHostBudget = time.Minute

// queuePass is one pass of a queue: the time each site has taken in it.
// Counted per batch, a site answering every request slowly took a share
// of each batch, a pass of 40 batches took forty minutes, and its later
// rows, given a new share, went before the ones left from the batch
// before. Later batches leave out the sites past their share (see
// exhausted), and the rows a site did not get to are not counted as
// handled: they wait for the next pass, in order, without taking places
// of the pass's other sites.
type queuePass struct {
	mu    sync.Mutex
	spent map[string]time.Duration
}

func newQueuePass() *queuePass { return &queuePass{spent: map[string]time.Duration{}} }

func (p *queuePass) took(host string, spent time.Duration) {
	p.mu.Lock()
	p.spent[host] += spent
	p.mu.Unlock()
}

// over reports whether a site has taken its share of the pass.
func (p *queuePass) over(host string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return queueHostBudget > 0 && p.spent[host] >= queueHostBudget
}

// exhausted lists the sites past their share, for the next batch's query
// to leave out (see queueHostSQL).
func (p *queuePass) exhausted() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var hosts []string
	for host, spent := range p.spent {
		if queueHostBudget > 0 && spent >= queueHostBudget {
			hosts = append(hosts, host)
		}
	}
	sort.Strings(hosts)
	return hosts
}

// queueHost is the site an address belongs to, the key queues group their
// work by.
func queueHost(address string) string {
	// Keep escaped host bytes intact, just as the queue query does.
	_, authority, ok := strings.Cut(address, "://")
	if !ok {
		return address
	}
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	// Host budgets and endpoint locks must agree across DNS and port aliases.
	host := strings.ToLower(authority[strings.LastIndexByte(authority, '@')+1:])
	if strings.HasPrefix(strings.ToLower(address), "https://") {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	if i := strings.LastIndexByte(host, ':'); i > strings.LastIndexByte(host, ']') {
		return strings.TrimRight(host[:i], ".") + host[i:]
	}
	return strings.TrimRight(host, ".")
}

// queueHostSQL reads, in SQL, the site of an address column as queueHost
// does: the part after "//", up to a path, query or fragment, lowercased.
// Keep escapes intact and strip userinfo when grouping queued URLs.
// The query and fragment marks are chr(63) and chr(35): gorm takes every
// "?" in a condition for a placeholder, a quoted one too.
func queueHostSQL(column string) string {
	authority := "regexp_replace(lower(split_part(split_part(split_part(" + column + ", '/', 3), chr(63), 1), chr(35), 1)), '^.*@', '')"
	return "regexp_replace(regexp_replace(" + authority + ", CASE WHEN lower(split_part(" + column + ",':',1))='https' THEN ':443$' ELSE ':80$' END, ''),'[.]+(:[0-9]+){0,1}$', '\\1')"
}

// leaveOutTiredSites adds to a queue's query the condition leaving out the
// sites past their share of the pass.
func leaveOutTiredSites(query *gorm.DB, pass *queuePass, column string) *gorm.DB {
	if hosts := pass.exhausted(); len(hosts) > 0 {
		return query.Where(queueHostSQL(column)+" NOT IN ?", hosts)
	}
	return query
}

// withoutSkipped removes from a pass's handled rows the ones a site past
// its share did not get to (see queuePass).
func withoutSkipped(handled []string, skipped []string) []string {
	if len(skipped) == 0 {
		return handled
	}
	left := make(map[string]bool, len(skipped))
	for _, id := range skipped {
		left[id] = true
	}
	kept := handled[:0]
	for _, id := range handled {
		if !left[id] {
			kept = append(kept, id)
		}
	}
	return kept
}

// runGroupsAtOnce runs the work of up to limit groups at once. The items
// of one group run one after the other in the given order, until the
// group's site has taken its share of the pass; it returns the items not
// started, in order.
func runGroupsAtOnce[T any](groups []string, items map[string][]T, limit int, pass *queuePass, run func(T)) []T {
	slots := make(chan struct{}, max(limit, 1))
	var wait sync.WaitGroup
	left := make([][]T, len(groups))
	for i, group := range groups {
		if draining.Load() {
			break
		}
		work := items[group]
		slots <- struct{}{}
		wait.Add(1)
		go func() {
			defer func() {
				<-slots
				wait.Done()
			}()
			defer recoverWorker("remote queue")
			for j, item := range work {
				if draining.Load() {
					return
				}
				if pass.over(group) {
					// Past its share before this batch, the site should have
					// been left out by the query (queueHostSQL did not read
					// its address as queueHost does): its rows stay handled,
					// or the pass would read them again and again.
					if j == 0 {
						return
					}
					left[i] = work[j:]
					return
				}
				if !runRemoteJob(func() {
					// Waiting for another queue's slot is not time spent on this host.
					started := time.Now()
					run(item)
					pass.took(group, time.Since(started))
				}) {
					return
				}
			}
		}()
	}
	wait.Wait()
	var skipped []T
	for _, items := range left {
		skipped = append(skipped, items...)
	}
	return skipped
}

// serverLocks lets one request at a time go to each server, for requests
// grouped by something else (see sendDueWebmentions).
//
// A turn is a one-place channel, so waiting for it ends with the caller's
// context. With a sync.Mutex the wait ignored the deadline: the last in
// line got its turn out of time, and its request failed at once.
type serverLocks struct {
	mu    sync.Mutex
	turns map[string]chan struct{}
}

// lock waits for the server's turn, until ctx ends; the returned function
// ends the turn.
func (s *serverLocks) lock(ctx context.Context, host string) (func(), error) {
	s.mu.Lock()
	if s.turns == nil {
		s.turns = map[string]chan struct{}{}
	}
	turn, ok := s.turns[host]
	if !ok {
		turn = make(chan struct{}, 1)
		s.turns[host] = turn
	}
	s.mu.Unlock()
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// queueGroups collects items by key, keeping the order of first appearance.
type queueGroups[T any] struct {
	keys  []string
	items map[string][]T
}

func (g *queueGroups[T]) add(key string, item T) {
	if g.items == nil {
		g.items = map[string][]T{}
	}
	if _, listed := g.items[key]; !listed {
		g.keys = append(g.keys, key)
	}
	g.items[key] = append(g.items[key], item)
}

// run works through the groups, up to limit at once, each until its site
// has taken its share of the pass. It returns the items not started.
func (g *queueGroups[T]) run(limit int, pass *queuePass, work func(T)) []T {
	return runGroupsAtOnce(g.keys, g.items, limit, pass, work)
}
