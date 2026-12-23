package router

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

const notificationHistoryPageSize = 30

type notificationHistoryRow struct {
	ID                                       int64
	Channel, Kind, Outcome                   string
	Recipient, Nickname                      string
	SentTo, LastFailedTo, CurrentDestination string
	CreatedAt, NextAttemptAt                 time.Time
	FinishedAt, LastFailedAt, RetriedAt      *time.Time
	Attempts                                 int
	LastErrorCode, FailureReason             string
}

func notificationHistoryKinds(tr *translator.Translator, personal bool) map[string]string {
	kinds := map[string]string{
		"comment": tr.T("notification_kind_comment"), "reply": tr.T("notification_kind_reply"),
		"mention": tr.T("notification_kind_mention"), "message": tr.T("notification_kind_message"),
		"follow_request": tr.T("notification_kind_follow_request"), "quote_request": tr.T("notification_kind_quote_request"),
		"follow": tr.T("notification_kind_follow"), "like": tr.T("notification_kind_like"),
		"repost": tr.T("notification_kind_repost"), "webmention": "Webmention",
	}
	if !personal {
		kinds["report"] = tr.T("notification_kind_report")
		kinds["moderation"] = tr.T("notification_kind_moderation")
		kinds["activity_failure"] = tr.T("notification_kind_activity_failure")
		kinds["webmention_failure"] = tr.T("notification_kind_webmention_failure")
		kinds["notification_failure"] = tr.T("notification_kind_notification_failure")
	}
	return kinds
}

func notificationFailureReason(tr *translator.Translator, code string) string {
	switch code {
	case "":
		return tr.T("notification_error_missing")
	case "telegram.403":
		return tr.T("notification_error_forbidden")
	case "telegram.408":
		return tr.T("notification_error_timeout")
	case "telegram.429":
		return tr.T("notification_error_limit")
	case "telegram.token", "telegram.401", "smtp.auth.535":
		return tr.T("notification_error_credentials")
	case "telegram.invalid_response":
		return tr.T("notification_error_response")
	}
	// SMTP codes have a stage prefix. Explain the cause without showing
	// protocol details in a member's personal workspace.
	cause := code[strings.LastIndexByte(code, '.')+1:]
	switch cause {
	case "proxy_unconfigured", "proxy":
		return tr.T("notification_error_proxy")
	case "non_tls_response", "certificate":
		return tr.T("notification_error_tls")
	case "timeout":
		return tr.T("notification_error_timeout")
	case "network", "connection", "disconnected":
		return tr.T("notification_error_connection")
	case "rejected":
		return tr.T("notification_error_rejected")
	}
	if status, err := strconv.Atoi(cause); err == nil && status >= 400 && status < 600 {
		// HTTP 5xx and SMTP 4xx are temporary service errors.
		telegram := strings.HasPrefix(code, "telegram.")
		if (telegram && status >= 500) || (!telegram && status < 500) {
			return tr.T("notification_error_temporary")
		}
		return tr.T("notification_error_rejected")
	}
	return tr.T("notification_error_unknown")
}

func notificationHistoryFilters(values url.Values, kinds map[string]string) (url.Values, int, error) {
	page, err := listPage(values.Get("page"))
	if err != nil {
		return nil, 0, err
	}
	if !slices.Contains([]string{"", "email", "telegram"}, values.Get("channel")) ||
		!slices.Contains([]string{"", "pending", "sent", "failed", "skipped"}, values.Get("status")) ||
		(values.Get("kind") != "" && kinds[values.Get("kind")] == "") {
		return nil, 0, newHTTPError(http.StatusBadRequest)
	}
	filters := url.Values{}
	for _, key := range []string{"channel", "kind", "status", "page"} {
		if value := values.Get(key); value != "" {
			filters.Set(key, value)
		}
	}
	return filters, page, nil
}

func personalNotificationHistory(w http.ResponseWriter, r *http.Request) error {
	return renderNotificationHistory(w, r, true)
}

func adminNotificationHistory(w http.ResponseWriter, r *http.Request) error {
	return renderNotificationHistory(w, r, false)
}

