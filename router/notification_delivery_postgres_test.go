//go:build postgres_test

package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/notify"
)

func notificationSite(t *testing.T) (*followingTestSite, http.Handler) {
	t.Helper()
	s := newFollowingTestSite(t, "indie")
	migrateProfilePageTables(t, s.db)
	if err := s.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}); err != nil {
		t.Fatal(err)
	}
	if err := model.MigrateNotifications(s.db); err != nil {
		t.Fatal(err)
	}
	old := activeOIDCProvider
	t.Cleanup(func() { activeOIDCProvider = old })
	return s, newApp()
}

func TestPostgresPersonalNotificationDefaults(t *testing.T) {
	s, app := notificationSite(t)
	if err := s.db.Model(&s.reader).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"reader-session", "author-session"} {
		req := httptest.NewRequest("GET", "https://example.test/account/notifications", nil)
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: session})
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s could not configure notifications: %d", session, w.Code)
		}
		if policy := w.Header().Get("Referrer-Policy"); policy != "same-origin" {
			t.Fatalf("notification form referrer policy = %q", policy)
		}
		doc, err := goquery.NewDocumentFromReader(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"comment", "reply", "mention", "message", "follow_request", "quote_request", "follow", "like", "repost", "webmention"} {
			for _, channel := range []string{"email", "telegram"} {
				key := channel + ":" + kind
				field := doc.Find(`input[name="channels"][value="` + key + `"]`)
				want := kind != "like" && kind != "repost" && key != "email:follow"
				if field.Length() != 1 || field.Is("[checked]") != want {
					t.Errorf("%s %s should be present and checked=%t", session, key, want)
				}
			}
		}
	}
}

func TestPostgresArticleAuthorReceivesCommentPrivately(t *testing.T) {
	s, app := notificationSite(t)
	port, received := startMailCatcher(t)
	mailFor(t, port)
	bindNoticeAccount(t, s, &s.author, 11, nil)
	telegram := captureTelegram(t)
	req := httptest.NewRequest("POST", "https://example.test/api/comment", bytes.NewBufferString(`{"content":"sensitive-comment-text","slug":"`+s.post.Slug+`","version":1}`))
	req.Header.Set("Origin", "https://example.test")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("save comment: %d %s", w.Code, w.Body)
	}
	// Delivery can be delayed until the article has a new version.
	if err := s.db.Create(&model.ArticleHistory{ArticleID: s.post.ID, Version: 1, Title: s.post.Title, Content: s.post.Content}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.post).Update("version", 2).Error; err != nil {
		t.Fatal(err)
	}
	for _, job := range scheduledJobs(time.Now()) {
		if job.name == "deliver notifications" {
			job.work()
		}
	}
	var cm model.Comment
	if err := s.db.Take(&cm, "article_id=?", s.post.ID).Error; err != nil {
		t.Fatal(err)
	}
	want := publicBaseURL() + articlePathOf(&s.post) + "/v1?thread=" + cm.ID + "#comment-" + cm.ID
	if len(*telegram) != 1 || !strings.HasPrefix((*telegram)[0], "11 ") || !strings.HasSuffix((*telegram)[0], "\n"+want) {
		t.Errorf("Telegram must link the author to the original comment: %v", *telegram)
	}
	select {
	case raw := <-received:
		message, err := mail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(quotedprintable.NewReader(message.Body))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(message.Header.Get("To"), s.author.Email) || strings.Contains(raw, s.reader.Email) || strings.Contains(string(body), "sensitive-comment-text") || !strings.Contains(string(body), want) {
			t.Error("author mail must include the original version link and no commenter email or body")
		}
	default:
		t.Fatal("administrator who owns this public article did not receive a comment notification")
	}
}

func notificationRequest(app http.Handler, session, path string, values url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "https://example.test"+path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://example.test")
	req.Header.Set("Accept-Language", "zh-CN")
	req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: session})
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	return w
}

func TestPostgresTelegramSetupStatus(t *testing.T) {
	_, app := notificationSite(t)
	cfg := solitudes.System.Config()
	const origin = "https://example.test"
	const token = "private-bot-token"
	oldCheck, oldSetup := notificationWebhook, notificationBot
	t.Cleanup(func() { notificationWebhook, notificationBot = oldCheck, oldSetup })
	var checks, setups int
	var failure error
	notificationWebhook = func(_ context.Context, key, callback string) error {
		checks++
		if key != token || callback != origin+telegramWebhookPath {
			t.Error("wrong bot or callback during status check")
		}
		return failure
	}
	notificationBot = func(_ context.Context, key, callback, secret string) (string, error) {
		setups++
		if key != token || callback != origin+telegramWebhookPath || secret != telegramWebhookSecret(token) {
			t.Error("setup did not use the saved bot and authenticated callback")
		}
		return "sample_bot", failure
	}
	request := func(method, session, source string, code int, status string) {
		t.Helper()
		req := httptest.NewRequest(method, origin+"/admin/settings/telegram", nil)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Origin", source)
		if session != "" {
			req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: session})
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		if w.Code != code || strings.Contains(w.Body.String(), token) {
			t.Fatalf("%s with session %q: status %d, expected %d and no credentials", method, session, w.Code, code)
		}
		if status != "" && (w.Body.String() != `{"status":"`+status+`"}` || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "private, no-store") {
			t.Errorf("%s: expected private status %q, got %s", method, status, w.Body)
		}
	}
	cfg.TGBotToken = ""
	request("GET", "author-session", origin, 200, "unconfigured")
	request("POST", "author-session", origin, 400, "")
	cfg.TGBotToken = token
	for _, method := range []string{"GET", "POST"} {
		request(method, "", origin, 302, "")
		request(method, "reader-session", origin, 403, "")
	}
	request("POST", "author-session", "https://other.example", 403, "")
	if checks != 0 || setups != 0 {
		t.Fatal("contacted Telegram without configuration or authorization")
	}
	for i, tc := range []struct {
		err   error
		state string
	}{
		{nil, "connected"}, {notify.ErrWebhookMissing, "available"}, {notify.ErrWebhookInUse, "occupied"},
		{notify.ErrTelegramToken, "token"}, {egress.ErrNoProxy, "proxy"}, {notify.ErrTelegramConnection, "network"},
		{errors.New("private response"), "failed"},
	} {
		failure = tc.err
		request("GET", "author-session", origin, 200, tc.state)
		if checks != i+1 || setups != 0 {
			t.Fatal("status check must query the webhook exactly once without changing it")
		}
	}
	failure = notify.ErrWebhookRejected
	request("POST", "author-session", origin, 200, "rejected")
	failure = nil
	request("POST", "author-session", origin, 200, "connected")
	if setups != 2 {
		t.Fatalf("setup calls = %d", setups)
	}
}

