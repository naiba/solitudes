package model

import (
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// LockHandle serializes assignments across both current and former names.
// A unique index on username alone would allow impersonation after a rename.
func LockHandle(tx *gorm.DB, accountID, name string) (bool, error) {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "username:"+name).Error; err != nil {
		return false, err
	}
	var taken bool
	err := tx.Raw("SELECT EXISTS(SELECT 1 FROM accounts WHERE id::text<>? AND (username=? OR ?=ANY(previous_usernames)))", accountID, name, name).Row().Scan(&taken)
	return !taken, err
}

// ReaderHandle assigns an opaque name unrelated to login credentials.
// Keep the profile address when the account changes roles.
func ReaderHandle(tx *gorm.DB, a *Account) (string, error) {
	if a.Username != nil && *a.Username != "" {
		return *a.Username, nil
	}
	for range 3 {
		name := "reader_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
		available, err := LockHandle(tx, a.ID, name)
		if err != nil {
			return "", err
		}
		if available {
			return name, nil
		}
	}
	return "", errors.New("unable to allocate a unique reader handle")
}

// InitializeReaderIdentities only provisions the specified accounts. A
// previously federated author must never be resumed by a role change.
func InitializeReaderIdentities(db *gorm.DB, accountIDs ...string) error {
	if len(accountIDs) == 0 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var readers []Account
		q := tx.Select("id,username").Where("id IN ?", accountIDs)
		if err := q.Where("role=? AND email_verified_at IS NOT NULL AND NOT reader_identity AND federation_paused_at IS NULL AND NOT EXISTS (SELECT 1 FROM actor_keys k WHERE k.account_id=accounts.id::text)", RoleUser).Order("id").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&readers).Error; err != nil {
			return err
		}
		if len(readers) == 0 {
			return nil
		}
		ids := make([]string, len(readers))
		for i := range readers {
			a := &readers[i]
			ids[i] = a.ID
			name, err := ReaderHandle(tx, a)
			if err != nil {
				return err
			}
			if err := tx.Model(a).UpdateColumns(map[string]any{"username": name, "reader_identity": true}).Error; err != nil {
				return err
			}
		}
		// Publication is decided when a comment is written, never by a role
		// change or by reopening an article.
		return tx.Model(&Comment{}).Where("account_id = ANY(?::uuid[]) AND source='' AND article_id IS NOT NULL AND NOT reader_reply", pq.Array(ids)).UpdateColumn("local_only", true).Error
	})
}
