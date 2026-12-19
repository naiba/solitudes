package router

import (
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
)

// Outgoing work fails either on this site's side (its outgoing proxy or
// resolver, see egress.IsLocal; reading its own key) or on the other
// server's. A failure on this site's side says nothing of the other
// server: it only puts the work off by localFailureRetryDelay, counting no
// attempt, removing and failing nothing. Counted against the other side, a
// proxy outage of half an hour deleted the Webmentions waiting to be
// checked, and longer ones failed deliveries, sent Webmentions and feeds.
//
// Without an end, though, a proxy that never comes back, or one refusing a
// destination for good (an ACL), kept such work forever: past
// localFailureGrace after the work first failed this way, its failures
// count as the other side's again. Each queue keeps when its work first
// failed on this site's side (LocalFailureSince) and clears it on any
// other result.
//
// The paths: deliveries (deliverActivity), Webmentions checked
// (verifyWebmention) and sent (sendOutgoingWebmention), deferred mentions
// (deferMention), feeds (pollFeed)
// and discussions (fetchPendingThreads) follow this rule. The inbox
// returns 503 for local failures. The image proxy can still serve cached
// content (200) or report a known missing image (404). Otherwise a local
// fetch failure returns 503 without recording a remote failure.
const (
	localFailureRetryDelay = 5 * time.Minute
	localFailureGrace      = 72 * time.Hour
)

// takeLocalFailure decides how a failure of queued work counts. since is
// when the work first failed on this site's side, nil if its last result
// was anything else. putOff reports that the failure only puts the work
// off; newSince is the value to store with the work.
func takeLocalFailure(err error, since *time.Time, now time.Time) (putOff bool, newSince *time.Time) {
	if err == nil || !egress.IsLocal(err) {
		return false, nil
	}
	if since == nil {
		since = &now
	}
	return now.Sub(*since) < localFailureGrace, since
}

// Work queued again (retried by an administrator, sent again, notified
// again) starts over: from its first attempt, with a fresh grace. Every
// path that queues work again uses these. Kept from the work's last
// failures, a retry after the proxy was mended counted the first failure
// of this site's proxy against the server, and gave its whole queue up.

// deliveryRestart sends a delivery again.
func deliveryRestart() map[string]any {
	return map[string]any{"failed": false, "attempts": 0, "next_attempt_at": time.Now(), "local_failure_since": nil}
}

// outgoingWebmentionRestart sends a Webmention again.
func outgoingWebmentionRestart() map[string]any {
	return map[string]any{"status": model.OutgoingWebmentionPending, "attempts": 0, "error": "", "next_attempt_at": time.Now(), "local_failure_since": nil}
}

// webmentionRecheck checks a received Webmention again.
func webmentionRecheck() map[string]any {
	return map[string]any{"needs_check": true, "attempts": 0, "next_check_at": time.Now(), "local_failure_since": nil}
}

// refusedAsData reports a database error about the data given to it
// (SQLSTATE class 22: text with a NUL character, a value too long, an id
// that is no uuid). The same data is refused at every try.
func refusedAsData(err error) bool {
	var database *pgconn.PgError
	return errors.As(err, &database) && strings.HasPrefix(database.Code, "22")
}

// outgoingDatabaseFailure classes a database error met while doing
// outgoing work: this site's failure (a lost connection, a lock timeout),
// except what the database refuses as data, which came from the other
// side and is refused again at every try. Taken for this site's, a feed
// entry with a NUL character had its feed read again every five minutes
// for three days; returned bare, a database hiccup while looking up a
// sender answered the inbox 401, and the activity was dropped as forged.
func outgoingDatabaseFailure(err error) error {
	if err == nil || refusedAsData(err) {
		return err
	}
	return &egress.LocalError{Err: err}
}
