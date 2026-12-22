package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func commentCandidateConfig(t *testing.T) *model.Config {
	t.Helper()
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "example.test"
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
	return config
}

func TestCanMentionRemoteInArticle(t *testing.T) {
	config := commentCandidateConfig(t)
	now := time.Now()
	authorName, readerName := "writer", "reader"
	author := model.Account{ID: authorName, Username: &authorName, Role: model.RoleEditor}
	reader := model.Account{ID: readerName, Username: &readerName, Role: model.RoleUser, ReaderIdentity: true, EmailVerifiedAt: &now}
	article := model.Article{Author: author, AuthorID: &author.ID, Visibility: model.VisibilityPublic, TemplateID: solitudes.ArticleTemplateID}
	if !canMentionRemoteInArticle(&author, &article) || !canMentionRemoteInArticle(&reader, &article) {
		t.Fatal("author and verified reader identity must be able to address remote accounts")
	}
	if canMentionRemoteInArticle(nil, &article) || canMentionRemoteInArticle(&reader, nil) || canMentionRemoteInArticle(&model.Account{}, &article) {
		t.Fatal("missing account or article granted federation")
	}
	for name, change := range map[string]func(*model.Account, *model.Article){
		"local reader":  func(r *model.Account, _ *model.Article) { r.ReaderIdentity = false },
		"unverified":    func(r *model.Account, _ *model.Article) { r.EmailVerifiedAt = nil },
		"no username":   func(r *model.Account, _ *model.Article) { r.Username = nil },
		"disabled":      func(r *model.Account, _ *model.Article) { r.DisabledAt = &now },
		"paused":        func(r *model.Account, _ *model.Article) { r.FederationPausedAt = &now },
		"blocks author": func(r *model.Account, _ *model.Article) { r.BlockedActors = []string{actorID(author.ID)} },
		"no author":     func(_ *model.Account, a *model.Article) { a.AuthorID = nil },
		"not preloaded": func(_ *model.Account, a *model.Article) { a.Author = model.Account{} },
		"wrong author":  func(_ *model.Account, a *model.Article) { a.AuthorID = &reader.ID },
		"demoted":       func(_ *model.Account, a *model.Article) { a.Author.Role = model.RoleUser },
		"author paused": func(_ *model.Account, a *model.Article) { a.Author.FederationPausedAt = &now },
		"author banned": func(_ *model.Account, a *model.Article) { a.Author.DisabledAt = &now },
		"author blocks": func(_ *model.Account, a *model.Article) { a.Author.BlockedActors = []string{actorID(reader.ID)} },
		"closed":        func(_ *model.Account, a *model.Article) { a.DisableComment = true },
		"members":       func(_ *model.Account, a *model.Article) { a.Visibility = model.VisibilityMembers },
		"page":          func(_ *model.Account, a *model.Article) { a.TemplateID = solitudes.PageTemplateID },
	} {
		r, a := reader, article
		change(&r, &a)
		if canMentionRemoteInArticle(&r, &a) {
			t.Errorf("%s granted federation", name)
		}
	}
	config.Federation.ActivityPubDisabled = true
	if canMentionRemoteInArticle(&reader, &article) || canMentionRemoteInArticle(&author, &article) {
		t.Fatal("site suspension ignored")
	}
}

func TestCommentMentionCandidatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for method, path := range map[string]string{http.MethodGet: "/api/comment/mentions", http.MethodPost: "/api/comment/mentions/resolve"} {
		r := httptest.NewRequestWithContext(ctx, method, path, nil)
		w := httptest.NewRecorder()
		if err := commentMentionCandidates(w, r); err != nil || w.Body.Len() != 0 || w.Header().Get("Content-Type") != "" {
			t.Errorf("canceled %s request: error %v, response %s", method, err, w.Body.String())
		}
	}
}

func TestCommentMentionHandleValidation(t *testing.T) {
	commentCandidateConfig(t)
	blocks := &fediverseBlockList{domains: map[string]bool{"blocked.test": true}}
	longUser := strings.Repeat("u", 64)
	longHost := strings.Repeat(strings.Repeat("h", 63)+".", 3) + strings.Repeat("h", 61)
	for _, handle := range []string{"@_a.B-c@social.test:1", "@Name@PUBLIC.TEST", "@" + longUser + "@" + longHost + ":65535"} {
		if !validCommentMentionHandle(handle, blocks) {
			t.Errorf("rejected %q", handle)
		}
	}
	for _, handle := range []string{"", "@", "@@social.test", "name@social.test", "@name", "@name@", "@name@localhost", "@name@a..test", "@name@-host.test", "@name@social.test/", "@name@social.test?query", "@name@social.test#fragment", "@name@social.test@else.test", "https://social.test/@user", " @user@social.test", "@user@social.test\n", "@name@social.test:0", "@name@social.test:65536", "@name@social.test:000001", "@name@EXAMPLE.test:443", "@name@blocked.test", "@name@sub.BLOCKED.test", "@" + longUser + "x@social.test", "@u@" + longHost + "x", "@u@" + strings.Repeat("h", 64) + ".test"} {
		if validCommentMentionHandle(handle, blocks) {
			t.Errorf("accepted %q", handle)
		}
	}
}
