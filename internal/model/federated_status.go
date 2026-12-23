package model

import (
	"time"

	"github.com/lib/pq"
)

// FederatedStatus is addressed to a fixed set of followers. Keeping it out
// of articles prevents an index, export or feed from listing a restricted post.
type FederatedStatus struct {
	ID        string   `gorm:"type:uuid;primaryKey"`
	AccountID string   `gorm:"type:uuid;not null;index"`
	Account   *Account `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	Audience  string
	Body      string
	Warning   string
	Markdown  bool `gorm:"not null;default:false"`
	Poll
	OutgoingQuote
	// Published quotes keep their own audience when permission changes.
	// An earlier pending or declined submission was only a private draft.
	QuotePublished bool `gorm:"not null;default:false"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// OutgoingQuote stores the consent for one remote object. Never copy its body into local content.
type OutgoingQuote struct {
	Quote              string `gorm:"index"`
	QuoteAuthor        string
	QuoteAuthorization string `gorm:"index"`
	Rejected           bool   `gorm:"not null;default:false"`
}

// Poll holds the public tally. Voter identifiers stay in separate tables
// and must never travel with the article or the federated status.
type Poll struct {
	Multiple       bool
	Voters         int64
	Choices        pq.StringArray `gorm:"type:text[]"`
	Counts         pq.Int64Array  `gorm:"type:bigint[]"`
	EndsAt         *time.Time     // nil for an open-ended poll
	LastVote       time.Time      `gorm:"-"`
	PublicQuestion string         `gorm:"-" json:",omitempty"` // Only the article's JSON poll stores a searchable excerpt.
}

// A plain status embeds a zero Poll. Only the options distinguish it
// from a Question without an endTime.
func (p *Poll) HasChoices() bool {
	return p != nil && len(p.Choices) >= 2
}

func (p *Poll) Open() bool {
	return p.HasChoices() && (p.EndsAt == nil || time.Now().Before(*p.EndsAt))
}

// A local ballot has no remote object id. A remote Note can count once,
// even if it is replayed with a different option or parent.
type NoteVote struct {
	ArticleID string   `gorm:"type:uuid;primaryKey"`
	Article   *Article `gorm:"constraint:OnDelete:CASCADE"`
	Voter     string   `gorm:"primaryKey"`
	Choice    int      `gorm:"primaryKey;autoIncrement:false"`
	ObjectID  *string  `gorm:"uniqueIndex"`
}

type StatusRecipient struct {
	StatusID string           `gorm:"type:uuid;primaryKey"`
	Status   *FederatedStatus `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	ActorID  string           `gorm:"primaryKey;index"`
	FollowID string
	Inbox    string
}

type PollVote struct {
	StatusID string           `gorm:"type:uuid;primaryKey"`
	Status   *FederatedStatus `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	ActorID  string           `gorm:"primaryKey"`
	ObjectID string           `gorm:"uniqueIndex;not null"`
	Choice   int              `gorm:"primaryKey;autoIncrement:false"`
}

func (p OutgoingQuote) AwaitingApproval() bool {
	return p.Quote != "" && p.QuoteAuthorization == "" && !p.Rejected
}

// A ballot is private to the voter. Repeated submissions cannot enqueue a
// second set of votes, even while the first delivery is still in flight.
type RemoteBallot struct {
	// A link vote keeps its original, public-only grant after a promotion.
	FromLink  bool        `gorm:"not null;default:false"`
	AccountID string      `gorm:"type:uuid;primaryKey"`
	Account   *Account    `gorm:"constraint:OnDelete:CASCADE"`
	PostID    string      `gorm:"type:uuid;primaryKey"`
	Post      *RemotePost `gorm:"constraint:OnDelete:CASCADE"`
	CreatedAt time.Time
}

// A quote grant binds one remote post to one publication generation. A
// terminal decision survives replays of either the request or the quote.
type QuoteGrant struct {
	ArticleVersion uint
	Public         bool `gorm:"not null;default:false"`
	PublicRevision *time.Time
	ID             string   `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID      string   `gorm:"type:uuid;not null;index"`
	Account        *Account `gorm:"constraint:OnDelete:CASCADE"`
	RequestKey     string   `gorm:"uniqueIndex;size:64"`
	QuoteKey       string   `gorm:"uniqueIndex;size:64"`
	RequestID      string
	Actor          string `gorm:"index"`
	Inbox          string
	Target         string `gorm:"index"`
	Quote          string
	Excerpt        string
	State          string
	CreatedAt      time.Time
}

// ReaderPollAccess authorizes just one public Question. A recipient row
// would also grant timeline access and could expose a later private edit.
type ReaderPollAccess struct {
	AccountID string      `gorm:"type:uuid;primaryKey"`
	Account   *Account    `gorm:"constraint:OnDelete:CASCADE"`
	PostID    string      `gorm:"type:uuid;primaryKey"`
	Post      *RemotePost `gorm:"constraint:OnDelete:CASCADE"`
}
