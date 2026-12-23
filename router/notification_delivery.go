package router

import (
	"errors"
	"log"
	"net/textproto"
	"slices"
	"strconv"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/notify"
)

const maxNoticeAttempts = 6

// Claims expire independently of process lifetime. Never hold a transaction
// or a pooled database connection across SMTP or Telegram network I/O.
func claimNotification(db *gorm.DB) (*model.NotificationDelivery, error) {
	var d model.NotificationDelivery
	result := db.Raw(`UPDATE notification_deliveries SET next_attempt_at=now()+interval '4 minutes',attempts=attempts+1
 WHERE id=(SELECT id FROM notification_deliveries WHERE finished_at IS NULL AND next_attempt_at<=now()
 ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED) RETURNING *`).Scan(&d)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	return &d, nil
}

func deliverNotifications() {
	db := solitudes.System.DB
	for range 100 {
		if draining.Load() {
			return
		}
		// Wait for a remote slot before starting the lease. A shutdown or
		// a busy proxy must not spend an attempt on an unstarted delivery.
		var claimed bool
		if !runRemoteJob(func() {
			d, err := claimNotification(db)
			if err != nil {
				log.Print("notification queue unavailable")
				return
			}
			if d == nil {
				return
			}
			claimed = true
			destination, err := sendNotification(db, d)
			if finishErr := finishNotification(db, d, destination, err); finishErr != nil {
				log.Print("notification outcome unavailable")
			}
		}) || !claimed {
			return
		}
	}
}

func finishNotification(db *gorm.DB, d *model.NotificationDelivery, destination string, sendErr error) error {
	now := time.Now()
	outcome := "skipped"
	values := map[string]any{}
	if sendErr == nil && destination != "" {
		outcome = "sent"
		values["sent_to"] = destination
	}
	if sendErr != nil {
		values["last_failed_to"] = destination
		values["last_error_code"] = notify.DeliveryFailureCode(sendErr)
		values["last_failed_at"] = now
		var smtpErr *textproto.Error
		permanent := errors.Is(sendErr, notify.ErrRejected) || errors.As(sendErr, &smtpErr) && smtpErr.Code >= 500
		switch {
		case permanent:
			outcome = "failed"
		case egress.IsLocal(sendErr):
			// No delivery was attempted. The current 24-hour expiry
			// bounds deferrals even when every tunnel is unavailable.
			outcome = ""
			values["attempts"] = d.Attempts - 1
			values["next_attempt_at"] = now.Add(localFailureRetryDelay)
		case d.Attempts < maxNoticeAttempts:
			outcome = ""
			values["next_attempt_at"] = now.Add(time.Minute << (d.Attempts - 1))
		default:
			outcome = "failed"
		}
	}
	if outcome != "" {
		values["outcome"], values["finished_at"] = outcome, now
	}
	return db.Transaction(func(tx *gorm.DB) error {
		// A deferred attempt can reuse a number. Match its lease too.
		result := tx.Model(&model.NotificationDelivery{}).Where("id=? AND attempts=? AND next_attempt_at=? AND finished_at IS NULL", d.ID, d.Attempts, d.NextAttemptAt).Updates(values)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if outcome == "failed" {
			log.Printf("notification delivery failed (%s, %s, %s)", d.Channel, d.Kind, values["last_error_code"])
			// A broken mail server must not generate an endless alert loop.
			if d.Kind != "notification_failure" {
				return tx.Exec("SELECT queue_system_notice(current_date::text,'notification_failure')").Error
			}
		}
		return nil
	})
}

func cleanNotifications() {
	db := solitudes.System.DB
	// The sender pauses when no proxy is configured. Expire stale work
	// independently, leaving active leases to finish on their own.
	if err := db.Exec(`UPDATE notification_deliveries SET finished_at=now(),outcome='skipped'
 WHERE id IN (SELECT id FROM notification_deliveries
 WHERE finished_at IS NULL AND next_attempt_at<=now() AND coalesce(retried_at,created_at)<now()-interval '24 hours'
 ORDER BY next_attempt_at LIMIT 5000 FOR UPDATE SKIP LOCKED)`).Error; err != nil {
		log.Print("expired notification cleanup failed")
	}
	if err := db.Exec("DELETE FROM notification_deliveries WHERE id IN (SELECT id FROM notification_deliveries WHERE finished_at<now()-interval '30 days' LIMIT 5000 FOR UPDATE SKIP LOCKED)").Error; err != nil {
		log.Print("notification cleanup failed")
	}
	if err := db.Model(&model.Account{}).Where("telegram_link_expires_at<=now()").UpdateColumns(map[string]any{"telegram_link_hash": nil, "telegram_link_expires_at": nil}).Error; err != nil {
		log.Print("expired Telegram link cleanup failed")
	}
}

