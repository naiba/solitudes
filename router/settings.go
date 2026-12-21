package router

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/notify"
	"github.com/naiba/solitudes/pkg/translator"
)

func settings(writer http.ResponseWriter, httpRequest *http.Request) error {
	themesRoot := "resource/themes"
	availableThemes, err := theme.LoadThemes(themesRoot)
	if err != nil {
		availableThemes = &theme.ThemeList{}
	}
	return renderPage(writer, httpRequest, http.StatusOK, "admin/settings", injectSiteData(writer, httpRequest, viewData{
		"title":          requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator).T("site_settings"),
		"themeListSite":  availableThemes.Site,
		"themeListAdmin": availableThemes.Admin,
		"telegram":       queryValue(httpRequest, "telegram"),
	}))

}

type settingsRequest struct {
	SystemEmail    *bool   `json:"system_email" form:"system_email"`
	SystemTelegram *bool   `json:"system_telegram" form:"system_telegram"`
	SiteTitle      string  `json:"site_title,omitempty" form:"site_title"`
	SiteDesc       string  `json:"site_desc,omitempty" form:"site_desc"`
	TgBotToken     string  `json:"tg_bot_token,omitempty" form:"tg_bot_token"`
	TgChatId       string  `json:"tg_chat_id,omitempty" form:"tg_chat_id"`
	MailServer     string  `json:"mail_server,omitempty" form:"mail_server"`
	MailPort       int     `json:"mail_port,omitempty" form:"mail_port"`
	MailUser       string  `json:"mail_user,omitempty" form:"mail_user"`
	MailPassword   string  `json:"mail_password,omitempty" form:"mail_password"`
	MailSSL        bool    `json:"mail_ssl,omitempty" form:"mail_ssl"`
	Akismet        string  `json:"akismet,omitempty" form:"akismet"`
	SiteDomain     string  `json:"site_domain,omitempty" form:"site_domain"`
	SiteKeywords   string  `json:"site_keywords,omitempty" form:"site_keywords"`
	SiteTheme      string  `json:"site_theme,omitempty" form:"site_theme"`
	AdminTheme     string  `json:"admin_theme,omitempty" form:"admin_theme"`
	ThemeConfig    *string `json:"theme_config,omitempty" form:"theme_config"`
	// The protocol switches are pointers: a client that does not send them
	// leaves them unchanged during a partial update.
	ActivityPubEnabled *bool `json:"activitypub_enabled,omitempty" form:"activitypub_enabled"`
	WebmentionEnabled  *bool `json:"webmention_enabled,omitempty" form:"webmention_enabled"`
	// EgressProxy is a pointer for the same reason; "" removes the proxy.
	EgressProxy *string `json:"egress_proxy,omitempty" form:"egress_proxy"`
	// Limits in MB; pointers so an absent field keeps the current value.
	UploadLimitMB      *int `json:"upload_limit_mb,omitempty" form:"upload_limit_mb"`
	RemoteImageLimitMB *int `json:"remote_image_limit_mb,omitempty" form:"remote_image_limit_mb"`
	ImageCacheLimitMB  *int `json:"image_cache_limit_mb,omitempty" form:"image_cache_limit_mb"`
}

// Serialize the full read/modify/save/apply sequence. Concurrent saves
// otherwise lose optional settings and can apply a superseded proxy.
var settingsWrite sync.Mutex

func settingsHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	var sr settingsRequest
	if err := decodeRequestBody(httpRequest, &sr); err != nil {
		return err
	}

	// Load available themes
	themesRoot := "resource/themes"
	availableThemes, err := theme.LoadThemes(themesRoot)
	if err != nil {
		return newHTTPError(http.StatusInternalServerError, "Failed to load themes: "+err.Error())
	}

	// Validate on an isolated copy: invalid input must never change the running config.
	// The running configuration is never changed in place: other requests
	// read it meanwhile. The checked copy replaces it whole.
	settingsWrite.Lock()
	defer settingsWrite.Unlock()
	running := solitudes.System.Config()
	previous := *running
	candidate := *running.Clone()

	if sr.SiteTheme != "" {
		candidate.Site.Theme = sr.SiteTheme
	}
	if sr.AdminTheme != "" {
		candidate.Admin.Theme = sr.AdminTheme
	}

	// 检查 Telegram 配置是否发生变化
	tgTokenChanged := candidate.TGBotToken != sr.TgBotToken && sr.TgBotToken != ""
	tgChatIDChanged := candidate.TGChatID != sr.TgChatId && sr.TgChatId != ""

	candidate.Site.SpaceName = sr.SiteTitle
	candidate.Site.SpaceDesc = sr.SiteDesc
	candidate.TGBotToken = sr.TgBotToken
	candidate.TGChatID = sr.TgChatId
	if sr.SystemEmail != nil {
		candidate.SystemEmailDisabled = !*sr.SystemEmail
	}
	if sr.SystemTelegram != nil {
		candidate.SystemTelegramDisabled = !*sr.SystemTelegram
	}
	candidate.Email.Host = sr.MailServer
	candidate.Email.Port = sr.MailPort
	candidate.Email.User = sr.MailUser
	candidate.Email.Pass = sr.MailPassword
	candidate.Email.SSL = sr.MailSSL
	candidate.Akismet = sr.Akismet
	candidate.Site.Domain = sr.SiteDomain
	candidate.Site.SpaceKeywords = sr.SiteKeywords
	if sr.ActivityPubEnabled != nil {
		candidate.Federation.ActivityPubDisabled = !*sr.ActivityPubEnabled
	}
	if sr.WebmentionEnabled != nil {
		candidate.Federation.WebmentionDisabled = !*sr.WebmentionEnabled
	}
	if sr.EgressProxy != nil {
		proxy := strings.TrimSpace(*sr.EgressProxy)
		if proxy != "" {
			if _, err := egress.ParseProxy(proxy); err != nil {
				return newHTTPError(http.StatusBadRequest, translatedOr(httpRequest, "settings_egress_invalid", err.Error()))
			}
		}
		candidate.Egress.Proxy = proxy
	}
	for _, limit := range []struct {
		value  *int
		target *int
	}{
		{sr.UploadLimitMB, &candidate.Limits.UploadMB},
		{sr.RemoteImageLimitMB, &candidate.Limits.RemoteImageMB},
		{sr.ImageCacheLimitMB, &candidate.Limits.ImageCacheMB},
	} {
		if limit.value != nil {
			if *limit.value <= 0 {
				return newHTTPError(http.StatusBadRequest, translatedOr(httpRequest, "settings_limits_invalid", "limits must be positive"))
			}
			*limit.target = *limit.value
		}
	}
	if err := candidate.ValidateLimits(); err != nil {
		return newHTTPError(http.StatusBadRequest, translatedOr(httpRequest, "settings_limits_invalid", err.Error()))
	}

	// The editor submits the complete map, not a patch. Omission preserves it;
	// an explicitly empty editor resets it to the active theme's defaults.
	if sr.ThemeConfig != nil {
		var newConfig map[string]interface{}
		if err := yaml.Unmarshal([]byte(*sr.ThemeConfig), &newConfig); err != nil {
			return newHTTPError(http.StatusBadRequest, "Invalid theme config YAML: "+err.Error())
		}
		candidate.Site.ThemeConfig = newConfig
	}
	model.SyncThemeConfig(&candidate, availableThemes)

	if err := model.ValidateThemeConfig(&candidate, availableThemes); err != nil {
		return newHTTPError(http.StatusBadRequest, "Theme config validation failed: "+err.Error())
	}

	for _, fileInput := range []struct {
		field, destination string
		limit              int64
	}{
		{"logo", "data/upload/logo.png", 5 * 1024 * 1024},
		{"favicon", "data/upload/favicon.ico", 1 * 1024 * 1024},
	} {
		file, err := uploadedFile(httpRequest, fileInput.field)
		if err != nil {
			continue
		}
		contentType := file.Header.Get("Content-Type")
		if file.Size > fileInput.limit || (!strings.HasPrefix(contentType, "image/") && contentType != "application/octet-stream") {
			return newHTTPError(http.StatusBadRequest, "invalid "+fileInput.field+" file")
		}
		if err := saveUploadedFile(file, fileInput.destination); err != nil {
			return err
		}
	}

	if err := candidate.Save(); err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	solitudes.System.SetConfig(&candidate)
	if candidate.Egress.Proxy != previous.Egress.Proxy {
		if err := egress.Configure(candidate.Egress.Proxy); err != nil {
			log.Printf("apply outgoing proxy: %v", err)
		}
		wakeDeliveryWorker()
		wakeWebmentionWorker()
		wakeOutgoingWebmentionWorker()
	}
	federationSettingsChanged(&previous, &candidate)
	// A smaller cache limit takes effect now, not at the next hourly pass.
	if candidate.ImageCacheLimitMB() < previous.ImageCacheLimitMB() {
		workAfterResponse.start(pruneImageCache)
	}
	if candidate.Site.Theme != previous.Site.Theme || candidate.Admin.Theme != previous.Admin.Theme {
		if err := ReloadTemplates(); err != nil {
			log.Printf("Failed to reload templates after theme change: %v", err)
		}
	}

	if !candidate.SystemTelegramDisabled && (tgTokenChanged || tgChatIDChanged) && solitudes.System.Config().TGBotToken != "" && solitudes.System.Config().TGChatID != "" {
		workAfterResponse.start(func() {
			if err := notify.SendTelegram(candidate.TGBotToken, candidate.TGChatID, "Solitudes · System notifications connected"); err != nil {
				log.Print("Telegram system notification test failed")
			}
		})
	}

	return nil
}

// testEgressProxy connects through a proxy (the one in the form, before it
// is saved) and reports the address other servers would see, so the
// administrator can check it is not the server's own. It is a diagnostic:
// the result, good or bad, is the answer (200), and it changes nothing, so
// it is not recorded in the security audit. Each click used to leave an
// "admin.operation" entry, and each failed test a failure entry.
func testEgressProxy(writer http.ResponseWriter, httpRequest *http.Request) error {
	auditRoutine(httpRequest)
	failed := func(message string) error {
		return writeJSON(writer, http.StatusOK, viewData{"ok": false, "error": message})
	}
	raw := strings.TrimSpace(formValue(httpRequest, "egress_proxy"))
	if raw == "" {
		raw = solitudes.System.Config().Egress.Proxy
	}
	if raw == "" {
		return failed(translatedOr(httpRequest, "settings_egress_empty", egress.ErrNoProxy.Error()))
	}
	if _, err := egress.ParseProxy(raw); err != nil {
		return failed(translatedOr(httpRequest, "settings_egress_invalid", err.Error()))
	}
	ctx, cancel := context.WithTimeout(httpRequest.Context(), 20*time.Second)
	defer cancel()
	address, err := egress.Probe(ctx, raw)
	if err != nil {
		return failed(err.Error())
	}
	return writeJSON(writer, http.StatusOK, viewData{"ok": true, "address": address})
}

// translatedOr is the message for key in the administrator's language, or
// fallback where no translator is set up (handlers called directly).
func translatedOr(httpRequest *http.Request, key, fallback string) string {
	if tr, ok := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator); ok && tr != nil {
		return tr.T(key)
	}
	return fallback
}
