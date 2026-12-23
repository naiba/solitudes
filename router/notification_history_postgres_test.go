//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/lib/pq"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func notificationHistoryPage(t *testing.T, app http.Handler, session, path string, status int) *goquery.Selection {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "https://example.test"+path, nil)
	req.Header.Set("Accept-Language", "zh-CN")
	if session != "" {
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: session})
	}
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("GET %s as %q returned %d, want %d", path, session, w.Code, status)
	}
	if status != 200 {
		return nil
	}
	if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") || w.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("unsafe browser policy for %s", path)
	}
	doc, err := goquery.NewDocumentFromReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Find("#admin-navigation a[aria-current=page]").AttrOr("href", "") != req.URL.Path || doc.Find(".notification-history").Length() != 1 {
		t.Fatalf("missing navigation or history on %s", path)
	}
	return doc.Find(".notification-history")
}

func TestPostgresNotificationHistoryAccessAndFilters(t *testing.T) {
	s, app := notificationSite(t)
	const personal = "/account/notifications/deliveries"
	const admin = "/admin/notifications"
	get := func(session, path string, status int) *goquery.Selection {
		t.Helper()
		return notificationHistoryPage(t, app, session, path, status)
	}
	get("", personal, 302)
	get("", admin, 302)
	get("reader-session", admin, 403)
	if !strings.Contains(get("reader-session", personal, 200).Text(), "没有符合条件的发送记录") {
		t.Fatal("missing empty state")
	}
	requireNoticeWrite(t, s.db.Model(&s.reader).Update("role", model.RoleUser))
	get("reader-session", admin, 403)
	get("reader-session", personal+"?kind=report", 400)
	for _, query := range []string{"page=0", "page=1001", "kind=unknown", "channel=sms", "status=retry"} {
		get("author-session", admin+"?"+query, 400)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	later := now.Add(time.Hour)
	bindNoticeAccount(t, s, &s.reader, 904211, nil)
	requireNoticeWrite(t, s.db.Model(&s.reader).UpdateColumn("pending_email", "pending@example.test"))
	cfg := solitudes.System.Config()
	cfg.TGChatID = "-1006150001"
	deliveries := []model.NotificationDelivery{
		{Recipient: s.reader.ID, Channel: "email", Kind: "reply", Outcome: "failed", Attempts: 6, FinishedAt: &now, LastFailedTo: "former@example.test"},
		{Recipient: s.author.ID, Channel: "telegram", Kind: "comment", Outcome: "sent", Attempts: 1, PriorAttempts: 6, FinishedAt: &now, LastErrorCode: "telegram.429", LastFailedAt: &now, SentTo: "872361", LastFailedTo: "872361"},
		{Recipient: s.author.ID, Channel: "email", Kind: "moderation", Outcome: "skipped", FinishedAt: &now},
		{Recipient: "system", Channel: "telegram", Kind: "report", LastFailedAt: &now, LastErrorCode: "proxy"},
		{Recipient: s.reader.ID, Channel: "telegram", Kind: "message", Attempts: 1, Outcome: "failed", FinishedAt: &now, LastErrorCode: "telegram.403", LastFailedAt: &now},
		{Recipient: "01234567-1234-1234-1234-0123456789ab", Channel: "email", Kind: "reply", Attempts: 1, Outcome: "failed", FinishedAt: &now, LastErrorCode: "smtp.recipient.550", LastFailedAt: &now},
	}
	for i := range deliveries {
		d := &deliveries[i]
		d.Origin, d.EventID, d.NextAttemptAt = "article", fmt.Sprintf("private-event-%d", i), later
	}
	requireNoticeWrite(t, s.db.Create(&deliveries))
	member := get("reader-session", personal+"?recipient="+s.author.ID+"&queued=1", 200)
	if member.Find("tbody tr").Length() != 2 || member.Find("tbody form, code, [role=status], option[value=report], a[href^='/admin/']").Length() != 0 ||
		!strings.Contains(member.Text(), "未记录失败原因") || !strings.Contains(member.Text(), "机器人无权") {
		t.Fatalf("personal scope and redaction: %s", member.Text())
	}
	own := get("author-session", personal, 200)
	if own.Find("tbody tr").Length() != 1 || own.Find("[data-status=sent]").Length() != 1 ||
		!strings.Contains(own.Text(), "已尝试 7 次") || !strings.Contains(own.Text(), "发送过于频繁") {
		t.Fatalf("system email shown in personal history or missing earlier failure: %s", own.Text())
	}
	all := get("author-session", admin, 200)
	if all.Find("tbody tr").Length() != len(deliveries) || all.Find("tbody form").Length() != 3 ||
		all.Find("a[href='/admin/users/"+s.reader.ID+"']").Length() != 2 {
		t.Fatalf("wrong site-wide history: %s", all.Text())
	}
	for _, want := range []string{"smtp.recipient.550", "对方拒收", "管理群聊", "账号已删除", "已尝试 0 次", "出站代理不可用", "下次尝试"} {
		if !strings.Contains(all.Find("tbody").Text(), want) {
			t.Errorf("history missing %q", want)
		}
	}
	pending := all.Find("[data-status=pending]").Closest("tr").Find(".notification-details time")
	for i, want := range []time.Time{later, now} {
		got, err := time.Parse(time.RFC3339, pending.Eq(i).AttrOr("datetime", ""))
		if err != nil || !got.Equal(want.Truncate(time.Second)) {
			t.Errorf("pending notification time %d = %v, want %v", i, got, want)
		}
	}
	for _, want := range []string{"former@example.test", "当前聊天 ID", "904211", "872361", cfg.TGChatID, "当前邮箱", s.author.Email, "未记录地址"} {
		if !strings.Contains(all.Find(".notification-recipient").Text(), want) {
			t.Errorf("recipient missing %q", want)
		}
	}
	if got := member.Find(".notification-recipient bdi").Map(func(_ int, el *goquery.Selection) string { return el.Text() }); strings.Join(got, ",") != "904211,former@example.test" {
		t.Fatalf("member destinations: %v", got)
	}
	if got := own.Find(".notification-recipient bdi"); got.Length() != 1 || got.Text() != "872361" {
		t.Fatalf("duplicate destination or system chat exposed: %s", own.Text())
	}
	for _, page := range []*goquery.Selection{all, member, own} {
		html, err := page.Html()
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{"private-event-", s.reader.Email, "pending@example.test", cfg.TGBotToken, secretHash(cfg.TGBotToken)} {
			if strings.Contains(html, private) {
				t.Fatal("event, credential or unrelated email in history")
			}
		}
		if page != all && (strings.Contains(html, cfg.TGChatID) || strings.Contains(html, s.author.Email)) {
			t.Fatal("management destinations in personal history")
		}
	}
	for kind := range notificationText {
		option := "option[value='" + kind + "']"
		if all.Find(option).Length() != 1 || (member.Find(option).Length() == 1) == systemNotification(kind) {
			t.Errorf("notification kind visibility for %s", kind)
		}
	}
	for filter, count := range map[string]int{"status=pending": 1, "status=skipped": 1, "channel=email": 3, "status=sent": 1, "kind=reply&channel=email&status=failed": 2, "kind=report&channel=email": 0} {
		if n := get("author-session", admin+"?"+filter, 200).Find("tbody tr").Length(); n != count {
			t.Errorf("%s returned %d records, want %d", filter, n, count)
		}
	}
}

func TestPostgresNotificationHistoryDestinationChanges(t *testing.T) {
	s, app := notificationSite(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	bindNoticeAccount(t, s, &s.reader, 845612, nil)
	rows := []model.NotificationDelivery{
		{Origin: "article", EventID: "changed", Recipient: s.reader.ID, Channel: "email", Kind: "reply",
			Outcome: "sent", Attempts: 2, FinishedAt: &now, LastFailedAt: &now, LastErrorCode: "smtp.recipient.450",
			SentTo: "sent@example.test", LastFailedTo: "rejected@example.test"},
		{Origin: "article", EventID: "pending", Recipient: s.reader.ID, Channel: "email", Kind: "reply"},
		{Origin: "article", EventID: "earlier", Recipient: s.reader.ID, Channel: "telegram", Kind: "reply", Outcome: "sent", SentTo: "451218", FinishedAt: &now},
		{Origin: "article", EventID: "unrecorded", Recipient: s.reader.ID, Channel: "telegram", Kind: "reply"},
	}
	for i := range rows {
		rows[i].NextAttemptAt, rows[i].CreatedAt = now, now
	}
	requireNoticeWrite(t, s.db.Create(&rows))
	requireNoticeWrite(t, s.db.Model(&s.reader).UpdateColumns(map[string]any{"email": "new@example.test", "pending_email": "waiting@example.test"}))
	for session, path := range map[string]string{"reader-session": "/account/notifications/deliveries", "author-session": "/admin/notifications"} {
		page := notificationHistoryPage(t, app, session, path+"?channel=email", 200)
		sent := page.Find("[data-status=sent]").Closest("tr").Find(".notification-recipient")
		pending := page.Find("[data-status=pending]").Closest("tr").Find(".notification-recipient")
		if sent.Find(".notification-destination bdi").Text() != "sent@example.test" || sent.Find("small bdi").Text() != "rejected@example.test" ||
			pending.Find("bdi").Text() != "new@example.test" || !strings.Contains(pending.Text(), "当前邮箱") || strings.Contains(page.Text(), "waiting@example.test") {
			t.Fatalf("wrong email history: %s", page.Text())
		}
	}
	checkChat := func(want string) {
		t.Helper()
		page := notificationHistoryPage(t, app, "reader-session", "/account/notifications/deliveries?channel=telegram", 200)
		sent := page.Find("[data-status=sent]").Closest("tr").Find(".notification-recipient")
		pending := page.Find("[data-status=pending]").Closest("tr").Find(".notification-recipient")
		if sent.Find("bdi").Text() != "451218" || pending.Find("bdi").Text() != want || (want == "" && !strings.Contains(pending.Text(), "未记录地址")) {
			t.Fatalf("wrong chat history: %s", page.Text())
		}
	}
	checkChat("845612")
	solitudes.System.Config().TGBotToken = "rotated-token"
	checkChat("")
	requireNoticeWrite(t, s.db.Model(&s.reader).UpdateColumn("telegram_chat_id", nil))
	solitudes.System.Config().TGBotToken = "example-token"
	checkChat("")
	requireNoticeWrite(t, s.db.Model(&s.reader).UpdateColumns(map[string]any{"telegram_chat_id": 958932, "telegram_bound_at": now.Add(time.Second)}))
	checkChat("")
}

func TestPostgresNotificationHistoryPagination(t *testing.T) {
	s, app := notificationSite(t)
	now := time.Now()
	rows := make([]model.NotificationDelivery, notificationHistoryPageSize+1)
	for i := range rows {
		rows[i] = model.NotificationDelivery{Recipient: s.reader.ID, Origin: "article", EventID: strconv.Itoa(i), Channel: "email", Kind: "reply", CreatedAt: now, NextAttemptAt: now, Attempts: i, FinishedAt: &now, Outcome: "sent"}
	}
	requireNoticeWrite(t, s.db.Create(&rows))
	const path = "/account/notifications/deliveries?channel=email&kind=reply&status=sent"
	first := notificationHistoryPage(t, app, "reader-session", path+"&queued=1", 200)
	next := first.Find("a[rel=next]").AttrOr("href", "")
	if first.Find("tbody tr").Length() != notificationHistoryPageSize || !strings.Contains(first.Find("tbody tr").First().Text(), "已尝试 30 次") || next != "/account/notifications/deliveries?channel=email&kind=reply&page=2&status=sent" {
		t.Fatalf("unexpected first page, next = %q", next)
	}
	last := notificationHistoryPage(t, app, "reader-session", next, 200)
	if last.Find("tbody tr").Length() != 1 || last.Find("a[rel=next]").Length() != 0 || !strings.Contains(last.Find("tbody").Text(), "已尝试 0 次") {
		t.Fatal("unstable order on equal timestamps")
	}
}

func TestPostgresNotificationManualRetry(t *testing.T) {
	s, app := notificationSite(t)
	db := s.db
	bindNoticeAccount(t, s, &s.author, 11, pq.StringArray{"telegram:comment"})
	got := captureTelegram(t)
	created := time.Now().Add(-48 * time.Hour).Truncate(time.Microsecond)
	finished := created.Add(time.Hour)
	requireNoticeWrite(t, db.Model(&s.author).UpdateColumn("telegram_bound_at", created.Add(-time.Hour)))
	comment := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID}
	requireNoticeWrite(t, db.Create(&comment))
	requireNoticeWrite(t, db.Model(&model.NotificationDelivery{}).Where("event_id = ?", comment.ID).Updates(map[string]any{
		"created_at": created, "attempts": maxNoticeAttempts, "finished_at": finished, "outcome": "failed",
		"last_failed_at": finished, "last_error_code": "telegram.429", "last_failed_to": "11",
	}))
	read := func() model.NotificationDelivery {
		t.Helper()
		var d model.NotificationDelivery
		if err := db.Take(&d, "event_id = ?", comment.ID).Error; err != nil {
			t.Fatal(err)
		}
		return d
	}
	original := read()
	path := fmt.Sprintf("/admin/notifications/%d/retry", original.ID)
	fields := url.Values{"finished_at": {strconv.FormatInt(finished.UnixMicro(), 10)}, "channel": {"telegram"}, "kind": {"comment"}, "status": {"failed"}, "page": {"2"}, "return_to": {"https://elsewhere.example"}}
	post := func(session string, body url.Values, want int) {
		t.Helper()
		if w := notificationRequest(app, session, path, body); w.Code != want {
			t.Fatalf("retry returned %d, want %d", w.Code, want)
		}
	}
	post("", fields, 302)
	post("reader-session", fields, 403)
	requireNoticeWrite(t, db.Model(&s.reader).Update("role", model.RoleUser))
	post("reader-session", fields, 403)
	for _, value := range []string{"", "0", "-1", "invalid"} {
		post("author-session", url.Values{"finished_at": {value}}, 400)
	}
	post("author-session", url.Values{"finished_at": {"1"}}, 409)
	if w := notificationRequest(app, "author-session", "/admin/notifications/0/retry", fields); w.Code != 404 {
		t.Fatalf("zero ID: %d", w.Code)
	}
	req := httptest.NewRequest("POST", "https://example.test"+path, strings.NewReader(fields.Encode()))
	req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "author-session"})
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://elsewhere.example")
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	if w.Code != 403 || read().Outcome != "failed" {
		t.Fatal("cross-site or unauthorized retry")
	}

	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- notificationRequest(app, "author-session", path, fields) }()
	}
	success, conflict := <-results, <-results
	if success.Code == 409 {
		success, conflict = conflict, success
	}
	if success.Code != 303 || conflict.Code != 409 || success.Header().Get("Location") != "/admin/notifications?channel=telegram&kind=comment&page=2&queued=1&status=failed" {
		t.Fatalf("duplicate submissions: %d, %d, location %q", success.Code, conflict.Code, success.Header().Get("Location"))
	}
	cleanNotifications()
	queued := read()
	if queued.FinishedAt != nil || queued.Outcome != "" || queued.Attempts != 0 || queued.PriorAttempts != maxNoticeAttempts || queued.RetriedAt == nil ||
		!queued.NextAttemptAt.Equal(*queued.RetriedAt) || !queued.CreatedAt.Equal(created) || queued.LastErrorCode != original.LastErrorCode || queued.LastFailedTo != "11" || len(*got) != 0 {
		t.Fatalf("retry did not preserve the original event: %+v", queued)
	}
	target := notificationHistoryPage(t, app, "author-session", "/admin/notifications?status=pending", 200).Find(".notification-destination")
	if target.Find("bdi").Text() != "11" || !strings.Contains(target.Text(), "上次失败 · 聊天 ID") {
		t.Fatalf("unclear pending retry destination: %s", target.Text())
	}
	post("author-session", fields, 409)
	deliverNotifications()
	delivered := read()
	if delivered.Outcome != "sent" || delivered.FinishedAt == nil || delivered.Attempts != 1 || delivered.PriorAttempts != maxNoticeAttempts || delivered.LastFailedAt == nil || !delivered.LastFailedAt.Equal(finished) ||
		delivered.LastErrorCode != original.LastErrorCode || delivered.SentTo != "11" || delivered.LastFailedTo != "11" || len(*got) != 1 || !strings.Contains((*got)[0], comment.ID) {
		t.Fatalf("retry of older event: %+v, messages %v", delivered, *got)
	}
	for _, outcome := range []string{"sent", "skipped", "failed"} {
		requireNoticeWrite(t, db.Model(&original).UpdateColumn("outcome", outcome))
		post("author-session", fields, 409)
		if outcome != "failed" {
			post("author-session", url.Values{"finished_at": {strconv.FormatInt(delivered.FinishedAt.UnixMicro(), 10)}}, 409)
		}
	}
	post("author-session", url.Values{"finished_at": {strconv.FormatInt(delivered.FinishedAt.UnixMicro(), 10)}}, 303)
	if read().PriorAttempts != maxNoticeAttempts+1 {
		t.Fatal("earlier attempts lost on second retry")
	}
	// A new binding cannot receive events from the previous chat.
	bindNoticeAccount(t, s, &s.author, 22, pq.StringArray{"telegram:comment"})
	deliverNotifications()
	if read().Outcome != "skipped" || len(*got) != 1 {
		t.Fatal("sent an earlier event to a new chat")
	}
}

