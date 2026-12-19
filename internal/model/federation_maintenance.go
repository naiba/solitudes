package model

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// Finished send records are kept long enough for the administrator to see
// what failed, then removed so the tables do not grow without bound.
const (
	failedDeliveryRetention     = 30 * 24 * time.Hour
	outgoingWebmentionRetention = 90 * 24 * time.Hour
	// unusedRemoteActorRetention is how long a remote account nothing here
	// refers to stays cached after it was last fetched.
	unusedRemoteActorRetention = 30 * 24 * time.Hour
)

// PruneFederationRecords removes abandoned fediverse deliveries and finished
// outgoing Webmentions except those still needed to withdraw links.
// Replies still depending on an expired Create cannot run independently.
func PruneFederationRecords(ctx context.Context, db *gorm.DB, now time.Time) (int64, error) {
	db = db.WithContext(ctx)
	deliveries, err := DiscardDeliveries(db, "failed AND updated_at <= ?", now.Add(-failedDeliveryRetention))
	if err != nil {
		return 0, err
	}
	// Sent rows are withdrawal receipts for old URLs while the content exists.
	mentions := db.Where("status <> ? AND updated_at <= ?", OutgoingWebmentionPending, now.Add(-outgoingWebmentionRetention)).
		Not(`(sent_at IS NOT NULL OR status = ?) AND (
  EXISTS (SELECT 1 FROM articles a WHERE a.id = outgoing_webmentions.article_id)
  OR EXISTS (SELECT 1 FROM comments c WHERE c.id = outgoing_webmentions.comment_id))`, OutgoingWebmentionSent).
		Delete(&OutgoingWebmention{})
	return deliveries + mentions.RowsAffected, mentions.Error
}

// DiscardedCreate distinguishes an abandoned parent from one delivered
// successfully. Keep digests until withdrawal or a replacement Create
// for that inbox, including copies rebuilt when the author regains publishing access.
type DiscardedCreate struct {
	ObjectDigest []byte `gorm:"primaryKey;type:bytea"`
	InboxDigest  []byte `gorm:"primaryKey;type:bytea"`
}

const discardedParentError = "Parent delivery discarded"

// DiscardDeliveries serializes the short maintenance write with queue edits.
// A recursive DELETE alone takes its snapshot before it waits for writers:
// an uncommitted child could escape both the recursion and the worker gate.
func DiscardDeliveries(db *gorm.DB, condition string, args ...any) (int64, error) {
	var result struct{ Removed int64 }
	err := db.Transaction(func(tx *gorm.DB) error {
		// Ordinary queue reads continue. Take a fresh snapshot after writers
		// and row lockers finish, before deleting any of their dependencies.
		if err := tx.Exec("LOCK TABLE fediverse_deliveries IN EXCLUSIVE MODE").Error; err != nil {
			return err
		}
		return tx.Raw(`WITH RECURSIVE removed AS (
 DELETE FROM fediverse_deliveries WHERE `+condition+` RETURNING id,activity,object_id,inbox
), discarded AS (
 INSERT INTO discarded_creates (object_digest,inbox_digest)
 SELECT sha256(convert_to(object_id,'UTF8')),sha256(convert_to(inbox,'UTF8')) FROM removed
 WHERE activity LIKE 'Create %' AND object_id<>'' ON CONFLICT DO NOTHING
), abandoned AS (
 SELECT id,object_id,inbox FROM removed WHERE activity LIKE 'Create %' AND object_id<>''
 UNION
 SELECT d.id,d.object_id,d.inbox FROM fediverse_deliveries d JOIN abandoned p
 ON d.inbox=p.inbox AND d.parent_object_id=p.object_id WHERE d.activity='Create Note' AND d.parent_object_id<>''
), stopped AS (
 UPDATE fediverse_deliveries SET failed=true,updated_at=clock_timestamp(),last_error='`+discardedParentError+`'
 WHERE NOT failed AND id IN (SELECT id FROM abandoned EXCEPT SELECT id FROM removed)
) SELECT count(*) AS removed FROM removed`, args...).Scan(&result).Error
	})
	return result.Removed, err
}

