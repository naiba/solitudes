//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func dashboardSite(t *testing.T) (*followingTestSite, func(string, string, int) *goquery.Document) {
	t.Helper()
	s := readerInteractionSite(t, "indie")
	if err := s.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}); err != nil {
		t.Fatal(err)
	}
	old := activeOIDCProvider
	t.Cleanup(func() { activeOIDCProvider = old })
	app := newApp()
	return s, func(token, path string, status int) *goquery.Document {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "https://example.test"+path, nil)
		r.Header.Set("Accept", "text/html")
		if token != "" {
			r.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != status {
			t.Errorf("%s %s: got %d want %d", token, path, w.Code, status)
		}
		if status == 200 && !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Errorf("personal data may be cached on %s", path)
		}
		doc, err := goquery.NewDocumentFromReader(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
}

func TestPostgresPersonalDashboard(t *testing.T) {
	s, get := dashboardSite(t)
	for _, path := range []string{"/account", "/account/profile", "/account/security"} {
		get("", path, 302)
	}
	member := get("reader-session", "/account", 200)
	if member.Find("[data-testid=personal-dashboard]").Length() != 1 || member.Find("[data-testid=account-workspace], [data-testid=account-profile-form], [data-testid=account-password-form], [data-testid=timeline-preview], [data-stat=articles]").Length() != 0 {
		t.Error("reader dashboard mixes editing, settings or subscription controls")
	}
	article := model.Article{Title: "Only my private note", Slug: "note-example", TemplateID: solitudes.ArticleTemplateID, Visibility: model.VisibilityPrivate, AuthorID: &s.author.ID, ObjectType: "Note", Content: "body-not-in-dashboard"}
	for _, row := range []any{
		&article,
		&model.Article{Title: "Not my work", Slug: "other-post", TemplateID: solitudes.ArticleTemplateID, AuthorID: &s.reader.ID},
		&model.Comment{ArticleID: &s.post.ID, Nickname: "Real visitor", Content: "First"},
		&model.Comment{ArticleID: &s.post.ID, Nickname: "Held visitor", HeldWhileClosed: true},
		&model.Comment{ArticleID: &s.post.ID, Nickname: "Spam visitor", IsSpam: true},
		&model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Content: "My own reply"},
		&model.Webmention{ArticleID: s.post.ID, AuthorName: "Real liker", Status: "verified", Type: "like", Source: "https://example.org/real"},
		&model.Webmention{ArticleID: s.post.ID, AuthorName: "Spam liker", Status: "verified", Type: "like", Source: "https://example.org/spam", IsSpam: true},
		&model.Webmention{ArticleID: s.post.ID, AuthorName: "Pending liker", Status: "pending", Type: "like", Source: "https://example.org/pending"},
		&model.FediverseFollower{AccountID: s.author.ID, ActorID: "https://example.org/alex", Inbox: "https://example.org/inbox"},
		&model.FediverseFollower{AccountID: s.author.ID, ActorID: "https://example.org/pending", Pending: true, Inbox: "https://example.org/inbox"},
	} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	doc := get("author-session", "/account?author="+s.reader.ID, 200)
	for name, want := range map[string]string{"articles": "1", "notes": "1", "comments": "1", "likes": "1", "followers": "1", "following": "0", "requests": "1", "notices": "3", "messages": "0"} {
		if got := strings.TrimSpace(doc.Find("[data-stat=" + name + "]").Text()); got != want {
			t.Errorf("personal %s got %q want %q", name, got, want)
		}
	}
	for _, text := range []string{"Only my private note", "Hello fediverse", "Real liker", "Real visitor"} {
		if !strings.Contains(doc.Text(), text) {
			t.Errorf("missing %s", text)
		}
	}
	for _, text := range []string{"Spam visitor", "Spam liker", "Pending liker", "Held visitor", "Not my work", "body-not-in-dashboard"} {
		if strings.Contains(doc.Text(), text) {
			t.Errorf("unexpected %s", text)
		}
	}
	if doc.Find("a[href='/account/publish?id="+article.ID+"']").Length() != 1 || doc.Find("[data-testid=account-password-form], [data-testid=account-profile-form]").Length() != 0 {
		t.Error("missing own edit or embedded settings")
	}
	if get("author-session", "/account", 200).Find("[data-stat=notices]").Text() != "3" {
		t.Error("dashboard acknowledged notifications")
	}
	req := httptest.NewRequest(http.MethodHead, "https://example.test"+libraryPath, nil)
	req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "author-session"})
	resp := httptest.NewRecorder()
	newApp().ServeHTTP(resp, req)
	if resp.Code != http.StatusOK || resp.Body.Len() != 0 || get("author-session", "/account", 200).Find("[data-stat=notices]").Text() != "3" {
		t.Errorf("HEAD must leave the inbox unread (status %d, response length %d)", resp.Code, resp.Body.Len())
	}
	get("author-session", libraryPath+"?quotes_page=-1", 400)
	if get("author-session", "/account", 200).Find("[data-stat=notices]").Text() != "3" {
		t.Error("failed visit acknowledged notifications")
	}
	if count := get("author-session", "/following", 200).Find("[data-testid=following-notice-unread]").Text(); count != "3" {
		t.Errorf("following must show all three unread notifications, got %q", count)
	}
	get("author-session", libraryPath, 200)
	if get("author-session", "/following", 200).Find("[data-testid=following-notice-unread]").Length() != 0 {
		t.Error("read notifications still have a badge")
	}
	if get("author-session", "/account", 200).Find("[data-stat=notices]").Text() != "0" {
		t.Error("opening the library did not acknowledge notifications")
	}
	if err := s.db.Create(&model.Comment{ArticleID: &s.post.ID, Nickname: "Late arrival", Content: "New", CreatedAt: time.Now().Add(-time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if get("author-session", "/account", 200).Find("[data-stat=notices]").Text() != "1" {
		t.Error("an earlier timestamp does not mean the comment was seen")
	}
}

func TestPostgresDashboardReplies(t *testing.T) {
	s, get := dashboardSite(t)
	parent := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "My question"}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	reply := model.Comment{ArticleID: &s.post.ID, ReplyTo: &parent.ID, Nickname: "Real answer", Content: "Answer text"}
	for _, row := range []*model.Comment{
		&reply,
		{ArticleID: &s.post.ID, Nickname: "Unrelated"},
		{ArticleID: &s.post.ID, ReplyTo: &parent.ID, Nickname: "Hidden", Private: true},
	} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	doc := get("reader-session", "/account", 200)
	links := doc.Find(".overview-list a")
	if links.Length() != 1 || !strings.Contains(links.Text(), "Real answer") || !strings.HasSuffix(links.AttrOr("href", ""), "#comment-"+reply.ID) {
		t.Errorf("reader should see only the public reply to their comment: %s", links.Text())
	}
	if err := s.db.Model(&parent).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if get("reader-session", "/account", 200).Find(".overview-list a").Length() != 0 {
		t.Error("a reply to a moderated comment remained visible")
	}
}

func TestPostgresDashboardReading(t *testing.T) {
	s, get := dashboardSite(t)
	source := model.FollowedSource{AccountID: s.author.ID, Kind: model.FollowKindFediverse, Target: "https://example.org/writer", State: "active"}
	post := model.RemotePost{ObjectID: "https://example.org/entry", Kind: source.Kind, AuthorID: source.Target, AuthorName: "Winter", Title: "Visible headline", Content: "<p>Hidden behind warning</p>", Visibility: "public", PublishedAt: time.Now()}
	for _, row := range []any{&source, &post} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.Create(&model.RemotePostOrigin{PostID: post.ID, Source: source.Target, ReceivedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	read := func() string {
		return get("author-session", "/account", 200).Find("[data-testid=timeline-preview]").Text()
	}
	if !strings.Contains(read(), "Visible headline") {
		t.Error("missing followed entry")
	}
	if err := s.db.Model(&post).Update("summary", "Spoiler warning").Error; err != nil {
		t.Fatal(err)
	}
	if text := read(); !strings.Contains(text, "Spoiler warning") || strings.Contains(text, "Visible headline") || strings.Contains(text, "Hidden behind") {
		t.Error("content warning bypassed")
	}
	if err := s.db.Model(&source).Update("state", "refused").Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(), "Spoiler warning") {
		t.Error("revoked reading grant still visible")
	}
}

func TestPostgresAccountSettingsAndIdentityHints(t *testing.T) {
	s, get := dashboardSite(t)
	for _, id := range []model.ExternalIdentity{{AccountID: s.author.ID, Provider: "github", Subject: "172839"}, {AccountID: s.reader.ID, Provider: "github", Subject: "998877"}} {
		if err := s.db.Create(&id).Error; err != nil {
			t.Fatal(err)
		}
	}
	oauth := &model.OAuthAttempt{Provider: "google", AccountID: &s.author.ID}
	identity := upstreamIdentity{Subject: "987123456", Email: "different.from.site@example.org", Verified: true}
	if _, err := findOrLinkExternalIdentity(oauth, identity, &s.author); err != nil {
		t.Fatal(err)
	}
	profile := get("author-session", "/account/profile", 200)
	if profile.Find("[data-testid=account-profile-form]").Length() != 1 || profile.Find("[data-testid=account-password-form], [data-testid=identity-hint]").Length() != 0 {
		t.Error("profile and security must be separate")
	}
	security := get("author-session", "/account/security", 200)
	if security.Find("[data-testid=account-profile-form]").Length() != 0 || security.Find("[data-testid=account-password-form]").Length() != 1 {
		t.Error("expected password controls only on the security page")
	}
	hints := security.Find("[data-testid=identity-hint]").Text()
	if hints != "d•••e" || security.Find("[data-testid=identity-hint]").Length() != 1 || security.Find("[data-testid=account-oauth-unlink]").Length() != 2 {
		t.Errorf("wrong identity hints %q", hints)
	}
	body, _ := security.Html()
	for _, secret := range []string{"172839", "998877", identity.Subject, identity.Email, "different.from.site"} {
		if strings.Contains(body, secret) {
			t.Error("a complete provider identifier reached the browser")
		}
	}
	identity.Email = "revised@example.org"
	if _, err := findOrLinkExternalIdentity(&model.OAuthAttempt{Provider: "google"}, identity, nil); err != nil {
		t.Fatal(err)
	}
	if got := get("author-session", "/account/security", 200).Find("[data-testid=identity-hint]").Text(); !strings.Contains(got, "r•••d") || strings.Contains(got, "d•••e") {
		t.Errorf("stale sign-in hint %q", got)
	}
	// A successful sign-in supplies the provider login name.
	github := upstreamIdentity{Subject: "172839", Login: "octocat", Email: "other@example.org", Verified: true}
	if _, err := findOrLinkExternalIdentity(&model.OAuthAttempt{Provider: "github"}, github, nil); err != nil {
		t.Fatal(err)
	}
	github.Login = "different"
	if _, err := findOrLinkExternalIdentity(&model.OAuthAttempt{Provider: "github", AccountID: &s.reader.ID}, github, &s.reader); err == nil {
		t.Fatal("a different member claimed the existing binding")
	}
	security = get("author-session", "/account/security", 200)
	hints = security.Find("[data-testid=identity-hint]").Text()
	body, _ = security.Html()
	if !strings.Contains(hints, "o•••t") || strings.Contains(hints, "1•••9") || strings.Contains(hints, "d•••t") || strings.Contains(body, "octocat") || strings.Contains(body, github.Email) {
		t.Errorf("wrong GitHub hint after sign-in and conflicting binding: %q", hints)
	}
}

func TestPostgresDashboardPrivateReceipts(t *testing.T) {
	s, get := dashboardSite(t)
	post := model.RemotePost{ObjectID: "https://example.org/direct", Kind: model.FollowKindFediverse, AuthorID: "https://example.org/author", AuthorName: "Alex", Title: "Private title", Content: "Private body", Visibility: "direct", PublishedAt: time.Now()}
	if err := s.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	receipt := model.RemotePostRecipient{PostID: post.ID, AccountID: s.author.ID, ReceivedAt: time.Now(), Mentioned: true}
	if err := s.db.Create(&receipt).Error; err != nil {
		t.Fatal(err)
	}
	for _, unread := range []string{"1", "0"} {
		doc := get("author-session", "/account", 200)
		if doc.Find("[data-stat=notices]").Text() != unread || doc.Find("[data-stat=messages]").Text() != "1" || strings.Contains(doc.Text(), post.Content) || strings.Contains(doc.Text(), post.Title) {
			t.Fatalf("opening notifications must leave a private message unread and its content out of the overview (expected notices %s)", unread)
		}
		if unread == "1" {
			get("author-session", libraryPath, 200)
		}
	}
	if err := s.db.Take(&receipt).Error; err != nil || receipt.ReadAt != nil {
		t.Fatalf("unexpected read receipt %v: %v", receipt.ReadAt, err)
	}
}

func TestPostgresConcurrentNotificationVisits(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	window := func(prefix string) []readerNotice {
		result := make([]readerNotice, notificationLimit)
		for i := range result {
			result[i].Key = fmt.Sprintf("%s-%d", prefix, i)
		}
		return result
	}
	first, second := window("first"), window("second")
	start, done := make(chan struct{}), make(chan error, 3)
	for _, batch := range [][]readerNotice{first, second, first} {
		go func() {
			<-start
			done <- acknowledgeNotifications(s.db, s.author.ID, batch)
		}()
	}
	close(start)
	for range 3 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	var owner model.Account
	if err := s.db.Take(&owner, "id=?", s.author.ID).Error; err != nil || len(owner.SeenNotifications) != 2*notificationLimit || unreadNotifications(&owner, first)+unreadNotifications(&owner, second) != 0 {
		t.Fatalf("concurrent visits lost or duplicated notices (%d keys): %v", len(owner.SeenNotifications), err)
	}
	last := window("latest")
	if err := acknowledgeNotifications(s.db, s.author.ID, last); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&owner, "id=?", s.author.ID).Error; err != nil || len(owner.SeenNotifications) != 2*notificationLimit || unreadNotifications(&owner, last) != 0 {
		t.Fatalf("receipt storage must be bounded and include the latest visit: %v", err)
	}
	var other model.Account
	if err := s.db.Take(&other, "id=?", s.reader.ID).Error; err != nil || len(other.SeenNotifications) != 0 {
		t.Fatalf("receipt leaked to another account: %v", err)
	}
}

func TestPostgresDashboardDiscussionReply(t *testing.T) {
	s, get := dashboardSite(t)
	root := model.RemotePost{ObjectID: "https://example.org/posts/root", Kind: model.FollowKindFediverse, AuthorID: "https://example.org/author", PublishedAt: time.Now()}
	create := func(v any) {
		t.Helper()
		if err := s.db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	create(&root)
	parent := model.Comment{RemotePostID: &root.ID, AccountID: &s.author.ID, Content: "Local answer"}
	create(&parent)
	copy := model.RemotePost{ObjectID: "https://example.org/posts/reply", Kind: root.Kind, AuthorID: root.AuthorID, ThreadRootID: &root.ID, PublishedAt: time.Now()}
	reply := model.Comment{RemotePostID: &root.ID, ReplyTo: &parent.ID, RemoteID: &copy.ObjectID, RemoteAuthorURL: copy.AuthorID, Nickname: "Visitor", Content: "Remote reply", Source: "activitypub"}
	create(&reply)
	link := "/following/posts/" + root.ID + "?focus_post=" + root.ID + "&focus=" + reply.ID + "#d-" + reply.ID
	check := func(want int) {
		t.Helper()
		notices, err := readerNotifications(s.db, &s.author)
		if err != nil || len(notices) != want || want == 1 && (notices[0].Kind != "reply" || notices[0].Link != link || notices[0].Name != reply.Nickname) {
			t.Fatalf("wanted %d discussion replies, got %+v, %v", want, notices, err)
		}
	}
	check(1)
	create(&copy)
	create(&model.RemotePostRecipient{AccountID: s.author.ID, PostID: copy.ID, ReceivedAt: time.Now(), PublicMention: true})
	check(1)
	if get("author-session", libraryPath, 200).Find("a[href='"+link+"']").Length() != 1 {
		t.Error("reply did not point to the discussion anchor")
	}
	if got := get("author-session", "/account", 200).Find("[data-stat=notices]").Text(); got != "0" {
		t.Errorf("opening notifications left %q unread", got)
	}
	for _, field := range []string{"is_spam", "held_while_closed", "private"} {
		if err := s.db.Model(&parent).Update(field, true).Error; err != nil {
			t.Fatal(err)
		}
		check(0)
		if err := s.db.Model(&parent).Update(field, false).Error; err != nil {
			t.Fatal(err)
		}
		check(1)
	}
	if err := s.db.Delete(&copy).Error; err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := s.db.Delete(&reply).Error; err != nil {
		t.Fatal(err)
	}
	check(0)
}
