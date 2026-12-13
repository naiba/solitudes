package model

import "time"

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
	AccountID   string `gorm:"type:uuid;primaryKey"`
	ActorID     string `gorm:"primaryKey"`
	Inbox       string `gorm:"not null"`
	SharedInbox string
	CreatedAt   time.Time
}

// RemoteActor caches the public profile and key of a remote actor. The key is
// refetched when a signature fails, since servers rotate keys.
type RemoteActor struct {
	ID                string `gorm:"primaryKey"`
	KeyID             string `gorm:"index"`
	PublicKeyPEM      string `gorm:"type:text"`
	Inbox             string
	SharedInbox       string
	PreferredUsername string
	Name              string
	URL               string
	Icon              string
	FetchedAt         time.Time
}

// FediverseDelivery is one signed POST waiting to reach a remote inbox. The
// queue is in the database so deliveries survive a restart.
type FediverseDelivery struct {
	ID            string    `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID     string    `gorm:"not null;index"`
	Inbox         string    `gorm:"not null"`
	Payload       string    `gorm:"type:text;not null"`
	Attempts      int       `gorm:"not null;default:0"`
	NextAttemptAt time.Time `gorm:"not null;index"`
	CreatedAt     time.Time
}
