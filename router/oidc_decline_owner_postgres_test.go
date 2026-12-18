//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

// An authorization request is declined by its own account only: anyone
// signed in who learned its id deleted it, and was sent to the
// application with the request's state.
func TestPostgresOnlyItsAccountDeclinesAnAuthorizationRequest(t *testing.T) {
	f := newConsentFixture(t)
	location := consentLocation(t, f.authorize(t, "reader-session", url.Values{"prompt": {"consent"}}))
	id := location.Query().Get("authRequestID")
	var stored model.OIDCAuthRequest
	if err := f.db.Take(&stored, "id = ?", id).Error; err != nil || stored.AccountID == nil || *stored.AccountID != f.reader.ID {
		t.Fatalf("the request is not the reader's: %+v (%v)", stored, err)
	}
	declined := f.request(t, http.MethodPost, "/oidc/consent", "owner-session", url.Values{"request_id": {id}, "allow": {"no"}})
	if declined.StatusCode != http.StatusBadRequest {
		t.Fatalf("another account declining: %d %s", declined.StatusCode, declined.Header.Get("Location"))
	}
	if err := f.db.Take(&model.OIDCAuthRequest{}, "id = ?", id).Error; err != nil {
		t.Fatalf("another account's decline deleted the request: %v", err)
	}
	own := f.request(t, http.MethodPost, "/oidc/consent", "reader-session", url.Values{"request_id": {id}, "allow": {"no"}})
	if target, err := url.Parse(own.Header.Get("Location")); own.StatusCode != http.StatusFound || err != nil || target.Query().Get("error") != "access_denied" {
		t.Fatalf("its account declining: %d %s", own.StatusCode, own.Header.Get("Location"))
	}
	var count int64
	if err := f.db.Model(&stored).Where("id=?", id).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("declined request: %d %v", count, err)
	}
	id = consentLocation(t, f.authorize(t, "reader-session", url.Values{"prompt": {"consent"}})).Query().Get("authRequestID")
	failed := failWrites(t, f.db, "o_id_c_auth_requests")
	r := f.request(t, http.MethodPost, "/oidc/consent", "reader-session", url.Values{"request_id": {id}, "allow": {"no"}})
	if failed() != 1 || r.StatusCode < 500 {
		t.Fatalf("failed decline: %d writes %d", r.StatusCode, failed())
	}
	if err := f.db.Take(&model.OIDCAuthRequest{}, "id=?", id).Error; err != nil {
		t.Fatal(err)
	}
	var audit model.AuditEvent
	if err := f.db.Take(&audit, "action=? AND status>=500", "request.error").Error; err != nil || audit.Outcome != "failure" || audit.Reason != "internal_error" {
		t.Fatalf("failed decline audit %+v %v", audit, err)
	}
}
