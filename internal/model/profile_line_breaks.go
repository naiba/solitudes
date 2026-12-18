package model

import "gorm.io/gorm"

// Match the browser line endings of existing bios to the profile form.
func normalizeProfileLineBreaks(tx *gorm.DB) error {
	return tx.Exec(`UPDATE accounts SET bio=replace(bio,E'\r\n',E'\n') WHERE strpos(bio,E'\r\n')>0`).Error
}
