package router

import (
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/notify"
)

const notificationSettingsPath = "/account/notifications"
const telegramWebhookPath = "/api/telegram/webhook"

type notificationOption struct {
	Kind, Label     string
	Email, Telegram bool
}

func notificationOptions(r *http.Request, a *model.Account) []notificationOption {
	tr := followingTr(r)
	choices := a.NotificationChoices()
	row := func(kind, label string) notificationOption {
		return notificationOption{kind, label, slices.Contains(choices, "email:"+kind), slices.Contains(choices, "telegram:"+kind)}
	}
	return []notificationOption{
		row("comment", tr.T("notify_comment")), row("reply", tr.T("notify_reply")),
		row("mention", tr.T("notify_mention")), row("message", tr.T("notify_message")),
		row("follow_request", tr.T("notify_follow_request")), row("quote_request", tr.T("notify_quote_request")),
		row("follow", tr.T("notify_follow")), row("like", tr.T("notify_like")), row("repost", tr.T("notify_repost")), row("webmention", tr.T("notify_webmention")),
	}
}

func telegramBound(a *model.Account, token string) bool {
	return token != "" && a.TelegramChatID != nil && *a.TelegramChatID > 0 && a.TelegramBoundAt != nil && a.TelegramBotHash == secretHash(token)
}

func notificationSettings(w http.ResponseWriter, r *http.Request) error {
	a := currentAccount(w, r)
	w.Header().Set("Cache-Control", "private, no-store")
	// Native form POSTs need a same-origin Origin for csrfGuard. Suppress
	// the referrer when leaving the site, including links to Telegram.
	w.Header().Set("Referrer-Policy", "same-origin")
	cfg := solitudes.System.Config()
	options := notificationOptions(r, a)
	tr := followingTr(r)
	data := viewData{
		"title": tr.T("notification_settings"), "noindex": true, "options": options,
		"mail_ready": emailSendingConfigured() && a.EmailVerifiedAt != nil, "bot_ready": cfg.TGBotToken != "",
		"bound": telegramBound(a, cfg.TGBotToken), "saved": queryValue(r, "saved") == "1",
		"pending_link": a.TelegramLinkExpiresAt != nil && a.TelegramLinkExpiresAt.After(time.Now()),
	}
	if r.Method == http.MethodPost {
		db := solitudes.System.DB.WithContext(r.Context())
		if err := r.ParseForm(); err != nil {
			return newHTTPError(400)
		}
		switch formValue(r, "action") {
		case "save":
			choices := pq.StringArray{}
			for _, v := range r.PostForm["channels"] {
				if !slices.ContainsFunc(options, func(o notificationOption) bool { return v == "email:"+o.Kind || v == "telegram:"+o.Kind }) || slices.Contains(choices, v) {
					return newHTTPError(400)
				}
				choices = append(choices, v)
			}
			if err := db.Model(&model.Account{}).Where("id=?", a.ID).Updates(map[string]any{"notification_channels": choices, "notification_language": tr.Trans.Locale()}).Error; err != nil {
				return err
			}
		case "unlink":
			if err := db.Model(&model.Account{}).Where("id=?", a.ID).Updates(map[string]any{"telegram_link_hash": nil, "telegram_link_expires_at": nil, "telegram_chat_id": nil, "telegram_bot_hash": "", "telegram_bound_at": nil}).Error; err != nil {
				return err
			}
		case "link":
			if cfg.TGBotToken == "" || telegramBound(a, cfg.TGBotToken) || !validSiteDomain() {
				return newHTTPError(409)
			}
			name, err := notificationBot(r.Context(), cfg.TGBotToken, "https://"+cfg.Site.Domain+telegramWebhookPath, "")
			if err != nil {
				data["link_error"] = true
				break
			}
			key, err := newSecret()
			if err != nil {
				return err
			}
			// Bind the challenge to this bot. Starting again immediately invalidates
			// the previous link. An already linked account must explicitly unlink.
			result := db.Model(&model.Account{}).Where("id=? AND disabled_at IS NULL AND (telegram_chat_id IS NULL OR telegram_bot_hash IS DISTINCT FROM ?)", a.ID, secretHash(cfg.TGBotToken)).
				Updates(map[string]any{"telegram_link_hash": telegramChallenge(cfg.TGBotToken, key), "telegram_link_expires_at": time.Now().Add(10 * time.Minute)})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return newHTTPError(409)
			}
			data["start_url"] = "https://t.me/" + name + "?start=" + key
		default:
			return newHTTPError(400)
		}
		if formValue(r, "action") != "link" {
			return redirectResponse(w, r, notificationSettingsPath+"?saved=1", 303)
		}
	}
	return renderPage(w, r, 200, "admin/notification_settings", injectSiteData(w, r, data))
}

var notificationBot = notify.NotificationBot
var notificationWebhook = notify.TelegramWebhookStatus

func telegramChallenge(token, key string) string {
	return secretHash("telegram-link:" + token + ":" + key)
}
func telegramWebhookSecret(token string) string { return secretHash("telegram-webhook:" + token) }

