package router

import (
	"net/http"
	"testing"

	"github.com/naiba/solitudes"
)

// The limits are validated before anything is saved, applied when saved and
// kept when a form leaves them out.
func TestSettingsLimitsAreValidatedAppliedAndKept(t *testing.T) {
	app, _, _ := settingsAccountFixture(t)
	running := solitudes.System.Config
	for _, invalid := range []map[string]any{
		{"upload_limit_mb": 0}, {"upload_limit_mb": -5}, {"upload_limit_mb": 2048},
		{"remote_image_limit_mb": 51}, {"image_cache_limit_mb": 8},
		{"remote_image_limit_mb": 40, "image_cache_limit_mb": 20},
	} {
		if status := postSettingsJSON(t, app, invalid); status != http.StatusBadRequest {
			t.Errorf("%v: status %d, want 400", invalid, status)
		}
		if running().Limits.UploadMB != 0 || running().Limits.RemoteImageMB != 0 || running().Limits.ImageCacheMB != 0 {
			t.Fatalf("%v changed the running limits: %+v", invalid, running().Limits)
		}
	}
	if status := postSettingsJSON(t, app, map[string]any{"upload_limit_mb": 200, "remote_image_limit_mb": 8, "image_cache_limit_mb": 1024}); status != http.StatusOK {
		t.Fatalf("valid limits: status %d", status)
	}
	if running().UploadLimitMB() != 200 || running().RemoteImageLimitMB() != 8 || running().ImageCacheLimitMB() != 1024 {
		t.Fatalf("limits not applied: %+v", running().Limits)
	}
	if status := postSettingsJSON(t, app, map[string]any{"site_title": "Other change"}); status != http.StatusOK {
		t.Fatalf("save without limits: status %d", status)
	}
	if running().UploadLimitMB() != 200 || running().RemoteImageLimitMB() != 8 || running().ImageCacheLimitMB() != 1024 {
		t.Fatalf("saving other settings changed the limits: %+v", running().Limits)
	}
}
