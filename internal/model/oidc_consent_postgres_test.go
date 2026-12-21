//go:build postgres_test

package model

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"gorm.io/gorm"
)

func consentFixture(t *testing.T) (*gorm.DB, string, time.Time) {
	t.Helper()
	db := databasePolicyTestDB(t)
	cutoff := time.Now().UTC().Truncate(time.Second)
	db = db.Session(&gorm.Session{NowFunc: func() time.Time { return cutoff }})
	account := Account{Email: "consent@example.test", Nickname: "Consent"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	for _, client := range []string{"reader", "writer"} {
		policySQL(t, db, `INSERT INTO o_id_c_clients(id,name,redirect_uris_json) VALUES (?,?,'[]')`, client, client)
	}
	return db, account.ID, cutoff
}

func assertConsentScopes(t *testing.T, db *gorm.DB, want map[string]string) {
	t.Helper()
	var rows []OIDCConsent
	if err := db.Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string)
	for _, row := range rows {
		got[row.AccountID+"/"+row.ClientID] = row.Scopes
		if row.CreatedAt.IsZero() || row.UpdatedAt.IsZero() {
			t.Errorf("consent lacks timestamps: %+v", row)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("consent scopes = %v, want %v", got, want)
	}
}

func TestPostgresOIDCConsentConstraintsCascadeAndMaintenance(t *testing.T) {
	db, accountID, cutoff := consentFixture(t)
	if err := MigrateDatabasePolicy(db); err != nil {
		t.Fatal(err)
	}
	consent := OIDCConsent{AccountID: accountID, ClientID: "reader", Scopes: "openid"}
	if err := db.Create(&consent).Error; err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		row   OIDCConsent
		state string
	}{
		{consent, "23505"},
		{OIDCConsent{AccountID: uuid.NewString(), ClientID: "reader"}, "23503"},
		{OIDCConsent{AccountID: accountID, ClientID: "missing"}, "23503"},
	} {
		err := db.Create(&item.row).Error
		var state interface{ SQLState() string }
		if !errors.As(err, &state) || state.SQLState() != item.state {
			t.Fatalf("expected %s, got %v", item.state, err)
		}
	}
	indexes := tableIndexDefinitions(t, db, "o_id_c_consents")
	if !slices.ContainsFunc(indexes, func(definition string) bool {
		return strings.HasSuffix(definition, " USING btree (client_id)")
	}) {
		t.Fatalf("missing client index on consents: %v", indexes)
	}
	other := Account{Email: "remaining-consent@example.test", Nickname: "Remaining"}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&OIDCConsent{AccountID: other.ID, ClientID: "writer", Scopes: "profile"}).Error; err != nil {
		t.Fatal(err)
	}
	access := OIDCAccessToken{AccountID: accountID, ClientID: "reader", Scopes: "openid", ExpiresAt: cutoff}
	if err := db.Create(&access).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&OIDCRefreshToken{AccountID: accountID, ClientID: "reader", AccessID: access.ID, TokenHash: "expired-consent-maintenance", Scopes: "openid", ExpiresAt: cutoff}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&OIDCAuthRequest{AccountID: &accountID, ClientID: "reader", RequestJSON: []byte(`{"scope":"openid"}`), Approved: true, ExpiresAt: cutoff}).Error; err != nil {
		t.Fatal(err)
	}
	if removed, err := MaintainDatabase(t.Context(), db, cutoff.AddDate(1, 0, 0), 1); err != nil || removed != 3 {
		t.Fatalf("expired credential cleanup = %d, %v", removed, err)
	}
	for _, table := range []interface{}{&OIDCAccessToken{}, &OIDCRefreshToken{}, &OIDCAuthRequest{}} {
		var count int64
		if err := db.Model(table).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("expired %T survived cleanup: %d, %v", table, count, err)
		}
	}
	var retained OIDCConsent
	if err := db.Where("account_id = ? AND client_id = ?", accountID, "reader").Take(&retained).Error; err != nil || retained.Scopes != consent.Scopes || !retained.CreatedAt.Equal(consent.CreatedAt) || !retained.UpdatedAt.Equal(consent.UpdatedAt) {
		t.Fatalf("cleanup changed durable consent: %+v, %v", retained, err)
	}
	assertConsentScopes(t, db, map[string]string{accountID + "/reader": "openid", other.ID + "/writer": "profile"})
	policySQL(t, db, `DELETE FROM o_id_c_clients WHERE id='reader'`)
	assertConsentScopes(t, db, map[string]string{other.ID + "/writer": "profile"})
	if err := db.Create(&OIDCConsent{AccountID: accountID, ClientID: "writer", Scopes: "email"}).Error; err != nil {
		t.Fatal(err)
	}
	policySQL(t, db, `DELETE FROM accounts WHERE id=?`, accountID)
	assertConsentScopes(t, db, map[string]string{other.ID + "/writer": "profile"})
}