func renderNotificationHistory(w http.ResponseWriter, r *http.Request, personal bool) error {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	tr := followingTr(r)
	kinds := notificationHistoryKinds(tr, personal)
	filters, page, err := notificationHistoryFilters(r.URL.Query(), kinds)
	if err != nil {
		return err
	}
	db := solitudes.System.DB.WithContext(r.Context())
	query := db.Table("notification_deliveries")
	if personal {
		// Even admins receive system email under their own account ID.
		query = query.Where("recipient = ? AND kind IN ?", currentAccount(w, r).ID, slices.Collect(maps.Keys(kinds)))
	}
	if channel := filters.Get("channel"); channel != "" {
		query = query.Where("channel = ?", channel)
	}
	if kind := filters.Get("kind"); kind != "" {
		query = query.Where("kind = ?", kind)
	}
	if status := filters.Get("status"); status == "pending" {
		query = query.Where("finished_at IS NULL")
	} else if status != "" {
		query = query.Where("outcome = ?", status)
	}
	var total int64
	if err := query.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return err
	}
	query = query.Select("id, kind, channel, recipient, created_at, next_attempt_at, finished_at, outcome, sent_to, last_failed_to, last_failed_at, last_error_code, retried_at, attempts + prior_attempts AS attempts").
		Order("created_at DESC, id DESC").Limit(notificationHistoryPageSize).Offset((page - 1) * notificationHistoryPageSize)
	// Only use current settings for records without a captured destination.
	// A Telegram chat linked after the event is never eligible for that event.
	cfg := solitudes.System.Config()
	var botHash any
	if cfg.TGBotToken != "" {
		botHash = secretHash(cfg.TGBotToken)
	}
	query = db.Table("(?) AS d", query).Select(`d.*, a.nickname, CASE
		WHEN d.sent_to <> '' OR d.last_failed_to <> '' THEN NULL
		WHEN d.channel = 'email' AND a.email_verified_at IS NOT NULL THEN a.email
		WHEN d.channel = 'telegram' AND a.telegram_chat_id > 0 AND a.telegram_bot_hash = ?
			AND a.telegram_bound_at <= d.created_at THEN a.telegram_chat_id::text
		END AS current_destination`, botHash).
		Joins("LEFT JOIN accounts a ON a.id = NULLIF(d.recipient, 'system')::uuid").
		Order("d.created_at DESC, d.id DESC")
	var rows []notificationHistoryRow
	if err := query.Scan(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		row := &rows[i]
		if !personal && row.Recipient == "system" && row.Channel == "telegram" && row.SentTo == "" && row.LastFailedTo == "" {
			row.CurrentDestination = cfg.TGChatID
		}
		if row.Outcome == "failed" || row.LastFailedAt != nil || row.LastErrorCode != "" {
			row.FailureReason = notificationFailureReason(tr, row.LastErrorCode)
		}
	}
	// Only retain active filters when changing pages or retrying a delivery.
	paging := r.Clone(r.Context())
	paging.URL.RawQuery = filters.Encode()
	return renderPage(w, r, http.StatusOK, "admin/notification_history", injectSiteData(w, r, viewData{
		"title": tr.T("notification_history"), "noindex": true, "rows": rows,
		"filters": filters, "kinds": kinds, "total": strconv.FormatInt(total, 10),
		"queued":     !personal && queryValue(r, "queued") == "1",
		"navigation": countedNavigation(w, paging, "page", page, total, notificationHistoryPageSize, ""),
	}))
}

func retryNotification(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(routeParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		return newHTTPError(http.StatusNotFound)
	}
	if err := r.ParseForm(); err != nil {
		return newHTTPError(http.StatusBadRequest)
	}
	finished, err := strconv.ParseInt(formValue(r, "finished_at"), 10, 64)
	if err != nil || finished <= 0 {
		return newHTTPError(http.StatusBadRequest)
	}
	filters, _, err := notificationHistoryFilters(r.PostForm, notificationHistoryKinds(followingTr(r), false))
	if err != nil {
		return err
	}
	// Match the failure shown on screen. Even if a new attempt fails
	// immediately, a duplicate submission cannot restart that later failure.
	result := solitudes.System.DB.WithContext(r.Context()).Model(&model.NotificationDelivery{}).
		Where("id = ? AND outcome = 'failed' AND finished_at = ?", id, time.UnixMicro(finished)).
		Updates(map[string]any{
			"outcome": "", "finished_at": nil, "next_attempt_at": gorm.Expr("now()"), "retried_at": gorm.Expr("now()"),
			"prior_attempts": gorm.Expr("prior_attempts + attempts"), "attempts": 0,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return newHTTPError(http.StatusConflict)
	}
	auditRoutine(r)
	filters.Set("queued", "1")
	return redirectResponse(w, r, "/admin/notifications?"+filters.Encode(), http.StatusSeeOther)
}