// Check after INSERT or a route/parent change, when the queue write lock
// excludes concurrent discards. Explicit retries remain an admin decision.
func CheckDeliveryParents(tx *gorm.DB, object string) error {
	// A descendant can arrive after its parent was stopped by the discard.
	// Only inherit that failure while it is active, never after a manual retry.
	return tx.Exec(`WITH RECURSIVE stopped AS (
 SELECT d.id,d.object_id,d.inbox FROM fediverse_deliveries d
 WHERE d.object_id=? AND d.activity='Create Note' AND NOT d.failed AND d.parent_object_id<>''
 AND (EXISTS (SELECT 1 FROM discarded_creates c WHERE c.object_digest=sha256(convert_to(d.parent_object_id,'UTF8'))
 AND c.inbox_digest=sha256(convert_to(d.inbox,'UTF8')))
 OR EXISTS (SELECT 1 FROM fediverse_deliveries p WHERE p.object_id=d.parent_object_id AND p.inbox=d.inbox
 AND p.activity='Create Note' AND p.failed AND p.last_error=?))
 UNION
 SELECT d.id,d.object_id,d.inbox FROM fediverse_deliveries d JOIN stopped p
 ON d.inbox=p.inbox AND d.parent_object_id=p.object_id WHERE d.activity='Create Note' AND d.parent_object_id<>''
) UPDATE fediverse_deliveries SET failed=true,updated_at=clock_timestamp(),last_error=?
 WHERE NOT failed AND id IN (SELECT id FROM stopped)`, object, discardedParentError, discardedParentError).Error
}

// PruneUnusedRemoteActors removes cached remote accounts that nothing here
// refers to: every account whose signature was ever checked (a relay, a
// stray Delete) was kept for good. One still sending is fetched again.
// Kept: followers, followed accounts, authors of followed posts and of
// fediverse replies, senders of reactions, blocked accounts, and the
// people of private conversations and past recipients still needed to
// route a public withdrawal after their original comment is gone.
//
// It returns the pictures of the accounts removed, for the caller to
// forget: their cached copies stayed after the accounts went.
func PruneUnusedRemoteActors(ctx context.Context, db *gorm.DB, now time.Time) ([]string, error) {
	// The people named in private conversations are listed once: looked
	// up for each cached account, every followed post was read again.
	var icons []string
	err := db.WithContext(ctx).Raw(`WITH named AS (
			SELECT unnest(string_to_array(addressees, ' ')) AS id FROM remote_posts WHERE addressees <> ''
			UNION SELECT unnest(string_to_array(direct_to, ' ')) FROM comments WHERE direct_to <> ''
   UNION SELECT unnest(string_to_array(private_to, ' ')) FROM comments WHERE private_to <> ''
   UNION SELECT unnest(recipients) FROM delivered_notes
   UNION SELECT unnest(named_recipients) FROM fediverse_deliveries WHERE named_recipients IS NOT NULL)
		DELETE FROM remote_actors a WHERE a.fetched_at < ?
		AND NOT EXISTS (SELECT 1 FROM named WHERE named.id = a.id)
		AND NOT EXISTS (SELECT 1 FROM fediverse_followers f WHERE f.actor_id = a.id)
		AND NOT EXISTS (SELECT 1 FROM followed_sources f WHERE f.target = a.id)
		AND NOT EXISTS (SELECT 1 FROM remote_posts p WHERE p.author_id = a.id)
		AND NOT EXISTS (SELECT 1 FROM comments c WHERE c.remote_author_url <> '' AND c.remote_author_url = a.id)
		AND NOT EXISTS (SELECT 1 FROM webmentions w WHERE w.remote_actor_id = a.id)
		AND NOT EXISTS (SELECT 1 FROM fediverse_blocks b WHERE b.target = a.id)
		RETURNING a.icon`, now.Add(-unusedRemoteActorRetention)).Scan(&icons).Error
	return icons, err
}