func TestPostgresNotificationSettingsAndBinding(t *testing.T) {
	s, app := notificationSite(t)
	cfg := solitudes.System.Config()
	cfg.TGBotToken = "shared-secret"
	old := notificationBot
	t.Cleanup(func() { notificationBot = old })
	calls := 0
	notificationBot = func(_ context.Context, token, callback, secret string) (string, error) {
		calls++
		if token != cfg.TGBotToken || callback != "https://example.test/api/telegram/webhook" {
			t.Errorf("wrong webhook destination")
		}
		return "sample_bot", nil
	}
	for _, origin := range []string{"null", "https://other.example", ""} {
		req := httptest.NewRequest("POST", "https://example.test"+notificationSettingsPath, strings.NewReader("action=link"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden || calls != 0 {
			t.Fatalf("binding with origin %q: status %d, bot calls %d", origin, w.Code, calls)
		}
	}
	for _, session := range []string{"", "reader-session", "author-session"} {
		w := notificationRequest(app, session, "/admin/settings/telegram", url.Values{})
		if session == "author-session" {
			if w.Code != 303 || calls != 1 || !strings.Contains(w.Header().Get("Location"), "connected") {
				t.Fatalf("admin setup %d %s", w.Code, w.Body)
			}
		} else if calls != 0 || w.Code == 200 {
			t.Fatalf("setup privilege escalation %s", session)
		}
	}
	save := func(session string, channels ...string) *httptest.ResponseRecorder {
		return notificationRequest(app, session, notificationSettingsPath, url.Values{"action": {"save"}, "channels": channels, "account_id": {s.author.ID}, "telegram_chat_id": {"33"}})
	}
	if w := save("reader-session", "email:comment", "telegram:follow"); w.Code != 303 {
		t.Fatalf("save %d: %s", w.Code, w.Body)
	}
	read := func(id string) model.Account {
		var a model.Account
		if err := s.db.Take(&a, "id=?", id).Error; err != nil {
			t.Fatal(err)
		}
		return a
	}
	if save("reader-session", "email:report").Code != 400 || save("reader-session", "email:comment", "email:comment").Code != 400 {
		t.Fatal("invalid or duplicate preference accepted")
	}
	if a := read(s.reader.ID); a.TelegramChatID != nil || !slices.Equal(a.NotificationChannels, []string{"email:comment", "telegram:follow"}) || a.NotificationLanguage != "zh" {
		t.Fatalf("wrong settings %+v", a.NotificationChannels)
	}
	if read(s.author.ID).NotificationChannels != nil {
		t.Fatal("preferences crossed account boundary")
	}
	if w := save("reader-session"); w.Code != 303 {
		t.Fatalf("all off %d", w.Code)
	}
	if a := read(s.reader.ID); a.NotificationChannels == nil || len(a.NotificationChoices()) != 0 {
		t.Fatal("all off reverted to defaults")
	}
	link := func(session string) string {
		w := notificationRequest(app, session, notificationSettingsPath, url.Values{"action": {"link"}})
		doc, err := goquery.NewDocumentFromReader(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		botLink := doc.Find("a[href^='https://t.me/'][rel~='noreferrer']")
		href, _ := botLink.Attr("href")
		key, ok := strings.CutPrefix(href, "https://t.me/sample_bot?start=")
		if w.Code != 200 || !ok || len(key) != 64 || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("invalid binding response %d", w.Code)
		}
		return key
	}
	start := func(key, kind, secret string, chat, from int) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"message":{"chat":{"id":%d,"type":%q},"from":{"id":%d},"text":"/start %s"}}`, chat, kind, from, key)
		req := httptest.NewRequest("POST", "https://example.test"+telegramWebhookPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		return w
	}
	secret := telegramWebhookSecret(cfg.TGBotToken)
	stale := link("reader-session")
	expired := link("reader-session")
	if err := s.db.Model(&s.reader).UpdateColumn("telegram_link_expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	start(expired, "private", secret, 88, 88)
	key := link("reader-session")
	if start(key, "private", "invalid", 88, 88).Code != 403 {
		t.Fatal("forged webhook accepted")
	}
	start(stale, "private", secret, 88, 88)
	start(key, "group", secret, 88, 88)
	start(key, "private", secret, 88, 89)
	if a := read(s.reader.ID); a.TelegramChatID != nil || a.TelegramLinkHash == nil || *a.TelegramLinkHash != telegramChallenge(cfg.TGBotToken, key) {
		t.Fatal("challenge leaked, spent or stored in clear text")
	}
	var done sync.WaitGroup
	var winners atomic.Int32
	for _, chat := range []int{81, 82} {
		done.Go(func() {
			w := start(key, "private", secret, chat, chat)
			if w.Code != 200 {
				t.Errorf("start %d: %s", w.Code, w.Body)
			}
			if strings.Contains(w.Body.String(), "sendMessage") {
				winners.Add(1)
			}
		})
	}
	done.Wait()
	bound := read(s.reader.ID)
	if winners.Load() != 1 || !telegramBound(&bound, cfg.TGBotToken) || bound.TelegramLinkHash != nil || telegramBound(&bound, "replacement") {
		t.Fatalf("binding not single-use: %d", winners.Load())
	}
	id := int(*bound.TelegramChatID)
	other := link("author-session")
	conflict := start(other, "private", secret, id, id)
	if conflict.Code != 200 || !strings.Contains(conflict.Body.String(), "already linked") || read(s.author.ID).TelegramLinkHash != nil {
		t.Error("chat conflict should consume the link and explain how to recover")
	}
	if read(s.author.ID).TelegramChatID != nil {
		t.Fatal("chat taken from another owner")
	}
	if w := notificationRequest(app, "reader-session", notificationSettingsPath, url.Values{"action": {"unlink"}}); w.Code != 303 {
		t.Fatalf("unlink %d", w.Code)
	}
	start(key, "private", secret, id, id)
	if read(s.reader.ID).TelegramChatID != nil {
		t.Fatal("replayed start restored revoked binding")
	}
	start(link("reader-session"), "private", secret, id, id)
	cfg.TGBotToken = "new-bot"
	start(link("author-session"), "private", telegramWebhookSecret(cfg.TGBotToken), id, id)
	owner := read(s.author.ID)
	if !telegramBound(&owner, cfg.TGBotToken) {
		t.Fatal("a stale bot prevented binding to the new bot")
	}

}

func requireNoticeWrite(t *testing.T, r *gorm.DB) {
	t.Helper()
	if r.Error != nil || r.RowsAffected == 0 {
		t.Fatalf("write failed (%d): %v", r.RowsAffected, r.Error)
	}
}

func bindNoticeAccount(t *testing.T, s *followingTestSite, a *model.Account, chat int64, channels pq.StringArray) {
	t.Helper()
	cfg := solitudes.System.Config()
	cfg.TGBotToken = "example-token"
	requireNoticeWrite(t, s.db.Model(a).Updates(map[string]any{"telegram_chat_id": chat, "telegram_bot_hash": secretHash(cfg.TGBotToken), "telegram_bound_at": time.Now().Add(-time.Hour), "notification_channels": channels}))
}

func captureTelegram(t *testing.T) *[]string {
	t.Helper()
	old := sendNotificationTelegram
	t.Cleanup(func() { sendNotificationTelegram = old })
	var got []string
	sendNotificationTelegram = func(token, chat, text string) error {
		if token != "example-token" || strings.Contains(text, "sensitive") || strings.Contains(text, "@") || !strings.Contains(text, "https://example.test/") {
			t.Errorf("unsafe telegram notification %q", text)
		}
		got = append(got, chat+" "+text)
		return nil
	}
	return &got
}

func TestPostgresNotificationOwnershipAndModeration(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	bindNoticeAccount(t, s, &s.author, 11, nil)
	bindNoticeAccount(t, s, &s.reader, 22, nil)
	cfg := solitudes.System.Config()
	cfg.TGChatID = "33"
	got := captureTelegram(t)
	expect := func(chats ...string) {
		t.Helper()
		deliverNotifications()
		var ids []string
		for _, m := range *got {
			ids = append(ids, strings.Fields(m)[0])
		}
		slices.Sort(ids)
		if !slices.Equal(ids, chats) {
			t.Fatalf("got chats %v want %v", ids, chats)
		}
		*got = nil
	}
	create := func(c model.Comment) model.Comment {
		t.Helper()
		c.ArticleID = &s.post.ID
		c.Content = "sensitive"
		c.Email = "sensitive@example.test"
		requireNoticeWrite(t, db.Create(&c))
		return c
	}
	parent := create(model.Comment{AccountID: &s.reader.ID})
	expect("11")
	owner := create(model.Comment{AccountID: &s.author.ID})
	expect()
	create(model.Comment{AccountID: &s.reader.ID, ReplyTo: &owner.ID})
	expect("11")
	create(model.Comment{AccountID: &s.author.ID, ReplyTo: &parent.ID})
	expect("22")
	create(model.Comment{AccountID: &s.reader.ID, ReplyTo: &parent.ID})
	expect("11")
	remote := model.Comment{RemoteAuthorURL: "https://remote.test/actor", Source: "activitypub", ReplyTo: &parent.ID, HeldWhileClosed: true}
	held := create(remote)
	expect()
	requireNoticeWrite(t, db.Model(&held).UpdateColumn("held_while_closed", false))
	expect("11", "22")
	requireNoticeWrite(t, db.Model(&held).UpdateColumn("is_spam", true))
	requireNoticeWrite(t, db.Model(&held).UpdateColumn("is_spam", false))
	expect()
	spam := create(model.Comment{IsSpam: true, AccountID: &s.reader.ID})
	expect("33")
	requireNoticeWrite(t, db.Model(&spam).UpdateColumn("is_spam", false))
	expect("11")
	remote.HeldWhileClosed = false
	create(remote)
	requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("muted_actors", pq.StringArray{remote.RemoteAuthorURL}))
	expect("22")
	create(remote)
	requireNoticeWrite(t, db.Create(&model.ArticleAction{Kind: "mute", ArticleID: s.post.ID, AccountID: s.reader.ID}))
	expect()
	requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("muted_actors", nil))
	create(remote)
	requireNoticeWrite(t, db.Model(&parent).UpdateColumn("is_spam", true))
	expect()
	create(model.Comment{AccountID: &s.reader.ID})
	requireNoticeWrite(t, db.Model(&s.post).UpdateColumn("visibility", "private"))
	expect()
	if err := model.MigrateNotifications(db); err != nil {
		t.Fatal(err)
	}
	expect()
}

func TestPostgresNotificationLeasesAndBoundedRetry(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	bindNoticeAccount(t, s, &s.author, 11, pq.StringArray{"telegram:comment"})
	makeEvent := func() model.Comment {
		c := model.Comment{AccountID: &s.reader.ID, ArticleID: &s.post.ID}
		requireNoticeWrite(t, db.Create(&c))
		return c
	}
	c := makeEvent()
	var workers sync.WaitGroup
	leases := make(chan *model.NotificationDelivery, 4)
	for range 4 {
		workers.Go(func() {
			d, err := claimNotification(db)
			if err != nil {
				t.Error(err)
			}
			if d != nil {
				leases <- d
			}
		})
	}
	workers.Wait()
	if len(leases) != 1 {
		t.Fatalf("concurrent workers got %d leases", len(leases))
	}
	lease := <-leases
	due := func() {
		requireNoticeWrite(t, db.Model(&model.NotificationDelivery{}).Where("event_id=? AND finished_at IS NULL", c.ID).UpdateColumn("next_attempt_at", time.Now().Add(-time.Second)))
	}
	due()
	again, err := claimNotification(db)
	if err != nil || again == nil || again.Attempts != 2 || again.ID != lease.ID {
		t.Fatalf("expired lease not recovered %v %v", again, err)
	}
	if err = finishNotification(db, lease, "99", nil); err != nil {
		t.Fatal(err)
	}
	if err = finishNotification(db, again, "", errors.New("sensitive")); err != nil {
		t.Fatal(err)
	}
	state := func() model.NotificationDelivery {
		var d model.NotificationDelivery
		if err := db.Take(&d, "event_id=? AND channel='telegram'", c.ID).Error; err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := state(); d.SentTo != "" || d.LastFailedTo != "" || d.FinishedAt != nil || time.Until(d.NextAttemptAt) < time.Minute {
		t.Fatalf("lost backoff after stale completion %+v", d)
	}
	old := sendNotificationTelegram
	t.Cleanup(func() { sendNotificationTelegram = old })
	calls := 0
	sendNotificationTelegram = func(string, string, string) error { calls++; return errors.New("sensitive") }
	for i := 2; i < maxNoticeAttempts; i++ {
		due()
		deliverNotifications()
	}
	if d := state(); d.LastFailedTo != "11" || d.SentTo != "" || d.LastErrorCode != "unknown" || d.LastFailedAt == nil || d.Outcome != "failed" || d.Attempts != maxNoticeAttempts || calls != maxNoticeAttempts-2 {
		t.Fatalf("retry exhaustion %+v calls %d", d, calls)
	}
	c = makeEvent()
	sendNotificationTelegram = func(string, string, string) error { calls++; return notify.ErrRejected }
	deliverNotifications()
	if d := state(); d.Outcome != "failed" || d.Attempts != 1 {
		t.Fatalf("permanent rejection retried %+v", d)
	}
	c = makeEvent()
	sendNotificationTelegram = func(string, string, string) error { calls++; return errors.New("temporary") }
	deliverNotifications()
	due()
	requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("telegram_chat_id", nil))
	deliverNotifications()
	if d := state(); d.LastFailedTo != "11" || d.SentTo != "" || d.Outcome != "skipped" || d.Attempts != 2 || calls != maxNoticeAttempts {
		t.Fatalf("unlinked chat retried %+v calls %d", d, calls)
	}
	var failures int64
	if err := db.Model(&model.NotificationDelivery{}).Where("kind='notification_failure' AND channel='telegram'").Count(&failures).Error; err != nil || failures != 1 {
		t.Fatalf("recursive failure alerts %d %v", failures, err)
	}
}

func TestPostgresNotificationFederationAndWebmentions(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	cfg := solitudes.System.Config()
	cfg.SystemEmailDisabled = true
	bindNoticeAccount(t, s, &s.author, 11, nil)
	got := captureTelegram(t)
	check := func(want ...string) {
		t.Helper()
		deliverNotifications()
		if len(*got) != len(want) {
			t.Fatalf("got %v, want %v", *got, want)
		}
		for i, part := range want {
			if !strings.HasPrefix((*got)[i], "11 ") || !strings.Contains((*got)[i], part) {
				t.Fatalf("unexpected delivery %s wanted %s", (*got)[i], part)
			}
		}
		*got = nil
	}
	actor := "https://remote.test/actor"
	follower := model.FediverseFollower{AccountID: s.author.ID, Pending: true, ActorID: actor, FollowID: actor + "/following", Inbox: actor + "/inbox"}
	requireNoticeWrite(t, db.Create(&follower))
	check("#requests")
	requireNoticeWrite(t, db.Model(&follower).UpdateColumn("pending", false))
	check("#notifications")
	grant := model.QuoteGrant{AccountID: s.author.ID, Target: articleObjectIDOf(&s.post), Actor: actor, Quote: actor + "/post", State: "pending", Excerpt: "sensitive"}
	requireNoticeWrite(t, db.Create(&grant))
	check("#quotes")
	mention := model.Webmention{ArticleID: s.post.ID, ArticleVersion: 1, Source: actor + "/ref", Status: "pending", Type: "reply", Content: "sensitive", NextCheckAt: time.Now()}
	requireNoticeWrite(t, db.Create(&mention))
	check()
	requireNoticeWrite(t, db.Model(&mention).Updates(map[string]any{"status": "verified", "held_while_closed": true}))
	check()
	requireNoticeWrite(t, db.Model(&mention).UpdateColumn("held_while_closed", false))
	check(articlePathOf(&s.post) + "/v1?thread=" + mention.ID + "#comment-" + mention.ID)
	requireNoticeWrite(t, db.Model(&mention).UpdateColumn("status", "verified"))
	requireNoticeWrite(t, db.Create(&model.ArticleLike{ArticleID: s.post.ID, AccountID: s.reader.ID}))
	check()
	recipient := func(id, visibility string, held bool) model.RemotePostRecipient {
		t.Helper()
		p := model.RemotePost{ObjectID: actor + "/" + id, Kind: model.FollowKindFediverse, AuthorID: actor, Content: "sensitive", Visibility: visibility, PublishedAt: time.Now()}
		requireNoticeWrite(t, db.Create(&p))
		r := model.RemotePostRecipient{PostID: p.ID, AccountID: s.author.ID, ReceivedAt: time.Now(), Mentioned: visibility == "direct", PublicMention: visibility == "public", HeldAsSpam: held}
		requireNoticeWrite(t, db.Create(&r))
		return r
	}
	direct := recipient("dm", "direct", true)
	check()
	requireNoticeWrite(t, db.Model(&direct).UpdateColumn("held_as_spam", false))
	check("/following/private")
	pub := recipient("named", "public", false)
	check("/following/posts/" + pub.PostID)
	withdrawn := recipient("deleted", "direct", false)
	requireNoticeWrite(t, db.Delete(&withdrawn))
	check()
	requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("blocked_actors", pq.StringArray{actor}))
	recipient("blocked", "direct", false)
	check()
	requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("blocked_actors", nil))
	root := model.RemotePost{ObjectID: actor + "/root", AuthorID: actor, Kind: model.FollowKindFediverse, PublishedAt: time.Now()}
	requireNoticeWrite(t, db.Create(&root))
	parent := model.Comment{RemotePostID: &root.ID, AccountID: &s.author.ID}
	requireNoticeWrite(t, db.Create(&parent))
	recipient("copy", "public", false)
	object := actor + "/copy"
	answer := model.Comment{RemotePostID: &root.ID, ReplyTo: &parent.ID, RemoteID: &object, RemoteAuthorURL: actor, Source: "activitypub", Content: "sensitive"}
	requireNoticeWrite(t, db.Create(&answer))
	check("#d-" + answer.ID)
}

func TestPostgresReactionNotificationWithdrawal(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	bindNoticeAccount(t, s, &s.author, 11, pq.StringArray{"telegram:like", "telegram:repost"})
	got := captureTelegram(t)
	parent := model.Comment{AccountID: &s.author.ID, ArticleID: &s.post.ID}
	requireNoticeWrite(t, db.Create(&parent))
	for _, action := range []string{"like", "announce", "save"} {
		requireNoticeWrite(t, db.Create(&model.CommentReaction{CommentID: parent.ID, AccountID: &s.reader.ID, Kind: action}))
	}
	requireNoticeWrite(t, db.Create(&model.ArticleLike{AccountID: s.reader.ID, ArticleID: s.post.ID}))
	boost := model.ArticleAction{ArticleID: s.post.ID, AccountID: s.reader.ID, Kind: "announce"}
	requireNoticeWrite(t, db.Create(&boost))
	requireNoticeWrite(t, db.Delete(&boost))
	for _, src := range []string{"https://remote.test/like", "https://remote.test/replay"} {
		requireNoticeWrite(t, db.Create(&model.Webmention{ArticleID: s.post.ID, RemoteActorID: "https://remote.test/actor", Type: "like", Source: src, Status: "verified", NextCheckAt: time.Now()}))
	}
	deliverNotifications()
	if len(*got) != 4 || strings.Count(strings.Join(*got, "\n"), "#comment-"+parent.ID) != 2 || strings.Count(strings.Join(*got, "\n"), "New repost") != 1 {
		t.Fatalf("favorites, undo or duplicate actor counted: %v", *got)
	}
}

func TestPostgresSystemNotificationRecipients(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	bindNoticeAccount(t, s, &s.reader, 22, nil)
	cfg := solitudes.System.Config()
	cfg.TGChatID = "33"
	got := captureTelegram(t)
	port, received := startMailCatcher(t)
	mailFor(t, port)
	now := time.Now()
	admin := model.Account{Email: "second@example.test", Role: model.RoleAdmin, EmailVerifiedAt: &now}
	requireNoticeWrite(t, db.Create(&admin))
	report := model.ContentReport{ReporterID: s.reader.ID, TargetID: s.author.ID, Kind: "user", Reason: "sensitive"}
	requireNoticeWrite(t, db.Create(&report))
	deliverNotifications()
	if len(*got) != 1 || !strings.HasPrefix((*got)[0], "33 ") || !strings.Contains((*got)[0], "/admin/reports") {
		t.Fatalf("report went to wrong chat %v", *got)
	}
	if len(received) != 2 {
		t.Fatalf("expected both administrators, got %d", len(received))
	}
	mails := <-received + <-received
	if !strings.Contains(mails, s.author.Email) || !strings.Contains(mails, admin.Email) || strings.Contains(mails, s.reader.Email) || strings.Contains(mails, "sensitive") {
		t.Fatal("report email recipients or privacy")
	}
	report = model.ContentReport{ReporterID: s.reader.ID, TargetID: s.post.ID, Kind: "article", Reason: "sensitive"}
	requireNoticeWrite(t, db.Create(&report))
	requireNoticeWrite(t, db.Model(&admin).UpdateColumn("role", "editor"))
	cfg.SystemTelegramDisabled = true
	deliverNotifications()
	if len(*got) != 1 || len(received) != 1 || !strings.Contains(<-received, s.author.Email) {
		t.Fatal("demoted administrator or disabled chat notified")
	}
	cfg.SystemEmailDisabled = true
	cfg.SystemTelegramDisabled = false
	for i := range 2 {
		requireNoticeWrite(t, db.Create(&model.FediverseDelivery{AccountID: s.author.ID, Inbox: "https://example.test/inbox", Failed: true, Payload: "sensitive", ObjectID: fmt.Sprint(i)}))
	}
	deliverNotifications()
	if len(received) != 0 || len(*got) != 2 || !strings.Contains((*got)[1], "/admin/fediverse/deliveries") {
		t.Fatalf("failure alert not coalesced %v", *got)
	}
	mention := model.OutgoingWebmention{ArticleID: &s.post.ID, Source: "https://example.test/article", Target: "https://remote.test/article", NextAttemptAt: time.Now()}
	requireNoticeWrite(t, db.Create(&mention))
	requireNoticeWrite(t, db.Model(&mention).Updates(map[string]any{"status": "failed", "error": "sensitive"}))
	deliverNotifications()
	if len(*got) != 3 || !strings.Contains((*got)[2], "/admin/webmentions/outgoing") {
		t.Fatalf("missing webmention failure alert %v", *got)
	}
}

func TestPostgresNotificationRecipientChanges(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	port, received := startMailCatcher(t)
	mailFor(t, port)
	post := func(tx *gorm.DB) model.Comment {
		t.Helper()
		c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID}
		requireNoticeWrite(t, tx.Create(&c))
		return c
	}
	stop := errors.New("cancel comment")
	if err := db.Transaction(func(tx *gorm.DB) error { post(tx); return stop }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&model.NotificationDelivery{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("rolled back comment left %d notices: %v", count, err)
	}
	update := func(values map[string]any) {
		t.Helper()
		requireNoticeWrite(t, db.Model(&s.author).UpdateColumns(values))
	}
	current := "current@example.test"
	comment := post(db)
	update(map[string]any{"email": current, "pending_email": "pending@example.test", "email_verified_at": time.Now()})
	var senders sync.WaitGroup
	for range 3 {
		senders.Go(deliverNotifications)
	}
	senders.Wait()
	if len(received) != 1 {
		t.Fatalf("expected one delivery to current address, got %d", len(received))
	}
	if m := <-received; !strings.Contains(m, current) || strings.Contains(m, "pending@example.test") || strings.Contains(m, "ada@example.test") {
		t.Fatal("mail delivered to old or pending address")
	}
	var saved model.NotificationDelivery
	if err := db.Take(&saved, "event_id=? AND channel='email'", comment.ID).Error; err != nil || saved.SentTo != current || saved.LastFailedTo != "" {
		t.Fatalf("incorrect recorded email after change: %+v, %v", saved, err)
	}
	post(db)
	update(map[string]any{"email_verified_at": nil})
	deliverNotifications()
	post(db)
	update(map[string]any{"email_verified_at": time.Now()})
	deliverNotifications()
	post(db)
	update(map[string]any{"disabled_at": time.Now()})
	deliverNotifications()
	update(map[string]any{"disabled_at": nil})
	post(db)
	update(map[string]any{"notification_channels": pq.StringArray{}})
	deliverNotifications()
	post(db)
	update(map[string]any{"notification_channels": nil})
	deliverNotifications()
	if len(received) != 0 {
		t.Fatalf("inactive, opted out or unverified account got %d notices", len(received))
	}
	bindNoticeAccount(t, s, &s.author, 17, pq.StringArray{"telegram:comment"})
	got := captureTelegram(t)
	post(db)
	update(map[string]any{"telegram_bound_at": time.Now(), "telegram_chat_id": int64(19)})
	expired := post(db)
	requireNoticeWrite(t, db.Model(&model.NotificationDelivery{}).Where("event_id=?", expired.ID).UpdateColumn("created_at", time.Now().Add(-25*time.Hour)))
	first := post(db)
	for range notificationLimit {
		post(db)
	}
	deliverNotifications()
	if len(*got) != notificationLimit+1 || !strings.Contains((*got)[0], first.ID) || !strings.HasPrefix((*got)[0], "19 ") {
		t.Fatalf("rebound, expired or outside preview window: %v", *got)
	}
	requireNoticeWrite(t, db.Model(&model.NotificationDelivery{}).Where("event_id=?", expired.ID).UpdateColumn("finished_at", time.Now().Add(-31*24*time.Hour)))
	update(map[string]any{"telegram_link_expires_at": time.Now().Add(-time.Hour), "telegram_link_hash": "expired"})
	pending := post(db)
	cleanNotifications()
	var a model.Account
	if err := db.Take(&a, "id=?", s.author.ID).Error; err != nil || a.TelegramLinkHash != nil || a.TelegramLinkExpiresAt != nil || !telegramBound(&a, solitudes.System.Config().TGBotToken) {
		t.Fatalf("invalid cleanup %v", err)
	}
	for event, want := range map[string]int64{expired.ID: 0, first.ID: 1, pending.ID: 1} {
		if err := db.Model(&model.NotificationDelivery{}).Where("event_id=?", event).Count(&count).Error; err != nil || count != want {
			t.Fatalf("retained %d rows for %s want %d: %v", count, event, want, err)
		}
	}
}

func TestPostgresNotificationRequestVisibility(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	bindNoticeAccount(t, s, &s.author, 11, nil)
	got := captureTelegram(t)
	actor := "https://remote.test/muted"
	requireNoticeWrite(t, db.Create(&model.FediverseFollower{AccountID: s.author.ID, Pending: true, ActorID: actor, FollowID: actor + "/following", Inbox: actor + "/inbox"}))
	requireNoticeWrite(t, db.Create(&model.QuoteGrant{AccountID: s.author.ID, Target: articleObjectIDOf(&s.post), Actor: actor, Quote: actor + "/post", State: "pending"}))
	for _, muted := range []bool{false, true} {
		if muted {
			s.author.MutedActors = pq.StringArray{actor}
			requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("muted_actors", s.author.MutedActors))
		}
		var o personalOverview
		if err := o.loadReading(db, &s.author); err != nil {
			t.Fatal(err)
		}
		want := int64(1)
		if muted {
			want = 0
		}
		if o.Requests != want || o.Quotes != want {
			t.Errorf("muted=%t: pending follows=%d quotes=%d, want %d each", muted, o.Requests, o.Quotes, want)
		}
	}
	deliverNotifications()
	if len(*got) != 0 {
		t.Fatalf("muted requests escaped to Telegram: %v", *got)
	}
	requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("muted_actors", nil))
	root := model.RemotePost{ObjectID: actor + "/root", AuthorID: actor, Kind: model.FollowKindFediverse, PublishedAt: time.Now()}
	requireNoticeWrite(t, db.Create(&root))
	parent := model.Comment{RemotePostID: &root.ID, AccountID: &s.author.ID}
	requireNoticeWrite(t, db.Create(&parent))
	requireNoticeWrite(t, db.Create(&model.Comment{RemotePostID: &root.ID, ReplyTo: &parent.ID, RemoteAuthorURL: actor, Source: "activitypub"}))
	requireNoticeWrite(t, db.Model(&root).UpdateColumn("deleted_at", time.Now()))
	deliverNotifications()
	if len(*got) != 0 {
		t.Fatalf("deleted discussion generated a notification: %v", *got)
	}
}

func TestPostgresNotificationSMTPRejection(t *testing.T) {
	s, _ := notificationSite(t)
	mailFor(t, 2525)
	old := notify.DialSMTP
	t.Cleanup(func() { notify.DialSMTP = old })
	cfg := solitudes.System.Config()
	cfg.SystemEmailDisabled = true
	for _, status := range []int{450, 550} {
		notify.DialSMTP = func(context.Context, string, string) (net.Conn, error) {
			conn, server := net.Pipe()
			go func() {
				defer server.Close()
				fmt.Fprintf(server, "%d Unable to accept mail\r\n", status)
			}()
			return conn, nil
		}
		c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID}
		requireNoticeWrite(t, s.db.Create(&c))
		deliverNotifications()
		var d model.NotificationDelivery
		if err := s.db.Take(&d, "event_id=? AND channel='email'", c.ID).Error; err != nil {
			t.Fatal(err)
		}
		if d.LastFailedAt == nil || d.LastErrorCode != fmt.Sprintf("smtp.greeting.%d", status) || d.Attempts != 1 || status == 450 && (d.FinishedAt != nil || d.NextAttemptAt.Before(time.Now())) || status == 550 && (d.FinishedAt == nil || d.Outcome != "failed") {
			t.Errorf("SMTP %d: attempts=%d outcome=%q finished=%v", status, d.Attempts, d.Outcome, d.FinishedAt)
		}
	}
}

func TestPostgresNotificationInboxLabels(t *testing.T) {
	s, _ := notificationSite(t)
	c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID}
	requireNoticeWrite(t, s.db.Create(&c))
	p := model.RemotePost{ObjectID: "https://remote.test/inbox", Kind: model.FollowKindFediverse, AuthorID: "https://remote.test/user", AuthorName: "Visitor", Content: "sensitive", Visibility: "direct", PublishedAt: time.Now()}
	requireNoticeWrite(t, s.db.Create(&p))
	requireNoticeWrite(t, s.db.Create(&model.RemotePostRecipient{PostID: p.ID, AccountID: s.author.ID, ReceivedAt: time.Now(), Mentioned: true}))
	code, body, _ := s.page(t, "GET", libraryPath, "author-session", nil)
	if code != 200 || !strings.Contains(body, "commented on your post") || !strings.Contains(body, "sent you a direct message") || strings.Contains(body, "sensitive") {
		t.Fatalf("private message and comment need distinct labels without sharing content (status %d)", code)
	}
}

// No remote worker runs while the proxy is unconfigured. Old jobs must
// still expire, without changing a valid lease or any fresh pending work.
func TestPostgresNotificationMaintenanceWithoutDelivery(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	bindNoticeAccount(t, s, &s.author, 13, pq.StringArray{"telegram:comment"})
	got := captureTelegram(t)
	create := func() model.Comment {
		t.Helper()
		c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID}
		requireNoticeWrite(t, db.Create(&c))
		return c
	}
	stale, leased, fresh := create(), create(), create()
	requireNoticeWrite(t, db.Model(&model.NotificationDelivery{}).Where("event_id IN ?", []string{stale.ID, leased.ID}).UpdateColumn("created_at", time.Now().Add(-25*time.Hour)))
	requireNoticeWrite(t, db.Model(&model.NotificationDelivery{}).Where("event_id=?", leased.ID).UpdateColumns(map[string]any{"attempts": 1, "next_attempt_at": time.Now().Add(2 * time.Minute)}))
	cleanNotifications()
	for _, c := range []model.Comment{stale, leased, fresh} {
		var d model.NotificationDelivery
		if err := db.Take(&d, "event_id=?", c.ID).Error; err != nil {
			t.Fatal(err)
		}
		if c.ID == stale.ID {
			if d.FinishedAt == nil || d.Outcome != "skipped" || d.Attempts != 0 {
				t.Error("expired work still awaiting proxy recovery")
			}
		} else if d.FinishedAt != nil || d.Outcome != "" {
			t.Error("fresh or in-flight delivery canceled")
		}
	}
	requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("email_verified_at", nil))
	deliverNotifications()
	if len(*got) != 0 {
		t.Error("Telegram delivered after recipient lost account access")
	}
}

func TestPostgresNotificationTunnelDeferralAndRecovery(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	job := model.NotificationDelivery{Channel: "email", Kind: "reply", Origin: "article", Recipient: s.reader.ID, EventID: s.post.ID, Attempts: maxNoticeAttempts - 1, NextAttemptAt: time.Now().Add(-time.Minute)}
	requireNoticeWrite(t, db.Create(&job))
	read := func() model.NotificationDelivery {
		t.Helper()
		var saved model.NotificationDelivery
		if err := db.Take(&saved, job.ID).Error; err != nil {
			t.Fatal(err)
		}
		return saved
	}
	claim := func() *model.NotificationDelivery {
		t.Helper()
		d, err := claimNotification(db)
		if err != nil || d == nil || d.ID != job.ID || d.Attempts != maxNoticeAttempts {
			t.Fatalf("claim: %+v %v", d, err)
		}
		return d
	}
	lease := claim()
	before := time.Now().Add(-time.Millisecond)
	if err := finishNotification(db, lease, "before@example.test", http.ErrSchemeMismatch); err != nil {
		t.Fatal(err)
	}
	pending := read()
	if pending.LastFailedTo != "before@example.test" || pending.SentTo != "" || pending.FinishedAt != nil || pending.Outcome != "" || pending.Attempts != maxNoticeAttempts-1 || pending.LastErrorCode != "non_tls_response" || pending.LastFailedAt == nil || pending.LastFailedAt.Before(before) || pending.NextAttemptAt.Sub(*pending.LastFailedAt) != localFailureRetryDelay {
		t.Fatalf("wrong deferral: %+v", pending)
	}
	if d, err := claimNotification(db); err != nil || d != nil {
		t.Fatalf("early lease: %+v %v", d, err)
	}
	requireNoticeWrite(t, db.Model(&job).UpdateColumn("next_attempt_at", time.Now().Add(-time.Second)))
	retry := claim()
	if err := finishNotification(db, lease, "expired@example.test", notify.ErrRejected); err != nil {
		t.Fatal(err)
	}
	if d := read(); d.LastFailedTo != pending.LastFailedTo || d.FinishedAt != nil || !d.NextAttemptAt.Equal(retry.NextAttemptAt) || d.LastErrorCode != pending.LastErrorCode {
		t.Fatalf("expired lease overwrote new attempt: %+v", d)
	}
	if err := finishNotification(db, retry, "after@example.test", nil); err != nil {
		t.Fatal(err)
	}
	if d := read(); d.SentTo != "after@example.test" || d.LastFailedTo != pending.LastFailedTo || d.FinishedAt == nil || d.Outcome != "sent" || d.Attempts != maxNoticeAttempts || d.LastErrorCode != pending.LastErrorCode || d.LastFailedAt == nil || !d.LastFailedAt.Equal(*pending.LastFailedAt) {
		t.Fatalf("lost recovery history: %+v", d)
	}
	var alerts int64
	if err := db.Model(&model.NotificationDelivery{}).Where("kind='notification_failure'").Count(&alerts).Error; err != nil || alerts != 0 {
		t.Fatalf("unexpected failure alerts: %d %v", alerts, err)
	}
}

func TestPostgresNotificationProxyDeferralExpires(t *testing.T) {
	s, _ := notificationSite(t)
	db := s.db
	job := model.NotificationDelivery{Channel: "telegram", Kind: "reply", Origin: "article", Recipient: s.reader.ID, EventID: s.post.ID, NextAttemptAt: time.Now().Add(-time.Minute)}
	requireNoticeWrite(t, db.Create(&job))
	for range 2 {
		d, err := claimNotification(db)
		if err != nil || d == nil || d.ID != job.ID || d.Attempts != 1 {
			t.Fatalf("claim: %+v, %v", d, err)
		}
		if err := finishNotification(db, d, "51", &egress.LocalError{Err: notify.ErrTelegramConnection}); err != nil {
			t.Fatal(err)
		}
		requireNoticeWrite(t, db.Model(&job).UpdateColumn("next_attempt_at", time.Now().Add(-time.Minute)))
	}
	requireNoticeWrite(t, db.Model(&job).UpdateColumn("created_at", time.Now().Add(-25*time.Hour)))
	cleanNotifications()
	var saved model.NotificationDelivery
	if err := db.Take(&saved, job.ID).Error; err != nil {
		t.Fatal(err)
	}
	if saved.Outcome != "skipped" || saved.FinishedAt == nil || saved.Attempts != 0 || saved.LastErrorCode != "proxy" || saved.LastFailedAt == nil {
		t.Fatalf("expired deferral: %+v", saved)
	}
	if d, err := claimNotification(db); err != nil || d != nil {
		t.Fatalf("expired job claimed: %+v, %v", d, err)
	}
}
