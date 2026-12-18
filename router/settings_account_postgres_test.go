//go:build postgres_test

package router

import (
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresSettingsCannotModifyAccountOrRevokeSessions(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	app, _, account := settingsAccountFixture(t)
	solitudes.System.DB = db
	if err := db.AutoMigrate(&model.OIDCAccessToken{}, &model.OIDCRefreshToken{}, &model.OIDCConsent{}, &model.DatabaseMigration{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(account).Error; err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	session := model.LoginSession{AccountID: account.ID, TokenHash: strings.Repeat("a", 64), ExpiresAt: expires}
	access := model.OIDCAccessToken{AccountID: account.ID, ClientID: "settings-test-client", ExpiresAt: expires}
	if err := db.Create(&access).Error; err != nil {
		t.Fatal(err)
	}
	refresh := model.OIDCRefreshToken{AccountID: account.ID, ClientID: "settings-test-client", AccessID: access.ID, TokenHash: strings.Repeat("b", 64), ExpiresAt: expires}
	for _, record := range []interface{}{&session, &refresh} {
		if err := db.Create(record).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, encoding := range []string{"json", "form", "multipart", "without-account-fields"} {
		t.Run(encoding, func(t *testing.T) {
			submitSettingsWithAccountFields(t, app, encoding)
			var persisted model.Account
			if err := db.First(&persisted, "id = ?", account.ID).Error; err != nil {
				t.Fatal(err)
			}
			if persisted.Email != account.Email || persisted.Nickname != account.Nickname || persisted.PasswordHash != account.PasswordHash || persisted.Role != account.Role {
				t.Fatal("site settings modified the persisted account")
			}
			for _, table := range []interface{}{&model.LoginSession{}, &model.OIDCAccessToken{}, &model.OIDCRefreshToken{}} {
				var count int64
				if err := db.Model(table).Where("account_id = ?", account.ID).Count(&count).Error; err != nil || count != 1 {
					t.Fatalf("site settings revoked %T: count=%d err=%v", table, count, err)
				}
			}
		})
	}
}
