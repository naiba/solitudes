//go:build e2e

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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/blevesearch/bleve/v2"
	"github.com/hashicorp/go-uuid"
	"github.com/patrickmn/go-cache"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sync/singleflight"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
	"github.com/naiba/solitudes/pkg/notify"
)

// Browser suites apply the production constraints, including the one on
// form_submissions. Keep the table list shared so previews exercise them too.
func newThemeBrowserDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.Webmention{}, &model.FeedVisit{}, &model.OperationDay{},
		&model.Passkey{}, &model.PasskeyCeremony{}, &model.OAuthAttempt{}, &model.ExternalIdentity{},
		&model.OIDCClient{}, &model.OIDCAuthRequest{}, &model.OIDCAccessToken{},
		&model.OIDCRefreshToken{}, &model.OIDCConsent{}, &model.OIDCSigningKey{}, &model.OIDCCryptoKey{},
		&model.SentWebmention{}, &model.OutgoingWebmention{}, &model.ActorKey{}, &model.FediverseFollower{}, &model.RemoteActor{},
		// Sending and withdrawing replies use delivery history even without a worker.
		&model.FediverseDelivery{}, &model.DiscardedCreate{}, &model.DeliveredNote{}, &model.FediverseBlock{},
		&model.RemoteObjectRevocation{}, &model.RemotePost{}, &model.SavedRemotePost{}, &model.RemotePostRecipient{}, &model.FollowedSource{}, &model.FeedSource{}, &model.RemotePostOrigin{}, &model.RemoteReaction{},
		// Viewing and voting use separate tables for the public tally,
		// individual ballots and grants to read a remote Question.
		&model.FederatedStatus{}, &model.StatusRecipient{}, &model.PollVote{}, &model.NoteVote{},
		&model.RemoteBallot{}, &model.ReaderPollAccess{}, &model.QuoteGrant{},
		&model.OutgoingCharge{}, &model.FormSubmission{}, &model.NotificationDelivery{}); err != nil {
		t.Fatal(err)
	}
	// Exercise the same ownership constraints and query indexes as production,
	// not merely AutoMigrate's table definitions.
	if err := model.MigrateDatabasePolicy(db); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestBrowserThemeMatrix serves the real chi application on an ephemeral
