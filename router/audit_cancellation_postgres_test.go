//go:build postgres_test

package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresAuditPersistsAfterClientCancellation(t *testing.T) {
	db, admin, _ := auditTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newTestRouter()
	app.Use(auditMiddleware)
	app.Post("/admin/settings", func(w http.ResponseWriter, r *http.Request) error {
		requestValue(r, solitudes.CtxAccount, &admin)
		cancel()
		return newHTTPError(http.StatusForbidden)
	})
	result := httptest.NewRecorder()
	app.ServeHTTP(result, httptest.NewRequest("POST", "/admin/settings", nil).WithContext(ctx))
	if result.Code != 403 {
		t.Fatalf("status=%d", result.Code)
	}
	var events []model.AuditEvent
	if err := db.Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ActorID != admin.ID || events[0].Status != 403 || events[0].RequestID == "" || events[0].Outcome != "denied" {
		t.Fatalf("cancelled request lost its security audit: %+v", events)
	}
}