type noticeText struct{ zh, en string }

var notificationText = map[string]noticeText{
	"comment":              {"你的文章或动态有新评论", "New comment on your post"},
	"reply":                {"有人回复了你的评论", "New reply to your comment"},
	"mention":              {"有人提到了你", "You were mentioned"},
	"message":              {"你收到了一条私信", "New direct message"},
	"follow_request":       {"有人申请关注你", "New follow request"},
	"quote_request":        {"有人申请引用你的内容", "New quote request"},
	"follow":               {"你有一位新关注者", "New follower"},
	"like":                 {"有人赞了你的内容", "New like"},
	"repost":               {"有人转发了你的内容", "New repost"},
	"webmention":           {"其他网站引用或回复了你的文章", "New Webmention"},
	"report":               {"有新举报待处理", "New report to review"},
	"moderation":           {"有评论待审核", "Comment awaiting review"},
	"activity_failure":     {"联邦消息投递失败，请检查队列", "Check failed ActivityPub deliveries"},
	"webmention_failure":   {"站外通知投递失败，请检查队列", "Check failed Webmention deliveries"},
	"notification_failure": {"通知发送失败，请查看发送记录", "Check failed notification deliveries"},
}

var sendNotificationTelegram = notify.SendTelegram

// Return the destination passed to the transport, even on failure.
// An empty destination means processing stopped before sending.
func sendNotification(db *gorm.DB, d *model.NotificationDelivery) (string, error) {
	started := d.CreatedAt
	if d.RetriedAt != nil {
		started = *d.RetriedAt
	}
	if d.Attempts > maxNoticeAttempts || time.Since(started) > 24*time.Hour {
		return "", nil
	}
	cfg := solitudes.System.Config()
	if !validSiteDomain() {
		return "", nil
	}
	system := systemNotification(d.Kind)
	var a model.Account
	if d.Recipient != "system" {
		if err := db.Take(&a, "id=? AND disabled_at IS NULL AND email_verified_at IS NOT NULL", d.Recipient).Error; err != nil {
			return "", noticeLookupError(err)
		}
		if system && !a.Role.IsAdmin() {
			return "", nil
		}
		if !system && !slices.Contains(a.NotificationChoices(), d.Channel+":"+d.Kind) {
			return "", nil
		}
	} else if !system {
		return "", nil
	}
	var chat string
	switch d.Channel {
	case "email":
		if a.Email == "" || cfg.Email.Host == "" || cfg.Email.User == "" || system && cfg.SystemEmailDisabled {
			return "", nil
		}
	case "telegram":
		if system {
			if cfg.SystemTelegramDisabled || cfg.TGBotToken == "" || cfg.TGChatID == "" {
				return "", nil
			}
			chat = cfg.TGChatID
		} else {
			if !telegramBound(&a, cfg.TGBotToken) || a.TelegramBoundAt.After(d.CreatedAt) {
				return "", nil
			}
			chat = strconv.FormatInt(*a.TelegramChatID, 10)
		}
	default:
		return "", nil
	}
	path, err := notificationPath(db, &a, d)
	if err != nil || path == "" {
		return "", noticeLookupError(err)
	}
	text, ok := notificationText[d.Kind]
	if !ok {
		return "", nil
	}
	subject := text.zh + " / " + text.en
	if a.NotificationLanguage == "en" {
		subject = text.en
	} else if a.NotificationLanguage == "zh" {
		subject = text.zh
	}
	link := "https://" + cfg.Site.Domain + path
	if d.Channel == "telegram" {
		return chat, sendNotificationTelegram(cfg.TGBotToken, chat, subject+"\n"+link)
	}
	if d.Origin == "article" && d.Kind == "reply" {
		return sendArticleReplyNotice(db, &a, d, subject, link)
	}
	return a.Email, notify.SendNotice(a.Email, subject, link)
}

