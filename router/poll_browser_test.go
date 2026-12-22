//go:build e2e && postgres_test

package router

import (
	"context"
	"fmt"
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

// A focused workflow with real editor, picker, save and voting routes. Keep
// the archive separate from the small, deliberately sparse layout fixtures.
func TestBrowserPollPublishing(t *testing.T) {
	db := newThemeBrowserDB(t)
	now := time.Now().UTC()
	name := "poll_author"
	author := model.Account{Email: "poll-author@example.test", Nickname: "Author", Username: &name, Role: model.RoleAdmin, EmailVerifiedAt: &now}
	reader := model.Account{Email: "poll-reader@example.test", Nickname: "Reader", Role: model.RoleUser, EmailVerifiedAt: &now}
	for token, account := range map[string]*model.Account{"poll-author": &author, "poll-reader": &reader} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.LoginSession{TokenHash: secretHash(token), AccountID: account.ID, ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	const gardener = "https://garden.example/users/gardener"
	if err := db.Create(&model.RemoteActor{ID: gardener, PreferredUsername: "gardener", Name: "Garden writer", Inbox: gardener + "/inbox", FetchedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.FollowedSource{AccountID: author.ID, Kind: model.FollowKindFediverse, Target: gardener, Name: "Garden writer", State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	var archive []model.Article
	for i := range 106 {
		created := now.Add(-time.Duration(i+1) * time.Hour)
		poll := &model.Poll{Choices: []string{"Tea", "Coffee"}, Counts: []int64{0, 0}}
		question := fmt.Sprintf("Drinks survey %d", i)
		if i >= 104 {
			question = "旅行 " + question
		}
		if i == 105 {
			closed := created.Add(time.Hour)
			poll.EndsAt = &closed
			poll.Counts[1], poll.Voters = 1, 1
		}
		archive = append(archive, model.Article{AuthorID: &author.ID, Slug: fmt.Sprintf("survey-%d", i), Content: question, ObjectType: "Question", CreatedAt: created, NotePoll: poll, Visibility: model.VisibilityPublic, TemplateID: solitudes.ArticleTemplateID, Version: 1})
	}
	if err := db.Create(&archive).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NoteVote{ArticleID: archive[105].ID, Voter: "local:" + author.ID, Choice: 1}).Error; err != nil {
		t.Fatal(err)
	}

	if err := db.Create(&model.Comment{ArticleID: &archive[3].ID, AccountID: &author.ID, Content: "A comment on the poll", Version: 1}).Error; err != nil {
		t.Fatal(err)
	}
	// A verified reply to a public poll exercises the same discussion
	// controls and verification page as a long article.
	source := "https://writer.example/tea"
	if err := db.Create(&model.Webmention{ArticleID: archive[1].ID, Source: source, URL: source, Target: "https://example.test/survey-1", Type: "reply", Status: model.WebmentionVerified, AuthorName: "Tea journal", Content: "I prefer tea.", NextCheckAt: now}).Error; err != nil {
		t.Fatal(err)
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
	server := httptest.NewUnstartedServer(nil)
	config := &model.Config{}
	config.Site.Domain = server.Listener.Addr().String()
	config.Site.Theme, config.Admin.Theme = "indie", "default"
	model.SyncThemeConfig(config, themes)
	solitudes.System = (&solitudes.SysVariable{DB: db, Search: search, Cache: cache.New(time.Minute, 0), SafeCache: new(singleflight.Group)}).WithConfig(config)
	server.Config.Handler = newApp()
	server.Start()
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cli, err := filepath.Abs("e2e/node_modules/.bin/playwright")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, cli, "test", "poll-publishing.spec.ts")
	cmd.Dir = "e2e"
	cmd.Env = append(os.Environ(), "E2E_BASE_URL="+server.URL, "E2E_POLL_COOKIE="+solitudes.AuthCookie, "E2E_POLL_EDIT_ID="+archive[0].ID)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
