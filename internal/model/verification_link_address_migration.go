package model

import (
	"fmt"

	"gorm.io/gorm"
)

// bindVerificationLinksToTheirAddress gives the confirmation links made
// before links named their address (EmailAction.Email) the address of
// their account: they were sent to it. Every link then confirms one
// address only, and none confirms an address it was not sent to.
// Repeatable: links already bound are left alone.
func bindVerificationLinksToTheirAddress(tx *gorm.DB) error {
	if !tx.Migrator().HasTable(&EmailAction{}) || !tx.Migrator().HasColumn(&EmailAction{}, "email") {
		return nil
	}
	if err := tx.Exec(`UPDATE email_actions e SET email = a.email FROM accounts a
		WHERE a.id = e.account_id AND e.purpose = 'verify_email' AND e.email = ''`).Error; err != nil {
		return fmt.Errorf("bind confirmation links to their address: %w", err)
	}
	return nil
}
