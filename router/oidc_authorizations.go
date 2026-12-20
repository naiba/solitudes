package router

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Consent, issuance, revocation, disable and deletion take this lock before
// the client's requests and grants, and after the accounts they write (see
// lockOIDCAccounts and the lock order in prepared_state.go). A cached
// client/request cannot issue credentials after its revocation wins.
func lockOIDCClient(tx *gorm.DB, id string, activeOnly bool) (*model.OIDCClient, error) {
	var client model.OIDCClient
	query := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id)
	if activeOnly {
		query = query.Where("disabled_at IS NULL")
	}
	if err := query.Take(&client).Error; err != nil {
		return nil, err
	}
	return &client, nil
}

// lockOIDCAccounts locks, before the client, the accounts an OIDC
// transaction will write a reference to: the browser's signed-in account
// and the given ids. FOR KEY SHARE is the lock the foreign keys take
// anyway, and it waits for a ban (moderateAccount locks the account FOR
// UPDATE). Taken after the client, a consent waited for the account a ban
// held while the ban waited to delete the request the consent held, and
// PostgreSQL aborted one of them (40P01).
func lockOIDCAccounts(tx *gorm.DB, browser oidcBrowserIdentity, ids ...string) error {
	if browser.sessionHash != "" {
		var session model.LoginSession
		err := tx.Select("account_id").Where("token_hash = ?", browser.sessionHash).Take(&session).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		ids = append(ids, session.AccountID)
	}
	ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" })
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	var locked []model.Account
	return tx.Clauses(clause.Locking{Strength: "KEY SHARE"}).Select("id").Where("id IN ?", slices.Compact(ids)).Order("id").Find(&locked).Error
}

func deleteOIDCCredentials(tx *gorm.DB, clientID, accountID string) error {
	// Application revocation removes remembered consent as well as credentials;
	// otherwise an expired or deleted token could silently regain access.
	for _, table := range []interface{}{&model.OIDCConsent{}, &model.OIDCAuthRequest{}, &model.OIDCRefreshToken{}, &model.OIDCAccessToken{}} {
		query := tx.Where("client_id = ?", clientID)
		if accountID != "" {
			query = query.Where("account_id = ?", accountID)
		}
		if err := query.Delete(table).Error; err != nil {
			return err
		}
	}
	return nil
}

type oidcAuthorization struct {
	ClientID    string
	Name        string
	Description string
	HomepageURL string
	OwnerID     string
	OwnerName   string
	// OwnerPath is the owner's public page (see profilePath).
	OwnerPath       string `gorm:"-"`
	OwnerUsername   *string
	OwnerDisabledAt *time.Time
	Scopes          string
	ScopeList       []string `gorm:"-"`
}

func authorizedApplicationsQuery(db *gorm.DB, accountID string) *gorm.DB {
	// Consent outlives credentials: expiry, cleanup and logout must not hide
	// applications or narrow the cumulative permissions the user can revoke.
	return db.Table("o_id_c_consents AS consent").
		Select("consent.client_id, consent.scopes, c.name, c.description, c.homepage_url, c.owner_id, a.nickname AS owner_name, a.username AS owner_username, a.disabled_at AS owner_disabled_at").
		Joins("JOIN o_id_c_clients c ON c.id = consent.client_id AND c.disabled_at IS NULL").
		Joins("LEFT JOIN accounts a ON a.id = c.owner_id").
		Where("consent.account_id = ?", accountID).Order("c.name ASC, c.id ASC")
}

func authorizedApplicationsPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	var applications []oidcAuthorization
	err = authorizedApplicationsQuery(solitudes.System.DB.WithContext(httpRequest.Context()), currentAccount(writer, httpRequest).ID).
		Limit(21).Offset((page - 1) * 20).Scan(&applications).Error
	if err != nil {
		return err
	}
	if len(applications) > 20 {
		applications = applications[:20]
	}
	var total int64
	if err := solitudes.System.DB.WithContext(httpRequest.Context()).Table("(?) AS authorized", authorizedApplicationsQuery(solitudes.System.DB, currentAccount(writer, httpRequest).ID)).Count(&total).Error; err != nil {
		return err
	}
	for i := range applications {
		if applications[i].OwnerID != "" {
			applications[i].OwnerPath = profilePath(&model.Account{ID: applications[i].OwnerID, Username: applications[i].OwnerUsername, DisabledAt: applications[i].OwnerDisabledAt})
		}
		unique := make(map[string]bool)
		for _, scope := range strings.Fields(applications[i].Scopes) {
			if !unique[scope] {
				applications[i].ScopeList = append(applications[i].ScopeList, scope)
				unique[scope] = true
			}
		}
		sort.Strings(applications[i].ScopeList)
		if !validClientHomepage(applications[i].HomepageURL) {
			applications[i].HomepageURL = ""
		}
	}
	writer.Header().Set("Cache-Control", "private, no-store")
	return renderPage(writer, httpRequest, http.StatusOK, "admin/account_authorizations", injectSiteData(writer, httpRequest, viewData{
		"title": "Authorized applications", "noindex": true, "authorizations": applications,
		"revoked": queryValue(httpRequest, "revoked") == "1", "navigation": countedNavigation(writer, httpRequest, "page", page, total, 20, "authorizations"),
	}))
}

