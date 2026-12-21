package model

import (
	"time"

	"github.com/lib/pq"
)

type Role string

const (
	RoleAdmin  Role = "admin"
	RoleEditor Role = "editor"
	RoleUser   Role = "user"
)

func (r Role) CanPublish() bool { return r == RoleAdmin || r == RoleEditor }
func (r Role) IsAdmin() bool    { return r == RoleAdmin }

// MaxBioRunes bounds the profile introduction (Account.Bio).
const MaxBioRunes = 5000

// Account is the sole persisted login identity and credential source.
type Account struct {
	// NULL uses the defaults. An empty array is an explicit opt-out.
	NotificationChannels  pq.StringArray `gorm:"type:text[]" json:"-"`
	NotificationLanguage  string         `json:"-"`
	TelegramChatID        *int64         `gorm:"uniqueIndex:idx_notification_chat" json:"-"`
	TelegramBotHash       string         `json:"-"`
	TelegramBoundAt       *time.Time     `json:"-"`
	TelegramLinkHash      *string        `gorm:"uniqueIndex:idx_notification_link" json:"-"`
	TelegramLinkExpiresAt *time.Time     `json:"-"`
	// Only keys from the private notification list, never message text.
	SeenNotifications pq.StringArray `gorm:"type:text[]" json:"-"`
	QuotePolicy       string         `gorm:"not null;default:public" json:"-"`
	// Column defaults also apply when adding these settings to existing
	// accounts. Later migrations must preserve each author's opt-outs.
	PublicFollows    bool           `gorm:"not null;default:true" json:"-"`
	AllowFeaturing   bool           `gorm:"not null;default:true" json:"-"`
	FeaturedTags     pq.StringArray `gorm:"type:text[]" json:"-"`
	FeaturedAccounts pq.StringArray `gorm:"type:text[]" json:"-"`
	ApproveFollowers bool           `gorm:"not null;default:false" json:"-"`
	MutedActors      pq.StringArray `gorm:"type:text[]" json:"-"`
	BlockedActors    pq.StringArray `gorm:"type:text[]" json:"-"`
	FollowNotes      bool           `gorm:"not null;default:false" json:"-"`
	FollowedTags     pq.StringArray `gorm:"type:text[]" json:"-"`
	Aliases          pq.StringArray `gorm:"type:text[]" json:"-"`
	MovedTo          string         `json:"-"`

	ID       string `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()" json:"id"`
	Email    string `gorm:"uniqueIndex;not null" json:"email"`
	Nickname string `gorm:"not null" json:"nickname"`
	// Bio is the profile introduction ("个人简介"), Markdown. The profile page
	// shows it whole; author cards and the reader circle show its first
	// paragraph. An author's actor includes it as HTML.
	Bio string `gorm:"type:text" json:"bio,omitempty"`
	// ReaderIdentity marks automatic provisioning after verification.
	// A demoted publisher may have a handle but remains suspended.
	ReaderIdentity bool `gorm:"not null;default:false" json:"-"`
	// Old handles still resolve to the same account after a rename.
	PreviousUsernames pq.StringArray `gorm:"type:text[]" json:"-"`
	// Readers keep their assigned handle. Authors may choose a new one.
	Username *string `gorm:"uniqueIndex;default:NULL" json:"username,omitempty"`
	// Links are the owner's other profiles, one URL per line, published with
	// rel="me" so other sites can verify the identity.
	Links string `gorm:"type:text" json:"-"`
	// FederationPausedAt is set while an author who had a fediverse
	// account cannot publish any more (their role was lowered, or the account
	// was disabled): the account is shown as suspended to other servers, and
	// comes back with its followers when the author may publish again.
	FederationPausedAt *time.Time `json:"-"`
	// Accounts participate in the reader circle unless they opt out.
	DirectoryHidden bool       `gorm:"not null;default:false" json:"-"`
	PasswordHash    string     `json:"-"`
	Role            Role       `gorm:"not null;default:user" json:"role"`
	EmailVerifiedAt *time.Time `json:"email_verified_at,omitempty"`
	// PendingEmail is a new address waiting for its owner to confirm it
	// (see EmailAction.Email). Email, its verification and signing in stay
	// as they are until then: changed at once, the account was unverified,
	// and its owner locked out, until the new address was confirmed.
	PendingEmail string     `gorm:"not null;default:'';index:idx_accounts_pending_email,where:pending_email <> ''" json:"-"`
	DisabledAt   *time.Time `json:"-"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"-"`
}

type LoginSession struct {
	ID        string    `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID string    `gorm:"type:uuid;not null;index"`
	TokenHash string    `gorm:"size:64;uniqueIndex;not null"`
	ExpiresAt time.Time `gorm:"not null;index"`
	CreatedAt time.Time
}

type EmailAction struct {
	ID        string `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID string `gorm:"type:uuid;not null;index"`
	TokenHash string `gorm:"size:64;uniqueIndex;not null"`
	Purpose   string `gorm:"not null"`
	// Email is the address a verify_email link confirms: the account's own,
	// or its pending one (Account.PendingEmail). A link confirms nothing
	// else, so a link sent to an earlier address cannot confirm a new one.
	Email     string    `gorm:"not null;default:''"`
	ExpiresAt time.Time `gorm:"not null;index"`
	UsedAt    *time.Time
	CreatedAt time.Time
}

type ExternalIdentity struct {
	// Display only. Authentication always uses the provider and subject.
	LoginHint string `json:"-"`
	ID        string `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID string `gorm:"type:uuid;not null;index"`
	Provider  string `gorm:"uniqueIndex:identity_provider_subject;not null"`
	Subject   string `gorm:"uniqueIndex:identity_provider_subject;not null"`
}

type Passkey struct {
	ID              string `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID       string `gorm:"type:uuid;not null;index"`
	CredentialID    []byte `gorm:"type:bytea;uniqueIndex;not null"`
	PublicKey       []byte `gorm:"type:bytea;not null"`
	AAGUID          []byte `gorm:"type:bytea"`
	SignCount       uint32
	UserPresent     bool
	UserVerified    bool
	BackupEligible  bool
	BackupState     bool
	AttestationType string
	Name            string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type PasskeyCeremony struct {
	ID          string    `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID   string    `gorm:"type:uuid;not null"`
	CookieHash  string    `gorm:"size:64;uniqueIndex;not null"`
	Purpose     string    `gorm:"not null"`
	SessionJSON []byte    `gorm:"type:bytea;not null"`
	ExpiresAt   time.Time `gorm:"not null;index"`
}