func TestPostgresNotificationRetryExpiryAndAccess(t *testing.T) {
	s, app := notificationSite(t)
	db := s.db
	cfg := solitudes.System.Config()
	cfg.TGChatID, cfg.TGBotToken = "33", "example-token"
	got := captureTelegram(t)
	old := time.Now().Add(-25 * time.Hour).Truncate(time.Microsecond)
	for _, condition := range []string{"expired", "disabled", "current"} {
		d := model.NotificationDelivery{Origin: "notification_failure", Kind: "notification_failure", Recipient: "system", Channel: "telegram", EventID: condition, CreatedAt: old, NextAttemptAt: old, Outcome: "failed", FinishedAt: &old}
		requireNoticeWrite(t, db.Create(&d))
		w := notificationRequest(app, "author-session", fmt.Sprintf("/admin/notifications/%d/retry", d.ID), url.Values{"finished_at": {strconv.FormatInt(old.UnixMicro(), 10)}})
		if w.Code != 303 {
			t.Fatalf("%s: %d", condition, w.Code)
		}
		if condition == "expired" {
			requireNoticeWrite(t, db.Model(&d).UpdateColumn("retried_at", old))
			cleanNotifications()
			if job, err := claimNotification(db); err != nil || job != nil {
				t.Fatalf("expired retry claimed: %+v %v", job, err)
			}
		}
		cfg.SystemTelegramDisabled = condition == "disabled"
		deliverNotifications()
		var saved model.NotificationDelivery
		if err := db.Take(&saved, d.ID).Error; err != nil {
			t.Fatal(err)
		}
		if condition == "current" && (saved.Outcome != "sent" || saved.SentTo != "33") {
			t.Fatalf("wrong management destination: %+v", saved)
		}
		if condition != "current" && (saved.Outcome != "skipped" || saved.SentTo != "" || saved.LastFailedTo != "" || len(*got) > 0) {
			t.Fatalf("%s: %+v", condition, saved)
		}
	}
	if len(*got) != 1 || !strings.HasSuffix((*got)[0], "/admin/notifications?status=failed") {
		t.Fatalf("alert destination: %v", *got)
	}
}