func revokeApplicationGrant(writer http.ResponseWriter, httpRequest *http.Request) error {
	id := routeParam(httpRequest, "id")
	account := currentAccount(writer, httpRequest)
	if account == nil {
		return newHTTPError(http.StatusUnauthorized)
	}
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if _, err := lockOIDCClient(tx, id, false); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(http.StatusNotFound)
			}
			return err
		}
		// Include expired/consumed requests in this ownership check: a stale
		// page or an in-flight code exchange must still be safely revocable.
		var ownsCredentials bool
		if err := tx.Raw(`SELECT EXISTS (
SELECT 1 FROM o_id_c_consents WHERE client_id = ? AND account_id = ?
UNION ALL SELECT 1 FROM o_id_c_access_tokens WHERE client_id = ? AND account_id = ?
UNION ALL SELECT 1 FROM o_id_c_refresh_tokens WHERE client_id = ? AND account_id = ?
UNION ALL SELECT 1 FROM o_id_c_auth_requests WHERE client_id = ? AND account_id = ?
)`, id, account.ID, id, account.ID, id, account.ID, id, account.ID).Scan(&ownsCredentials).Error; err != nil {
			return err
		}
		if !ownsCredentials {
			return newHTTPError(http.StatusNotFound)
		}
		if err := deleteOIDCCredentials(tx, id, account.ID); err != nil {
			return err
		}
		return auditMutation(writer, httpRequest, tx, "grant.revoke", id, id, "")
	})
	if err != nil {
		return err
	}
	requestValue(httpRequest, "audit_recorded", true)
	return redirectResponse(writer, httpRequest, "/account/oidc/authorizations?revoked=1", http.StatusSeeOther)
}

func deleteOIDCClient(writer http.ResponseWriter, httpRequest *http.Request) error {
	id := routeParam(httpRequest, "id")
	account := currentAccount(writer, httpRequest)
	if account == nil {
		return newHTTPError(http.StatusUnauthorized)
	}
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		client, err := lockOIDCClient(tx, id, false)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		if err != nil {
			return err
		}
		if !account.Role.IsAdmin() && (client.OwnerID == nil || *client.OwnerID != account.ID) {
			return newHTTPError(http.StatusNotFound)
		}
		if err := deleteOIDCCredentials(tx, id, ""); err != nil {
			return err
		}
		if err := tx.Delete(client).Error; err != nil {
			return err
		}
		// Audit events and compacted login summaries intentionally survive deletion.
		return auditMutation(writer, httpRequest, tx, "client.delete", id, id, "")
	})
	if err != nil {
		return err
	}
	requestValue(httpRequest, "audit_recorded", true)
	if strings.HasPrefix(requestPath(httpRequest), "/account/") {
		return redirectResponse(writer, httpRequest, "/account/oidc/clients", http.StatusSeeOther)
	}
	return redirectResponse(writer, httpRequest, "/admin/oidc/clients", http.StatusSeeOther)
}

func lockOIDCTokenRequest(ctx context.Context, tx *gorm.DB, request interface{ GetSubject() string }, clientID string) error {
	// A cached authorization or refresh request must not mint tokens after a ban.
	// The account is locked before the client (see lockOIDCAccounts): FOR KEY
	// SHARE still waits for a ban, which locks the account FOR UPDATE.
	var account model.Account
	if err := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "KEY SHARE"}).Where("id = ? AND disabled_at IS NULL AND email_verified_at IS NOT NULL", request.GetSubject()).Take(&account).Error; err != nil {
		return err
	}
	if _, err := lockOIDCClient(tx.WithContext(ctx), clientID, true); err != nil {
		return err
	}
	if auth, ok := request.(*oidcAuthRequest); ok {
		var row model.OIDCAuthRequest
		return tx.Where("id = ? AND client_id = ? AND account_id = ? AND approved = true AND expires_at > ?", auth.ID, clientID, request.GetSubject(), time.Now()).Take(&row).Error
	}
	return nil
}
