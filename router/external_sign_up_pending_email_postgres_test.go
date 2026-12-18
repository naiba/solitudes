//go:build postgres_test

package router

import (
	"errors"
	"net/http"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Signing up through another site does not take an address another account
// is waiting to confirm, as the sign-up form does not: taken, the other
// account's confirmation then failed (409) for good.
func TestPostgresAnExternalSignUpDoesNotTakeAnAddressWaitingForConfirmation(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.ExternalIdentity{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	if err := db.Create(&model.Account{Email: "owner@example.com", Nickname: "Owner", Role: model.RoleUser, PendingEmail: "moving@example.com"}).Error; err != nil {
		t.Fatal(err)
	}
	_, err := findOrLinkExternalIdentity(&model.OAuthAttempt{Provider: "github"}, upstreamIdentity{Subject: "taker", Email: "Moving@example.com", Name: "Taker", Verified: true}, nil)
	var refused *httpError
	if !errors.As(err, &refused) || refused.Code != http.StatusConflict {
		t.Fatalf("signing up with an address another account is confirming: %v, want 409", err)
	}
	var accounts int64
	if err := db.Model(&model.Account{}).Where("email = ?", "moving@example.com").Count(&accounts).Error; err != nil || accounts != 0 {
		t.Fatalf("accounts with the address: %d (%v)", accounts, err)
	}
}
