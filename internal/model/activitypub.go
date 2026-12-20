package model

import (
	"time"

	"github.com/lib/pq"
)

// ActorKey is the RSA key pair an ActivityPub actor signs its requests with.
// AccountID is empty for the instance actor, which signs fetches of remote
// documents on behalf of the whole site (servers with authorized fetch
// refuse unsigned GET requests).
type ActorKey struct {
	AccountID     string `gorm:"primaryKey"`
	PublicKeyPEM  string `gorm:"type:text;not null"`
	PrivateKeyPEM string `gorm:"type:text;not null" json:"-"`
	CreatedAt     time.Time
}

// FediverseFollower is a remote actor that follows a local account.
type FediverseFollower struct {
	Pending   bool     `gorm:"not null;default:false"`
	AccountID string   `gorm:"type:uuid;primaryKey"`
	Account   *Account `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	// ActorID has an index of its own: the primary key starts with the
	// member, and a remote account's follows (on its deletion, a block)
	// were found by reading every follower.
	ActorID     string `gorm:"primaryKey;index"`
	Inbox       string `gorm:"not null"`
	SharedInbox string
	// FollowID is the id of the Follow activity, named again when the
	// administrator removes the follower (Reject) so the remote server can
	// find the follow.
	FollowID  string `gorm:"not null;default:''"`
	CreatedAt time.Time
}

// RemoteActor caches the public profile and key of a remote actor. The key is
// refetched when a signature fails, since servers rotate keys.
type RemoteActor struct {
	Emojis            string
	ID                string `gorm:"primaryKey"`
	KeyID             string `gorm:"index"`
	PublicKeyPEM      string `gorm:"type:text"`
	Inbox             string
	SharedInbox       string
	PreferredUsername string
	Name              string
	URL               string
	Icon              string
	// Followers is the actor's followers collection: a post addressed to it
	// is followers-only.
	Followers string
	// Quote policies may separately allow people followed by this actor.
	Following string
	FetchedAt time.Time
}

// FediverseDelivery is one signed POST waiting to reach a remote inbox. The
// queue is in the database so deliveries survive a restart.
type FediverseDelivery struct {
	ID string `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	// AccountID was text, unlike the account ids it holds: the admin list
	// joined accounts through a cast, and no key kept it to real accounts.
	AccountID string   `gorm:"type:uuid;not null;index"`
	Account   *Account `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	Inbox     string   `gorm:"not null"`
	Payload   string   `gorm:"type:text;not null"`
	// NamedRecipients records the actors addressed via this particular inbox.
	// The shared payload alone cannot distinguish a completed copy from a move.
	NamedRecipients pq.StringArray `gorm:"type:text[]"`
	// A forwarded copy belongs to the original follow, even after a refollow.
	ForwardFollowID string
	// Activity names what is delivered, such as "Update Person" (a profile
	// change) or "Create Note", so the author can be told which of their
	// content another server refused.
	Activity string `gorm:"size:64;not null;default:''"`
	// ObjectID is the id of the object the activity carries (a comment, an
	// article, the post a like names), so the admin can tell whether a
	// member's reply reached the server it answers. Activity and ObjectID
	// key the queue's rules (withdrawals, order, what a paused account may
	// send): see activitypub.DeliveryKey.
	// Remote Follow ids can exceed the B-tree key limit. Only equality is needed.
	ObjectID string `gorm:"not null;default:'';index:idx_delivery_object_hash,type:hash"`
	// ParentObjectID follows the serialized inReplyTo across queue rewrites.
	ParentObjectID string `gorm:"not null;default:''"`
	Attempts       int    `gorm:"not null;default:0"`
	// The worker reads the deliveries still due (idx_fediverse_deliveries_due)
	// and the cleanup the failed ones (idx_fediverse_deliveries_failed_at);
	// their queries write "failed" without a parameter, so the partial
	// indexes also serve cached statement plans.
	NextAttemptAt time.Time `gorm:"not null;index:idx_fediverse_deliveries_due,where:NOT failed"`
	CreatedAt     time.Time
	// Failed marks a delivery the worker gave up on (refused, or still
	// failing after the last retry). It stays for the administrator to retry
	// or discard for 30 days. The worker skips it.
	Failed bool `gorm:"not null;default:false"`
	// HeldForParent preserves an accepted private follow-up while an ancestor is hidden.
	HeldForParent bool `gorm:"not null;default:false"`
	LastStatus    int  `gorm:"not null;default:0"`
	// LocalFailureSince is when this work first failed on this site's
	// side (its outgoing proxy or resolver), while it still does: such
	// failures only put it off, until localFailureGrace has passed (see
	// router/outgoing_failures.go).
	LocalFailureSince *time.Time
	LastError         string    `gorm:"type:text"`
	UpdatedAt         time.Time `gorm:"index:idx_fediverse_deliveries_failed_at,where:failed"`
}

// Fediverse block kinds: a whole server (by host name) or one remote actor.
const (
	FediverseBlockDomain = "domain"
	FediverseBlockActor  = "actor"
)

// FediverseBlock stops a server or an actor: its activities and Webmentions
// are refused. A blocked actor may receive a Reject ending its follow,
// but a blocked server receives no deliveries.
type FediverseBlock struct {
	ID        string `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	Kind      string `gorm:"type:varchar(16);not null"`
	Target    string `gorm:"not null;uniqueIndex"`
	Reason    string
	CreatedAt time.Time
	// CleanedAt is when what the blocked server or account already had
	// here (follows, queued deliveries, followed posts) was removed; nil
	// until then. The cleanup runs after the block is saved and can fail:
	// a block saved without it was never cleaned up, and the server it
	// blocked kept receiving public posts. It is run again until it
	// succeeds (see cleanUpAfterBlocks).
	CleanedAt *time.Time
}

// DeliveredNote tracks named public post and reply recipients from POST through withdrawal.
// Each attempt has its own ID. A failed attempt releases only its record.
// A parent's removal can change the audience before this generation is withdrawn.
type DeliveredNote struct {
	DeliveryID string         `gorm:"type:uuid;primaryKey"`
	AccountID  string         `gorm:"type:uuid;not null;index"`
	Account    *Account       `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	ObjectID   string         `gorm:"not null;index:idx_delivered_note_object,type:hash"`
	Recipients pq.StringArray `gorm:"type:text[];not null"`
}