// port, using an isolated PostgreSQL schema and the actual Playwright browser.
// No production config, database, or port 8080 is modified.
func TestBrowserThemeMatrix(t *testing.T) {
	if _, err := os.Stat(filepath.Join("..", "e2e", "node_modules", ".bin", "playwright")); err != nil {
		t.Skip("install e2e dependencies first: bun install --cwd e2e")
	}
	db := newThemeBrowserDB(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("test-browser-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	admin := model.Account{Email: "browser-admin@example.com", Nickname: "Browser Admin", PasswordHash: string(hash),
		Role: model.RoleAdmin, EmailVerifiedAt: &now}
	reader := model.Account{Email: "browser-reader@example.com", Nickname: "Browser Reader", PasswordHash: string(hash),
		Bio:  "记录阅读、写作与生活中的小发现。喜欢慢慢读，也喜欢和大家交流。",
		Role: model.RoleUser, EmailVerifiedAt: &now}
	// Demoting a publisher may suspend their actor. Keep role changes
	// separate from the member used for profiles, comments and consent.
	roleReader := model.Account{Email: "browser-role@example.com", Nickname: "Role change reader",
		Role: model.RoleUser, EmailVerifiedAt: &now, DirectoryHidden: true}
	editor := model.Account{Email: "browser-editor@example.com", Nickname: "Browser Editor", PasswordHash: string(hash),
		Role: model.RoleEditor, EmailVerifiedAt: &now}
	// An editor with a username, so with a fediverse account, who follows
	// other sites; only the following tests sign in as them.
	followerName := "follower_reader"
	follower := model.Account{Email: "browser-follower@example.com", Nickname: "Browser Follower", PasswordHash: string(hash),
		Role: model.RoleEditor, EmailVerifiedAt: &now, Username: &followerName, CreatedAt: now.Add(-30 * 24 * time.Hour)}
	for _, account := range []*model.Account{&admin, &reader, &editor, &follower, &roleReader} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Assign verified readers their handles before exercising role changes.
	if err := model.InitializeReaderIdentities(db, reader.ID, roleReader.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Take(&reader, "id = ?", reader.ID).Error; err != nil || !reader.ReaderIdentity || reader.Username == nil {
		t.Fatalf("expected a verified reader with a handle: %v", err)
	}
	externalApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("External app callback"))
	}))
	t.Cleanup(externalApp.Close)
	redirectURI := externalApp.URL + "/callback"
	client := model.OIDCClient{ID: "browser-public-client", OwnerID: &admin.ID, Name: "Browser external app",
		Description: "An external app using your blog identity", HomepageURL: "https://client.example.test/", Public: true,
		RedirectURIsJSON: fmt.Sprintf("[%q]", redirectURI)}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	invalidClient := model.OIDCClient{ID: "browser-invalid-client", Name: "Invalid Browser App", Public: true,
		HomepageURL: "javascript:alert(1)", RedirectURIsJSON: fmt.Sprintf("[%q]", redirectURI)}
	if err := db.Create(&invalidClient).Error; err != nil {
		t.Fatal(err)
	}
	article := model.Article{AuthorID: &admin.ID, Slug: "e2e-theme-article", Title: "E2E Theme Article",
		Content: "A browser-visible article used to test search and comments.", TemplateID: solitudes.ArticleTemplateID, Version: 1}
	if err := db.Create(&article).Error; err != nil {
		t.Fatal(err)
	}
	revisions := model.Article{AuthorID: &admin.ID, Slug: "visual-revisions", Title: "在修订中，留下思考的轨迹",
		UpdatedByID: &editor.ID,
		CreatedAt:   now.Add(-48 * time.Hour), UpdatedAt: now.Add(-24 * time.Hour),
		Content:    "写作并非一次完成。新的观察让文字更准确，而历史版本记录了想法逐渐清晰的过程。\n\n## 让阅读回到内容本身\n\n版本信息属于阅读工具，不应该伪装成作者写下的正文。需要时可以回看，不需要时安静地留在一旁。",
		TemplateID: solitudes.ArticleTemplateID, Version: 51}
	if err := db.Create(&revisions).Error; err != nil {
		t.Fatal(err)
	}
	for version := uint(1); version < revisions.Version; version++ {
		history := model.ArticleHistory{ArticleID: revisions.ID, Version: version,
			Title:   fmt.Sprintf("写作最初的想法 · 第%d稿", version),
			Content: "这是较早的一次记录。有些判断会随着经历改变，保留旧稿，是为了看见思考的来路。\n\n## 当时的想法\n\n阅读旧稿时，应当知道它不是最新内容，也能够方便地回到当前版本。"}
		if err := db.Create(&history).Error; err != nil {
			t.Fatal(err)
		}
	}
	editorArticle := model.Article{AuthorID: &editor.ID, Slug: "visual-editor-post",
		// The picture lets the themes' thumbnails and covers be checked on a real article.
		Title: "An editor's field notes", Content: "A short article published by an editor so the author view has real data.\n\n![The editor's desk](/logo.png)",
		CreatedAt:  now.Add(-72 * time.Hour),
		TemplateID: solitudes.ArticleTemplateID, Version: 1}
	if err := db.Create(&editorArticle).Error; err != nil {
		t.Fatal(err)
	}
	publicPage := model.Article{AuthorID: &admin.ID, Slug: "visual-page", Title: "About this publication",
		CreatedAt:  now.Add(-72 * time.Hour),
		Content:    "This page presents the site and its editorial approach.\n\n> Independent voices, thoughtful writing, and conversations that stay open to everyone.\n>\n> Read at your own pace and share what you learn.\n\n## A publication for curious readers\n\n- Read thoughtfully\n- Write clearly\n- Share generously\n\n1. Choose a story\n2. Join the conversation\n\n```text\nName: Solitudes\nURL: https://example.test/\n```\n\n![Publication logo](/logo.png)",
		TemplateID: solitudes.PageTemplateID, Version: 1}
	if err := db.Create(&publicPage).Error; err != nil {
		t.Fatal(err)
	}
	privateArticle := model.Article{AuthorID: &admin.ID, Slug: "e2e-private-profile-draft",
		Title: "Private profile draft", Content: "This draft must never appear on public profiles.",
		TemplateID: solitudes.ArticleTemplateID, Version: 1, Visibility: model.VisibilityPrivate}
	if err := db.Create(&privateArticle).Error; err != nil {
		t.Fatal(err)
	}
	for _, visibility := range []model.ArticleVisibility{model.VisibilityPublic, model.VisibilityMembers, model.VisibilityEditors, model.VisibilityPrivate} {
		secured := model.Article{AuthorID: &admin.ID, Slug: "access-" + string(visibility), Title: "Access " + string(visibility),
			Visibility: visibility, RawTags: "Access", TemplateID: solitudes.ArticleTemplateID, Version: 2,
			Content: "## Public heading\n\npublic-access-token\n\n```access:members\n## Member secret heading\n\nmember-access-secret\n```\n\n```access:editors\n## Editor secret heading\n\neditor-access-secret\n```\n\n```access:private\n## Author secret heading\n\nauthor-access-secret\n![hidden](https://hidden-attachment.example/image.jpg)\n```"}
		if err := db.Create(&secured).Error; err != nil {
			t.Fatal(err)
		}
		history := model.ArticleHistory{ArticleID: secured.ID, Version: 1, Title: "Earlier access " + string(visibility), Content: "## Historical public heading\n\nhistory-public-token\n\n```access:members\n## Historical member heading\n\nhistory-member-secret\n```\n\n```access:editors\n## Historical editor heading\n\nhistory-editor-secret\n```\n\n```access:private\n## Historical author heading\n\nhistory-author-secret\n![hidden](https://history-hidden-attachment.example/image.jpg)\n```"}
		if err := db.Create(&history).Error; err != nil {
			t.Fatal(err)
		}
	}
	privateComment := model.Comment{AccountID: &admin.ID, ArticleID: &privateArticle.ID,
		Nickname: admin.Nickname, Content: "Private comment content"}
	if err := db.Create(&privateComment).Error; err != nil {
		t.Fatal(err)
	}
	spamRoot := model.Comment{AccountID: &admin.ID, ArticleID: &article.ID,
		Nickname: admin.Nickname, Content: "Spam comment content", IsSpam: true}
	if err := db.Create(&spamRoot).Error; err != nil {
		t.Fatal(err)
	}
	spamReply := model.Comment{AccountID: &admin.ID, ArticleID: &article.ID,
		ReplyTo: &spamRoot.ID, Nickname: admin.Nickname, Content: "Reply to spam root"}
	if err := db.Create(&spamReply).Error; err != nil {
		t.Fatal(err)
	}
	// Keep both note states in every CI theme run, not only screenshot fixtures.
	quietNote := model.Article{AuthorID: &admin.ID, Slug: "visual-note", Title: "A quiet thought",
		Content: "Share your favorite reading experience and how you found this space.", ObjectType: "Note", RawTags: "design",
		TemplateID: solitudes.ArticleTemplateID, Version: 1}
	busyNote := model.Article{AuthorID: &editor.ID, Slug: "visual-note-discussion", Title: "A conversation about reading",
		Content: "What makes a small community worth returning to?\n\nA short thought, followed by a real conversation.", ObjectType: "Note", RawTags: "design",
		TemplateID: solitudes.ArticleTemplateID, Version: 1}
	for _, note := range []*model.Article{&quietNote, &busyNote} {
		if err := db.Create(note).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, comment := range []model.Comment{
		{ArticleID: &busyNote.ID, Nickname: "A visitor with a longer name", Email: "note-guest@example.test", Content: "Guest note reply: I enjoy discovering new authors."},
		{ArticleID: &busyNote.ID, AccountID: &reader.ID, Content: "Member note reply: " + strings.Repeat("A thoughtful conversation. ", 18)},
		{ArticleID: &busyNote.ID, AccountID: &editor.ID, Content: "Editor note reply: Thanks for sharing what you read."},
		{ArticleID: &busyNote.ID, AccountID: &admin.ID, Content: "Admin note reply: Everyone is welcome to join in."},
		{ArticleID: &busyNote.ID, Nickname: "Hidden spam", Content: "note-spam-must-not-render", IsSpam: true},
	} {
		if err := db.Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&busyNote).UpdateColumn("comment_num", 4).Error; err != nil {
		t.Fatal(err)
	}
	for _, templateID := range []byte{solitudes.ArticleTemplateID, solitudes.PageTemplateID} {
		closedAt := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		closed := model.Article{AuthorID: &admin.ID, Slug: fmt.Sprintf("visual-closed-%d", templateID), Title: "Comments closed",
			Content: "A read-only article without a comment form.", TemplateID: templateID, Version: 1, DisableComment: true, CommentsClosedAt: &closedAt}
		if err := db.Create(&closed).Error; err != nil {
			t.Fatal(err)
		}
		// An older comment from before comments were closed: the thread stays,
		// without reply buttons. Dated 2021 so it never leads "recent" lists.
		earlier := time.Date(2021, 3, 1, 9, 0, 0, 0, time.UTC)
		if err := db.Create(&model.Comment{ArticleID: &closed.ID, AccountID: &reader.ID, Content: "Written before comments were closed.", CreatedAt: earlier}).Error; err != nil {
			t.Fatal(err)
		}
		// A fediverse reply that arrived after closing: kept but held, so the
		// page still shows only the one comment.
		heldID := fmt.Sprintf("https://remote.example/notes/held-%d", templateID)
		if err := db.Create(&model.Comment{ArticleID: &closed.ID, Nickname: "Late Remote", Content: "Arrived after comments were closed.", Source: "activitypub",
			RemoteID: &heldID, RemoteURL: heldID, RemoteAuthorURL: "https://remote.example/users/late", HeldWhileClosed: true, CreatedAt: closedAt.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&closed).UpdateColumn("comment_num", 1).Error; err != nil {
			t.Fatal(err)
		}
	}
	longArticle := model.Article{AuthorID: &admin.ID, Slug: "visual-long-article", Title: "A deliberately long article title for navigation and typography checks",
		Content: "# A long-form article\n\nThis story checks the reading column, headings, and comments.\n\n## In detail\n\n- A first idea\n- A second idea\n\n```go\nfunc main() { println(\"hello\") }\n```\n\n### Looking ahead\n\nA nested section to verify the collapsible table of contents.",
		RawTags: "design,engineering", TemplateID: solitudes.ArticleTemplateID, Version: 1}
	longArticle.Content = strings.ReplaceAll(longArticle.Content, "\n\n##", strings.Repeat("\n\nA reading layout should let you follow an argument without losing your place. Clear headings, comfortable line length and a stable contents panel help readers move between sections on different screens.", 8)+"\n\n##")
	longArticle.Content += "\n\n[Ordinary reading link](/visual-page). <u>Explicit underline</u>. <u><a href=\"/visual-page\">Underlined link wrapper</a></u>. <a href=\"/visual-page\"><u>Underlined link text</u></a>. ~~Deleted text~~."
	if err := db.Create(&longArticle).Error; err != nil {
		t.Fatal(err)
	}
	if os.Getenv("SOLITUDES_PAGINATION_FIXTURE") != "1" {
		if err := seedBookFixture(db, admin); err != nil {
			t.Fatal(err)
		}
		if err := seedDeepBookFixture(db, admin, editor, reader); err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("SOLITUDES_VISUAL_AUDIT") != "" {
		if err := db.Create(&model.Comment{ArticleID: &article.ID, Nickname: "A visitor",
			Email: "visitor@example.test", Content: "This layout is easy to read. What comes next?"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&article).Update("comment_num", 1).Error; err != nil {
			t.Fatal(err)
		}
	}
	search, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = search.Close() })
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.SpaceName = "Solitudes Browser Test"
	config.Site.SpaceDesc = "Browser E2E test site"
	config.ConfigFilePath = filepath.Join(t.TempDir(), "conf.yml")
	smtpPort, mailMessages := startMailCatcher(t)
	configureAccountTestProxy(t, config, "http://proxy.example:8080")
	config.Email.Host = "127.0.0.1"
	config.Email.Port = smtpPort
	config.Email.User = "browser-test@localhost"
	// Exercise native binding forms without contacting Telegram.
	config.TGBotToken = "browser-test-bot"
	previousBot, previousWebhook := notificationBot, notificationWebhook
	t.Cleanup(func() { notificationBot, notificationWebhook = previousBot, previousWebhook })
	var telegramEnabled atomic.Bool
	notificationWebhook = func(context.Context, string, string) error {
		if telegramEnabled.Load() {
			return nil
		}
		return notify.ErrWebhookMissing
	}
	notificationBot = func(_ context.Context, _, _, secret string) (string, error) {
		if secret != "" {
			telegramEnabled.Store(true)
		}
		return "browser_test_bot", nil
	}
	solitudes.System = (&solitudes.SysVariable{DB: db, Search: search,
		Cache: cache.New(time.Minute, time.Minute), SafeCache: new(singleflight.Group)}).WithConfig(config)
	var pagingThread string
	if os.Getenv("SOLITUDES_PAGINATION_FIXTURE") == "1" {
		pagingThread, err = seedPaginationFixture(db, admin, reader)
		if err != nil {
			t.Fatal(err)
		}
	}
	var indexedArticles []model.Article
	if err := db.Find(&indexedArticles).Error; err != nil {
		t.Fatal(err)
	}
	for i := range indexedArticles {
		if err := solitudes.IndexArticle(&indexedArticles[i]); err != nil {
			t.Fatal(err)
		}
	}
	themes, err := theme.LoadThemes(filepath.Join("..", "resource", "themes"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOLITUDES_E2E", "1")
	for _, site := range []string{"cactus", "folio", "indie"} {
		for _, adminTheme := range []string{"default"} {
			t.Run(site+"-"+adminTheme, func(t *testing.T) {
				// The admin retries the failure in each theme. This server has no
				// delivery worker, so the requeued notification stays pending.
				if err := db.Where("recipient = ?", reader.ID).Delete(&model.NotificationDelivery{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.NotificationDelivery{
					Origin: "article", EventID: "comment-reply", Recipient: reader.ID, Channel: "email", Kind: "reply",
					LastFailedTo: "previous.delivery.address.with.a.long.mailbox.name@example.test",
					CreatedAt:    now.Add(-time.Minute), NextAttemptAt: now, Attempts: 1, FinishedAt: &now, Outcome: "failed", LastFailedAt: &now, LastErrorCode: "smtp.recipient.550",
				}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Where("account_id = ?", reader.ID).Delete(&model.Passkey{}).Error; err != nil {
					t.Fatal(err)
				}
				id, err := uuid.GenerateUUID()
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Where("account_id = ? AND provider = ?", reader.ID, "github").Delete(&model.ExternalIdentity{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.ExternalIdentity{ID: id, AccountID: reader.ID, Provider: "github", Subject: "739105", LoginHint: maskedLogin("browser-reader")}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&reader).Updates(map[string]interface{}{
					"role": model.RoleUser, "password_hash": string(hash),
				}).Error; err != nil {
					t.Fatal(err)
				}
				// Every theme starts from the same federation data: the admin
				// test blocks the follower's server, which removed the follower
				// for the themes that ran after it.
				if err := resetFediverseAdminFixture(db, admin, follower, longArticle.ID); err != nil {
					t.Fatal(err)
				}
				if err := resetFollowingFixture(db, follower); err != nil {
					t.Fatal(err)
				}
				// Saving settings publishes a new configuration rather than
				// changing the running one, so the theme that ran before may
				// have left a newer one: each theme starts from it, as the
				// settings saved by earlier themes always carried over.
				config = solitudes.System.Config().Clone()
				solitudes.System.SetConfig(config)
				telegramEnabled.Store(false)
				config.Site.Theme = site
				config.Admin.Theme = adminTheme
				config.Auth.GitHub.ClientID = "browser-github-client"
				config.Auth.GitHub.ClientSecret = "browser-github-secret"
				// Start the password-setup browser flow after a verified upstream
				// identity exchange, without contacting a real OAuth provider.
				oauthAccount, err := findOrLinkExternalIdentity(&model.OAuthAttempt{Provider: "github"}, upstreamIdentity{
					Subject: "browser-oauth-" + site, Email: "oauth-" + site + "@example.com", Name: "OAuth reader", Verified: true,
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Model(oauthAccount).Update("directory_hidden", true).Error; err != nil {
					t.Fatal(err)
				}
				oauthSession, err := newSecret()
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.LoginSession{AccountID: oauthAccount.ID, TokenHash: secretHash(oauthSession), ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
					t.Fatal(err)
				}
				model.SyncThemeConfig(config, themes)
				if os.Getenv("SOLITUDES_HOMETOP_FIXTURE") == "1" {
					content, err := os.ReadFile(filepath.Join("..", "e2e", "fixtures", "custom-home-introduction.html"))
					if err != nil {
						t.Fatal(err)
					}
					config.Site.ThemeConfig[site+".hometopcontent"] = string(content)
				}
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				port := listener.Addr().(*net.TCPAddr).Port
				config.Site.Domain = fmt.Sprintf("localhost:%d", port)
				config.Auth.WebAuthn.RPID = "localhost"
				config.Auth.WebAuthn.Origin = fmt.Sprintf("http://localhost:%d", port)
				// Templates and translations are read relative to the repository root.
				repoRoot, err := filepath.Abs("..")
				if err != nil {
					t.Fatal(err)
				}
				if pagingThread != "" {
					t.Chdir(t.TempDir())
					if err := os.Symlink(filepath.Join(repoRoot, "resource"), "resource"); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll("data/upload", 0o755); err != nil {
						t.Fatal(err)
					}
					for i := 0; i < 31; i++ {
						if err := os.WriteFile(fmt.Sprintf("data/upload/paging-%02d.txt", i), []byte("fixture"), 0o644); err != nil {
							t.Fatal(err)
						}
					}
				} else {
					t.Chdir(repoRoot)
				}
				app := newAppWithRoutes(func(app chi.Router) {
					// Only this in-process E2E server exposes captured test mail. The
					// production router has no mail inspection endpoint.
					app.Get("/__e2e/server-error", serveEndpoint(func(writer http.ResponseWriter, httpRequest *http.Request) error {
						return errors.New("private-database-token-must-not-leak")
					}))
					app.Get("/__e2e/verification-mail", serveEndpoint(func(writer http.ResponseWriter, httpRequest *http.Request) error {
						// Every mail the site sends lands in this catcher, including
						// comment notifications from earlier cases. A mail without a
						// verification link once answered 500 here, which logged a
						// server failure while the polling test simply retried.
						for {
							select {
							case message := <-mailMessages:
								decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(message)))
								if err != nil {
									return err
								}
								link := regexp.MustCompile(`http://localhost:\d+/verify-email\?token=[a-f0-9]{64}(&return_to=[^\s"<>]*)?`).FindString(string(decoded))
								if link == "" {
									continue
								}
								return writeText(writer, http.StatusOK, link)
							default:
								return writeStatus(writer, http.StatusNoContent)
							}
						}
					}))
				})
				serverDone := make(chan error, 1)
				server := &http.Server{Handler: app, ReadHeaderTimeout: 5 * time.Second}
				go func() { serverDone <- server.Serve(listener) }()
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = server.Shutdown(ctx)
					_ = listener.Close()
					<-serverDone
				})
				baseURL := fmt.Sprintf("http://localhost:%d", port)
				ready := false
				for attempt := 0; attempt < 60; attempt++ {
					resp, err := http.Get(baseURL + "/login")
					if err == nil {
						resp.Body.Close()
						ready = resp.StatusCode == http.StatusOK
					}
					if ready {
						break
					}
					time.Sleep(50 * time.Millisecond)
				}
				if !ready {
					t.Fatal("isolated application did not start")
				}
				// The full role/layout matrix now includes more than 90 browser
				// cases per theme. Leave room for slower CI hosts without retries.
				testTimeout := 9 * time.Minute
				if configured := os.Getenv("SOLITUDES_E2E_TIMEOUT"); configured != "" {
					duration, err := time.ParseDuration(configured)
					if err != nil || duration <= 0 {
						t.Fatalf("invalid SOLITUDES_E2E_TIMEOUT: %q", configured)
					}
					testTimeout = duration
				}
				ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
				defer cancel()
				root := repoRoot
				args := []string{"test", "--config", "playwright.config.ts", "theme-contract.spec.ts"}
				if os.Getenv("SOLITUDES_VISUAL_AUDIT") != "" {
					args = []string{"test", "--config", "visual-audit.config.ts", "visual-audit.spec.ts"}
				}
				if configured := os.Getenv("SOLITUDES_E2E_CASE_TIMEOUT"); configured != "" {
					duration, err := time.ParseDuration(configured)
					if err != nil || duration < time.Millisecond {
						t.Fatalf("invalid SOLITUDES_E2E_CASE_TIMEOUT: %q", configured)
					}
					args = append(args, "--timeout", fmt.Sprintf("%d", duration.Milliseconds()))
				}
				if focus := os.Getenv("SOLITUDES_E2E_GREP"); focus != "" {
					args = append(args, "--grep", focus)
				}
				cmd := exec.CommandContext(ctx, filepath.Join(root, "e2e", "node_modules", ".bin", "playwright"), args...)
				cmd.Dir = filepath.Join(root, "e2e")
				cmd.Env = append(os.Environ(),
					"E2E_BASE_URL="+baseURL,
					"E2E_PAGING_THREAD="+pagingThread,
					"E2E_SITE_THEME="+site,
					"E2E_ADMIN_THEME="+adminTheme,
					"E2E_ADMIN_EMAIL="+admin.Email,
					"E2E_ADMIN_PASSWORD=test-browser-password",
					"E2E_READER_EMAIL="+reader.Email,
					"E2E_READER_USERNAME="+*reader.Username,
					"E2E_ROLE_READER_EMAIL="+roleReader.Email,
					"E2E_READER_PASSWORD=test-browser-password",
					"E2E_OAUTH_EMAIL="+oauthAccount.Email,
					"E2E_OAUTH_SESSION="+oauthSession,
					"E2E_EDITOR_EMAIL="+editor.Email,
					"E2E_OIDC_CLIENT_ID="+client.ID,
					"E2E_INVALID_OIDC_CLIENT_ID="+invalidClient.ID,
					"E2E_OIDC_REDIRECT_URI="+redirectURI,
					"E2E_ADMIN_ID="+admin.ID,
					"E2E_FOLLOWER_EMAIL="+follower.Email,
					"E2E_READER_ID="+reader.ID,
					"E2E_EDITOR_ID="+editor.ID,
					"E2E_ARTICLE_SLUG="+article.Slug,
					"E2E_ARTICLE_TITLE="+article.Title,
				)
				var output bytes.Buffer
				cmd.Stdout = io.MultiWriter(os.Stdout, &output)
				cmd.Stderr = cmd.Stdout
				err = cmd.Run()
				if err != nil {
					t.Fatalf("Playwright failed for %s/%s: %v\n%s", site, adminTheme, err, output.String())
				}
			})
		}
	}
}

// Included by the existing CI -run TestBrowserThemeMatrix pattern.
func TestBrowserThemeMatrixPagination(t *testing.T) {
	t.Setenv("SOLITUDES_PAGINATION_FIXTURE", "1")
	t.Setenv("SOLITUDES_E2E_GREP", "pagination contract")
	TestBrowserThemeMatrix(t)
}

// seedFediverseAdminFixture fills the federation admin pages: a follower,
// a waiting and a failed delivery, a blocked server and sent Webmentions.
func seedFediverseAdminFixture(db *gorm.DB, admin, publisher model.Account, articleID string) error {
	actor := "https://remote.example/users/follower"
	rows := []any{
		&model.RemoteActor{ID: actor, PreferredUsername: "follower", Name: "Remote Follower", URL: "https://remote.example/@follower", Inbox: actor + "/inbox", FetchedAt: time.Now()},
		&model.FediverseFollower{AccountID: publisher.ID, ActorID: actor, Inbox: actor + "/inbox", FollowID: actor + "#follow/1"},
		&model.FediverseDelivery{AccountID: admin.ID, Inbox: "https://remote.example/inbox", Payload: "{\"type\":\"Create\",\"object\":{\"type\":\"Article\"}}", NextAttemptAt: time.Now().Add(time.Hour), Attempts: 2, LastStatus: 503, LastError: "Service Unavailable"},
		&model.FediverseDelivery{AccountID: admin.ID, Inbox: "https://gone.example/inbox", Payload: "{\"type\":\"Accept\",\"object\":{\"type\":\"Follow\"}}", NextAttemptAt: time.Now(), Attempts: 8, Failed: true, LastStatus: 410, LastError: "Gone"},
		&model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "spam.example", Reason: "Unsolicited replies"},
		&model.OutgoingWebmention{ArticleID: &articleID, Source: "https://example.test/visual-long-article", Target: "https://indieweb.example/post", Status: model.OutgoingWebmentionSent, Endpoint: "https://indieweb.example/webmention", Attempts: 1, NextAttemptAt: time.Now()},
		&model.OutgoingWebmention{ArticleID: &articleID, Source: "https://example.test/visual-long-article", Target: "https://broken.example/post", Status: model.OutgoingWebmentionFailed, Attempts: 1, Error: "endpoint answered 400", NextAttemptAt: time.Now()},
	}
	// Received responses without author photos: the page generates faces for them.
	for i, kind := range []string{"reply", "like"} {
		source := fmt.Sprintf("https://responder%d.example/post", i)
		rows = append(rows, &model.Webmention{ArticleID: articleID, Source: source, Target: "https://example.test/visual-long-article", Status: model.WebmentionVerified,
			Type: kind, AuthorName: "Responder " + kind, AuthorURL: fmt.Sprintf("https://responder%d.example/", i), URL: source, Content: "A response without a photo.", NextCheckAt: time.Now()})
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			return err
		}
	}
	return nil
}

// resetFediverseAdminFixture removes what seedFediverseAdminFixture made, and
// every block, then seeds it again.
func resetFediverseAdminFixture(db *gorm.DB, admin, publisher model.Account, articleID string) error {
	actor := "https://remote.example/users/follower"
	for _, step := range []*gorm.DB{
		db.Where("actor_id = ?", actor).Delete(&model.FediverseFollower{}),
		db.Where("id = ?", actor).Delete(&model.RemoteActor{}),
		db.Where("inbox IN ?", []string{"https://remote.example/inbox", "https://gone.example/inbox"}).Delete(&model.FediverseDelivery{}),
		db.Where("1 = 1").Delete(&model.FediverseBlock{}),
		db.Where("target IN ?", []string{"https://indieweb.example/post", "https://broken.example/post"}).Delete(&model.OutgoingWebmention{}),
		db.Where("source LIKE ?", "https://responder%.example/post").Delete(&model.Webmention{}),
	} {
		if step.Error != nil {
			return step.Error
		}
	}
	return seedFediverseAdminFixture(db, admin, publisher, articleID)
}

// The following fixture uses fixed post and reply ids so the
// browser test can open them directly.
const (
	followingFixturePostID  = "00000000-0000-4000-9000-00000000e2e1"
	followingFixtureFeedID  = "00000000-0000-4000-9000-00000000e2e2"
	followingFixtureReplyID = "00000000-0000-4000-a000-00000000e2e1"
	// A reply in the discussion of the post, fetched from its server.
	followingFixtureDiscussionID = "00000000-0000-4000-9000-00000000e2e3"
	// A followers-only post of Lin, and a private message from Kai.
	followingFixturePrivateID = "00000000-0000-4000-9000-00000000e2e4"
	followingFixtureMessageID = "00000000-0000-4000-9000-00000000e2e5"
)

// resetFollowingFixture gives the following member the same reading list
// in every theme: a fediverse account and a feed, their posts (one boosted),
// and a reply that got an answer from the fediverse.
func resetFollowingFixture(db *gorm.DB, follower model.Account) error {
	for _, step := range []*gorm.DB{
		db.Where("remote_post_id IS NOT NULL").Delete(&model.Comment{}),
		db.Where("1 = 1").Delete(&model.RemoteReaction{}),
		db.Where("1 = 1").Delete(&model.RemotePostOrigin{}),
		db.Where("1 = 1").Delete(&model.RemotePostRecipient{}),
		db.Where("1 = 1").Delete(&model.RemotePost{}),
		db.Where("account_id = ?", follower.ID).Delete(&model.FollowedSource{}),
		// What the previous theme's run sent (likes, boosts, replies) is still
		// queued: no proxy is set. Left there, it showed up on the admin
		// delivery list of the next theme.
		db.Where("account_id = ?", follower.ID).Delete(&model.FediverseDelivery{}),
		db.Where("comment_id IS NOT NULL").Delete(&model.OutgoingWebmention{}),
	} {
		if step.Error != nil {
			return step.Error
		}
	}
	now := time.Now()
	actor := "https://social.example/users/lin"
	feed := "https://notes.example/feed.xml"
	remoteID, remoteURL := "https://social.example/statuses/answer", "https://social.example/@lin/answer"
	discussionRoot := followingFixturePostID
	rows := []any{
		&model.RemoteActor{ID: actor, PreferredUsername: "lin", Name: "Lin Remote", URL: "https://social.example/@lin", Inbox: actor + "/inbox", FetchedAt: now},
		&model.FollowedSource{AccountID: follower.ID, Kind: model.FollowKindFediverse, Target: actor, Name: "Lin Remote", Handle: "@lin@social.example",
			URL: "https://social.example/@lin", State: model.FollowStateActive, FollowActivityID: actor + "#follow"},
		&model.FollowedSource{AccountID: follower.ID, Kind: model.FollowKindFeed, Target: feed, Name: "Garden Notes", URL: "https://notes.example/",
			State: model.FollowStateActive},
		&model.RemotePost{ID: followingFixturePostID, QuotePolicy: `{"manual":["https://www.w3.org/ns/activitystreams#Public"]}`, ObjectID: "https://social.example/statuses/1", Kind: model.FollowKindFediverse, AuthorID: actor,
			AuthorName: "Lin Remote", AuthorHandle: "@lin@social.example", AuthorURL: "https://social.example/@lin", URL: "https://social.example/@lin/1",
			Content: "<p>First cherry blossoms in the park today.</p>", PublishedAt: now.Add(-2 * time.Hour)},
		&model.RemotePost{ID: followingFixtureFeedID, ObjectID: "https://notes.example/balcony", Kind: model.FollowKindFeed, AuthorName: "Garden Notes",
			AuthorURL: "https://notes.example/", URL: "https://notes.example/balcony", Title: "A third year of balcony gardening",
			Content:     "<p>Three years ago I put two pots on the balcony and planted some mint.</p><h2>Soil matters more than seeds</h2><p>Compost the kitchen scraps.</p>",
			PublishedAt: now.Add(-3 * time.Hour)},
		&model.RemoteActor{ID: "https://social.example/users/kai", PreferredUsername: "kai", Name: "Kai Remote", URL: "https://social.example/@kai",
			Inbox: "https://social.example/users/kai/inbox", FetchedAt: now},
		&model.RemotePost{ID: followingFixtureDiscussionID, ObjectID: "https://social.example/statuses/kai-1", Kind: model.FollowKindFediverse,
			AuthorID: "https://social.example/users/kai", AuthorName: "Kai Remote", AuthorHandle: "@kai@social.example", AuthorURL: "https://social.example/@kai",
			URL: "https://social.example/@kai/1", Content: "<p>Same here, the river walk is all pink.</p>", InReplyTo: "https://social.example/statuses/1",
			ThreadRootID: &discussionRoot, PublishedAt: now.Add(-100 * time.Minute)},
		&model.RemotePost{ObjectID: "https://social.example/statuses/lin-2", Kind: model.FollowKindFediverse, AuthorID: actor, AuthorName: "Lin Remote",
			AuthorHandle: "@lin@social.example", AuthorURL: "https://social.example/@lin", URL: "https://social.example/@lin/2",
			Content: "<p>Going there tomorrow!</p>", InReplyTo: "https://social.example/statuses/kai-1", ThreadRootID: &discussionRoot,
			PublishedAt: now.Add(-80 * time.Minute)},
		&model.RemotePost{ID: followingFixturePrivateID, ObjectID: "https://social.example/statuses/lin-private", Kind: model.FollowKindFediverse,
			AuthorID: actor, AuthorName: "Lin Remote", AuthorHandle: "@lin@social.example", AuthorURL: "https://social.example/@lin",
			URL: "https://social.example/@lin/private", Content: "<p>Just for the people who follow me: the secret garden opens Sunday.</p>",
			Visibility: model.AudienceFollowers, PublishedAt: now.Add(-150 * time.Minute)},
		&model.RemotePost{ID: followingFixtureMessageID, ObjectID: "https://social.example/statuses/kai-message", Kind: model.FollowKindFediverse,
			AuthorID: "https://social.example/users/kai", AuthorName: "Kai Remote", AuthorHandle: "@kai@social.example", AuthorURL: "https://social.example/@kai",
			URL: "https://social.example/@kai/message", Content: "<p>Hi! Could you share the name of that park?</p>", Visibility: model.AudienceDirect,
			PublishedAt: now.Add(-20 * time.Minute)},
		&model.RemotePost{ObjectID: "https://other.example/statuses/9", QuotePolicy: `{"automatic":["https://www.w3.org/ns/activitystreams#Public"]}`, Kind: model.FollowKindFediverse, AuthorID: "https://other.example/users/ava",
			AuthorName: "Ava Boosted", AuthorHandle: "@ava@other.example", AuthorURL: "https://other.example/@ava", URL: "https://other.example/@ava/9",
			Summary: "Film spoilers", Sensitive: true, Content: "<p>It was all a dream.</p>", PublishedAt: now.Add(-4 * time.Hour)},
	}
	for _, row := range rows {
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error; err != nil {
			return err
		}
	}
	var boosted model.RemotePost
	if err := db.Take(&boosted, "object_id = ?", "https://other.example/statuses/9").Error; err != nil {
		return err
	}
	origins := []model.RemotePostOrigin{
		{PostID: followingFixturePostID, Source: actor, ReceivedAt: now.Add(-2 * time.Hour)},
		{PostID: followingFixtureFeedID, Source: feed, ReceivedAt: now.Add(-3 * time.Hour)},
		{PostID: boosted.ID, Source: actor, BoostedBy: actor, AnnounceID: actor + "#boost", ReceivedAt: now.Add(-time.Hour)},
	}
	origins = append(origins, model.RemotePostOrigin{PostID: followingFixturePrivateID, Source: actor, ReceivedAt: now.Add(-150 * time.Minute)})
	if err := db.Create(&origins).Error; err != nil {
		return err
	}
	recipients := []model.RemotePostRecipient{
		{PostID: followingFixturePrivateID, AccountID: follower.ID, ReceivedAt: now.Add(-150 * time.Minute)},
		{PostID: followingFixtureMessageID, AccountID: follower.ID, Mentioned: true, ReceivedAt: now.Add(-20 * time.Minute)},
	}
	if err := db.Create(&recipients).Error; err != nil {
		return err
	}
	postID, replyID := followingFixturePostID, followingFixtureReplyID
	reply := model.Comment{ID: replyID, Nickname: follower.Nickname, Email: follower.Email, AccountID: &follower.ID, Content: "Lovely, **spring** at last.",
		Markdown: true, RemotePostID: &postID, CreatedAt: now.Add(-90 * time.Minute)}
	answer := model.Comment{Nickname: "Lin Remote", Content: "Thank you!", Website: "https://social.example/@lin", Source: "activitypub", RemoteID: &remoteID,
		RemoteURL: remoteURL, RemoteAuthorURL: actor, RemotePostID: &postID, ReplyTo: &replyID, CreatedAt: now.Add(-time.Hour)}
	for _, comment := range []*model.Comment{&reply, &answer} {
		if err := db.Omit("Account", "RemotePost", "Article").Create(comment).Error; err != nil {
			return err
		}
	}
	return nil
}
