//go:build postgres_test

package model

import "testing"

// Confirmation links made before links named their address are bound to
// their account's address: every link confirms one address only, and none
// confirms an address it was not sent to (see Account.PendingEmail). Run
// twice, the second run changes nothing; links of other purposes and
// links already bound are left alone.
func TestPostgresVerificationLinksAreBoundToTheirAddress(t *testing.T) {
	db := databasePolicyTestDB(t)
	account := Account{Email: "reader@example.com", Nickname: "Reader", PendingEmail: "reader@new.example"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	links := []struct{ token, purpose, email string }{
		{"legacy", "verify_email", ""}, {"bound", "verify_email", "reader@new.example"}, {"reset", "reset_password", ""},
	}
	for _, link := range links {
		policySQL(t, db, "INSERT INTO email_actions (account_id, token_hash, purpose, email, expires_at, created_at) VALUES (?, ?, ?, ?, now() + interval '1 hour', now())",
			account.ID, link.token, link.purpose, link.email)
	}
	for run := 1; run <= 2; run++ {
		if err := MigrateDatabasePolicy(db); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}

		for _, link := range links {
			want := link.email
			if link.token == "legacy" {
				want = account.Email
			}
			var stored EmailAction
			result := db.Where("token_hash=?", link.token).Find(&stored)
			if result.Error != nil || result.RowsAffected != 1 || stored.Purpose != link.purpose || stored.AccountID != account.ID || stored.Email != want {
				t.Errorf("run %d link %s: %+v rows=%d err=%v", run, link.token, stored, result.RowsAffected, result.Error)
			}
		}
	}
}