func noticeLookupError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	return err
}

func sendArticleReplyNotice(db *gorm.DB, a *model.Account, d *model.NotificationDelivery, subject, link string) (string, error) {
	var c, parent model.Comment
	if err := db.Select("id,account_id,reply_to,email_tracking_token").Take(&c, "id=?", d.EventID).Error; err != nil || c.ReplyTo == nil {
		return "", noticeLookupError(err)
	}
	// Remote replies carry no local receipt token.
	if c.EmailTrackingToken == nil {
		return a.Email, notify.SendNotice(a.Email, subject, link)
	}
	if err := db.Select("article_id,account_id,content,user_agent").Take(&parent, "id=? AND account_id=?", *c.ReplyTo, a.ID).Error; err != nil {
		return "", noticeLookupError(err)
	}
	recipient, err := replyNotificationRecipient(&parent)
	if err != nil || recipient == nil || commentAuthorIsRecipient(&c, recipient) {
		return "", noticeLookupError(err)
	}
	if err = notify.SendReplyNotice(recipient, *c.EmailTrackingToken, a.NotificationLanguage); err != nil {
		return recipient.Email, err
	}
	// The mailbox may load the receipt before acknowledging SMTP DATA.
	if err = db.Model(&c).Where("email_read_status IS NULL").UpdateColumn("email_read_status", "unread").Error; err != nil {
		log.Print("could not save private email receipt")
	}
	return recipient.Email, nil
}

func systemNotification(kind string) bool {
	switch kind {
	case "report", "moderation", "activity_failure", "webmention_failure", "notification_failure":
		return true
	}
	return false
}

// All links stay on this site. Private notices never contain a sender,
// snippet, external actor URL, title or the reason supplied by a reporter.
func notificationPath(db *gorm.DB, a *model.Account, d *model.NotificationDelivery) (string, error) {
	var count int64
	switch d.Origin {
	case "report":
		err := db.Model(&model.ContentReport{}).Where("id=? AND resolved_at IS NULL", d.EventID).Count(&count).Error
		if err != nil || count == 0 {
			return "", err
		}
		return "/admin/reports", nil
	case "moderation":
		err := db.Model(&model.Comment{}).Where("id=? AND is_spam AND NOT private AND NOT held_while_closed", d.EventID).Count(&count).Error
		if err != nil || count == 0 {
			return "", err
		}
		return "/admin/comments", nil
	case "activity_failure":
		return "/admin/fediverse/deliveries", nil
	case "webmention_failure":
		return "/admin/webmentions/outgoing", nil
	case "notification_failure":
		return "/admin/notifications?status=failed", nil
	case "follow_request":
		if !isFederated(a) {
			return "", nil
		}
		err := pendingFollowRequests(db, a).Where(model.FollowNoticeKey+"=?", d.EventID).Count(&count).Error
		if err != nil || count == 0 {
			return "", err
		}
		return libraryPath + "#requests", nil
	case "quote_request":
		if !isFederated(a) && !isReaderActor(a) {
			return "", nil
		}
		var g model.QuoteGrant
		if err := visibleQuoteRequests(db, a).Where("id=? AND state='pending'", d.EventID).Take(&g).Error; err != nil {
			return "", err
		}
		subject, err := readLocalSubject(db, g.Target, false)
		if err != nil || subject.Author.ID != a.ID || subject.blocks(g.Actor) || g.Actor == actorID(a.ID) {
			return "", err
		}
		// Quote approval is an authorization decision. A muted discussion
		// suppresses its replies and reactions, not consent requests.
		if isReaderActor(a) {
			return "/account#quotes", nil
		}
		return libraryPath + "#quotes", nil
	}
	notices, err := matchingNotifications(db, a, d)
	if err != nil || len(notices) != 1 {
		return "", err
	}
	if d.Origin == "follow" {
		return libraryPath + "#notifications", nil
	}
	if d.Kind == "message" {
		return "/following/private", nil
	}
	return notices[0].Link, nil
}
