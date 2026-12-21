//go:build e2e && postgres_test

package router

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/patrickmn/go-cache"
	"golang.org/x/sync/singleflight"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
)

// Exercise both Vditor and reader composers against the public catalog.
func TestBrowserInstanceEmoji(t *testing.T) {
	db := newThemeBrowserDB(t)
	now := time.Now()
	name := "author"
	author := model.Account{Email: "author@example.test", Nickname: "Author", Role: model.RoleAdmin, Username: &name, EmailVerifiedAt: &now}
	reader := model.Account{Email: "reader@example.test", Nickname: "Reader", Role: model.RoleUser, EmailVerifiedAt: &now}
	for token, account := range map[string]*model.Account{"emoji-author": &author, "emoji-reader": &reader} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.LoginSession{TokenHash: secretHash(token), AccountID: account.ID, ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := resetFollowingFixture(db, author); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Comment{}).Where("id=?", followingFixtureReplyID).Update("content", "Wonderful news :blobfoxcheer:").Error; err != nil {
		t.Fatal(err)
	}
	// Each browser actually posts a comment. Earlier submissions must not
	// satisfy assertions or change pagination in a later browser.
	sites := []string{"indie", "folio", "cactus"}
	posts := []model.Article{{Slug: "first-day", ObjectType: "Note", TemplateID: solitudes.ArticleTemplateID}}
	for _, site := range sites {
		for _, profile := range []string{"desktop-light", "desktop-dark", "mobile-light", "mobile-dark"} {
			suffix := "-" + site + "-" + profile
			posts = append(posts,
				model.Article{Slug: "field-notes" + suffix, Title: "Field notes", TemplateID: solitudes.ArticleTemplateID},
				model.Article{Slug: "about-the-site" + suffix, Title: "About the site", TemplateID: solitudes.PageTemplateID})
		}
	}
	for _, post := range posts {
		post.AuthorID, post.Version, post.Visibility = &author.ID, 1, model.VisibilityPublic
		post.Content = "Hello :blobfoxwave: Reading :blobhaj_read_md: and a literal `:blobfox:`."
		if err := db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir("..")
	themes, err := theme.LoadThemes("resource/themes")
	if err != nil {
		t.Fatal(err)
	}
	search, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	defer search.Close()
	previous, provider := solitudes.System, activeOIDCProvider
	engine, siteCatalog, adminCatalog := globalDynamicEngine.snapshot()
	defer func() {
		solitudes.System, activeOIDCProvider = previous, provider
		globalDynamicEngine.publish(engine, siteCatalog, adminCatalog)
	}()
	for _, site := range sites {
		t.Run(site, func(t *testing.T) {
			server := httptest.NewUnstartedServer(nil)
			config := &model.Config{}
			config.Site.Domain = server.Listener.Addr().String()
			config.Site.Theme, config.Admin.Theme, config.Site.SpaceName = site, "default", "Solitudes"
			model.SyncThemeConfig(config, themes)
			solitudes.System = (&solitudes.SysVariable{DB: db, Search: search, Cache: cache.New(time.Minute, 0), SafeCache: new(singleflight.Group)}).WithConfig(config)
			initializeTestEmojis(t)
			server.Config.Handler = newApp()
			server.Start()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			cli, err := filepath.Abs("e2e/node_modules/.bin/playwright")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, cli, "test", "instance-emoji.spec.ts")
			cmd.Dir = "e2e"
			cmd.Env = append(os.Environ(), "E2E_BASE_URL="+server.URL, "E2E_EMOJI_COOKIE="+solitudes.AuthCookie, "E2E_EMOJI_THEME="+site, "E2E_EMOJI_REPLY="+followingFixtureReplyID, "E2E_EMOJI_POST="+followingFixturePostID)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