func telegramSetupState(err error) string {
	switch {
	case err == nil:
		return "connected"
	case errors.Is(err, notify.ErrWebhookMissing):
		return "available"
	case errors.Is(err, notify.ErrWebhookInUse):
		return "occupied"
	case errors.Is(err, notify.ErrTelegramToken):
		return "token"
	case errors.Is(err, notify.ErrWebhookRejected):
		return "rejected"
	case errors.Is(err, egress.ErrNoProxy):
		return "proxy"
	case errors.Is(err, notify.ErrTelegramConnection):
		return "network"
	default:
		return "failed"
	}
}

// Check Telegram separately so opening Settings never waits for the proxy.
func telegramSetupStatus(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	cfg := solitudes.System.Config()
	state := "unconfigured"
	if cfg.TGBotToken != "" && validSiteDomain() {
		state = telegramSetupState(notificationWebhook(r.Context(), cfg.TGBotToken, "https://"+cfg.Site.Domain+telegramWebhookPath))
	}
	return writeJSON(w, http.StatusOK, viewData{"status": state})
}

func configureTelegram(w http.ResponseWriter, r *http.Request) error {
	cfg := solitudes.System.Config()
	if cfg.TGBotToken == "" || !validSiteDomain() {
		return newHTTPError(400)
	}
	_, err := notificationBot(r.Context(), cfg.TGBotToken, "https://"+cfg.Site.Domain+telegramWebhookPath, telegramWebhookSecret(cfg.TGBotToken))
	status := telegramSetupState(err)
	if r.Header.Get("Accept") == "application/json" {
		w.Header().Set("Cache-Control", "private, no-store")
		return writeJSON(w, http.StatusOK, viewData{"status": status})
	}
	if err != nil && status != "occupied" {
		status = "failed"
	}
	return redirectResponse(w, r, "/admin/settings?telegram="+status+"#telegram", 303)
}

// Only Telegram's authenticated, unforwarded private /start from the chat
// owner can spend a challenge. Ignore other bot traffic and stale retries.
func telegramWebhook(w http.ResponseWriter, r *http.Request) error {
	token := solitudes.System.Config().TGBotToken
	if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Telegram-Bot-Api-Secret-Token")), []byte(telegramWebhookSecret(token))) != 1 {
		return newHTTPError(403)
	}
	var update struct {
		Message struct {
			Chat struct {
				ID   int64
				Type string
			}
			From struct {
				ID  int64
				Bot bool `json:"is_bot"`
			}
			Forward json.RawMessage `json:"forward_origin"`
			Text    string
		}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil || json.Unmarshal(raw, &update) != nil {
		return newHTTPError(400)
	}
	m := update.Message
	key, ok := strings.CutPrefix(m.Text, "/start ")
	if !ok || len(key) != 64 || m.Chat.Type != "private" || m.Chat.ID <= 0 || m.From.ID != m.Chat.ID || m.From.Bot || len(m.Forward) > 0 {
		return nil
	}
	if _, err = hex.DecodeString(key); err != nil {
		return nil
	}
	// Serialize claims on the same private chat. Consume even a conflicting
	// link so it cannot take over the chat after its owner disconnects.
	var response string
	err = solitudes.System.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", fmt.Sprintf("telegram:%d", m.Chat.ID)).Error; err != nil {
			return err
		}
		var accountID string
		result := tx.Raw(`UPDATE accounts SET telegram_link_hash=NULL,telegram_link_expires_at=NULL
			WHERE telegram_link_hash=? AND telegram_link_expires_at>clock_timestamp()
			AND disabled_at IS NULL AND email_verified_at IS NOT NULL RETURNING id`, telegramChallenge(token, key)).Scan(&accountID)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		bot := secretHash(token)
		// A different bot cannot use the previous destination. Only clear
		// it after a valid challenge is presented by this chat's owner.
		if err := tx.Model(&model.Account{}).Where("telegram_chat_id=? AND telegram_bot_hash IS DISTINCT FROM ?", m.Chat.ID, bot).
			UpdateColumns(map[string]any{"telegram_chat_id": nil, "telegram_bot_hash": "", "telegram_bound_at": nil}).Error; err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&model.Account{}).Where("telegram_chat_id=?", m.Chat.ID).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			response = "此聊天已绑定其他账号。请先在原账号中解除绑定，再获取新链接。 / This chat is already linked. Disconnect it from the other account and get a new link."
			return nil
		}
		response = "Solitudes · Telegram 已绑定 / Connected"
		return tx.Model(&model.Account{}).Where("id=?", accountID).Updates(map[string]any{
			"telegram_chat_id": m.Chat.ID, "telegram_bot_hash": bot, "telegram_bound_at": gorm.Expr("clock_timestamp()"),
		}).Error
	})
	if err != nil {
		return newHTTPError(503)
	}
	if response != "" {
		return writeJSON(w, 200, viewData{"method": "sendMessage", "chat_id": m.Chat.ID, "text": response})
	}
	return nil
}
