//go:build postgres_test

package router

import (
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
)

func mentionTestSection(t *testing.T, s *followingTestSite, path, token, selector string) *goquery.Selection {
	t.Helper()
	status, body, _ := s.page(t, "GET", path, token, nil)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if status != 200 || err != nil || doc.Find(selector).Length() != 1 {
		t.Fatalf("%s status %d, missing %s: %v", path, status, selector, err)
	}
	if token == "" && strings.Contains(body, "private-only") {
		t.Fatalf("%s exposed restricted text", path)
	}
	return doc.Find(selector)
}

func TestPostgresArticleMentionLinks(t *testing.T) {
	for _, name := range []string{"indie", "cactus", "folio"} {
		t.Run(name, func(t *testing.T) {
			s := newFollowingTestSite(t, name)
			themes, err := theme.LoadThemes("resource/themes")
			if err != nil {
				t.Fatal(err)
			}
			model.SyncThemeConfig(solitudes.System.Config(), themes)
			s.pages.Get("/", index)
			s.pages.Get("/notes/", notes)
			s.pages.Get("/{slug}", article)
			s.pages.Get("/{slug}/{version}", article)
			const actor = "https://social.example/users/lin"
			const profile = "https://social.example/@lin"
			const handle = "@lin@social.example"
			if err := s.db.Create(&model.RemoteActor{ID: actor, URL: profile, PreferredUsername: "lin"}).Error; err != nil {
				t.Fatal(err)
			}
			poll, err := newPoll("Tea\nCoffee", "5", "minutes", false, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			p := model.Article{Slug: "spring", AuthorID: &s.author.ID, ObjectType: "Question", NotePoll: poll, TemplateID: solitudes.ArticleTemplateID,
				Content:            "谢谢@Lin@social.example，和 **" + handle + "** 见面了。 @unknown@social.example\n\n`" + handle + "` [" + handle + "](https://example.org/guide)\n\n```access:private\nprivate-only @secret@social.example\n```",
				FederationMentions: map[string]string{handle: actor}}
			if err := s.db.Create(&p).Error; err != nil {
				t.Fatal(err)
			}
			s.post.Content = handle + "\n\n" + pollReference(p) + "\n\n" + handle
			s.post.FederationMentions = map[string]string{handle: actor}
			s.post.Version = 2
			if err := s.db.Save(&s.post).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.AutoMigrate(&model.ArticleHistory{}); err != nil {
				t.Fatal(err)
			}
			if err := s.db.Create(&model.ArticleHistory{ArticleID: s.post.ID, Version: 1, Content: handle, Title: "Old article"}).Error; err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/", "/notes/", articlePathOf(&p)} {
				selector := "[data-note-slug=spring] [data-testid=note-content]"
				if path == articlePathOf(&p) {
					selector = "#article-body"
				}
				body := mentionTestSection(t, s, path, "", selector)
				links := body.Find("a.mention")
				if links.Length() != 2 || links.First().Text() != "@Lin@social.example" || body.Find("strong a.mention").Text() != handle {
					t.Errorf("%s: lost original spelling, formatting or links: %q", path, links.Text())
				}
				links.Each(func(_ int, a *goquery.Selection) {
					if a.AttrOr("href", "") != profile || a.AttrOr("target", "") != "_blank" || !strings.Contains(a.AttrOr("rel", ""), "noopener") || !strings.Contains(a.AttrOr("rel", ""), "noreferrer") {
						t.Errorf("%s: unsafe or indirect mention link: %v", path, a.Get(0).Attr)
					}
				})
				if body.Find("code").Text() != handle || body.Find("code a").Length() != 0 || body.Find("a[href='https://example.org/guide']").Text() != handle || body.Find("a").Length() != 3 || !strings.Contains(body.Text(), "@unknown@social.example") {
					t.Errorf("%s: changed code, explicit link or unverified handle: %q", path, body.Text())
				}
			}
			path := articlePathOf(&s.post)
			body := mentionTestSection(t, s, path, "", "#article-body")
			if body.Find(".note-poll").Length() != 1 || body.Find("a[href='"+profile+"']").Length() != 2 {
				t.Error("missing embedded poll or surrounding mention links")
			}
			if older := mentionTestSection(t, s, path+"/v1", "", "#article-body"); older.Find("a").Length() != 0 || !strings.Contains(older.Text(), handle) {
				t.Error("historical text borrowed the current actor binding")
			}
			var articles []model.Article
			if err := s.db.Preload("Author").Order("slug").Find(&articles).Error; err != nil {
				t.Fatal(err)
			}
			items := publicFeedItems(articles)
			if len(items) != 2 {
				t.Fatal("expected both publications in feed")
			}
			for _, item := range items {
				if strings.Contains(item.Content, "private-only") || strings.Count(item.Content, `href="`+profile+`"`) != 2 {
					t.Errorf("feed %s missing public mention links or exposed hidden text", item.Title)
				}
			}
			if err := s.db.Model(&s.post).Update("content", "ordinary "+handle).Error; err != nil {
				t.Fatal(err)
			}
			if got := mentionTestSection(t, s, path, "", "#article-body").Find("a[href='" + profile + "']").Text(); got != handle {
				t.Errorf("plain article link %q", got)
			}
			if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: actor}).Error; err != nil {
				t.Fatal(err)
			}
			if blocked := mentionTestSection(t, s, path, "", "#article-body"); blocked.Find("a").Length() != 0 || !strings.Contains(blocked.Text(), handle) {
				t.Error("blocked account should remain literal text")
			}
		})
	}
}

func TestPostgresQuoteAuthorLinks(t *testing.T) {
	for _, name := range []string{"indie", "cactus", "folio"} {
		t.Run(name, func(t *testing.T) {
			s := newFollowingTestSite(t, name)
			s.pages.Get("/{slug}", article)
			const actor = "https://social.example/users/lin"
			post := model.RemotePost{Kind: model.FollowKindFediverse, ObjectID: actor + "/notes/spring", AuthorID: actor, AuthorHandle: "@lin@social.example", AuthorURL: "https://social.example/@lin", URL: "https://social.example/@lin/1", Content: "<p>Spring</p>", Visibility: model.AudiencePublic}
			if err := s.db.Create(&post).Error; err != nil {
				t.Fatal(err)
			}
			quote := model.Article{Slug: "quoted", AuthorID: &s.author.ID, Content: "First flowers", ObjectType: "Note", TemplateID: solitudes.ArticleTemplateID, OutgoingQuote: model.OutgoingQuote{Quote: post.ObjectID, QuoteAuthor: actor, QuoteAuthorization: actor + "/stamp"}}
			if err := s.db.Create(&quote).Error; err != nil {
				t.Fatal(err)
			}
			status := model.FederatedStatus{ID: "fc988379-af00-4a25-abac-861bfb90c61a", AccountID: s.author.ID, Audience: model.AudienceFollowers, Body: "Flowers", OutgoingQuote: quote.OutgoingQuote, QuotePublished: true}
			if err := s.db.Create(&status).Error; err != nil {
				t.Fatal(err)
			}
			views := []struct{ path, token string }{{articlePathOf(&quote), ""}, {accountStatusesPath, "author-session"}}
			for _, view := range views {
				card := mentionTestSection(t, s, view.path, view.token, ".quoted-post")
				links := card.Find("a")
				if links.Length() != 2 || links.First().AttrOr("href", "") != externalLink(post.AuthorURL) || links.First().Text() != post.AuthorHandle {
					t.Errorf("%s: missing author profile", view.path)
				}
				if links.Last().AttrOr("href", "") != externalLink(post.URL) || !strings.Contains(links.Last().Text(), "Original post") || !strings.Contains(card.Text(), "Spring") {
					t.Errorf("%s: missing original link or excerpt: %q", view.path, card.Text())
				}
			}
			if err := s.db.Model(&post).Update("visibility", model.AudienceFollowers).Error; err != nil {
				t.Fatal(err)
			}
			for _, view := range views {
				hidden := mentionTestSection(t, s, view.path, view.token, ".quoted-post")
				if hidden.Find("a").Length() != 0 || strings.Contains(hidden.Text(), "Spring") || strings.Contains(hidden.Text(), post.AuthorHandle) {
					t.Errorf("%s: private original left a visible profile link or quote", view.path)
				}
			}
		})
	}
}

func TestPostgresMentionProfileIsolation(t *testing.T) {
	s := newFediverseTestSite(t)
	const handle = "@lin@social.example"
	old := model.RemoteActor{ID: "https://actors.example/users/original", URL: "https://actors.example/@lin"}
	current := model.RemoteActor{ID: "https://actors.example/users/new", URL: "https://different.example/@lin"}
	if err := s.db.Create(&[]model.RemoteActor{old, current}).Error; err != nil {
		t.Fatal(err)
	}
	publication := func(id string) model.Article {
		return model.Article{Author: s.author, TemplateID: solitudes.ArticleTemplateID, Visibility: model.VisibilityPublic, FederationMentions: map[string]string{handle: id}}
	}
	a, b, private, blocked := publication(old.ID), publication(current.ID), publication(old.ID), publication(old.ID)
	private.Visibility = model.VisibilityPrivate
	blocked.Author.BlockedActors = []string{old.ID}
	pending := publication("")
	pending.FederationMentions = nil
	pending.MentionRetries = []model.ArticleMentionRetry{{Handle: handle, ActorID: old.ID}}
	unspecified := publication(old.ID)
	unspecified.Visibility = ""
	loadMentionProfiles(s.db, &a, &b, &private, &blocked, &pending, &unspecified)
	if a.MentionProfiles[handle] != old.URL || b.MentionProfiles[handle] != current.ID || a.FederationMentions[handle] != old.ID {
		t.Fatalf("original and reassigned handle mixed: %v %v", a.MentionProfiles, b.MentionProfiles)
	}
	if len(private.MentionProfiles)+len(blocked.MentionProfiles)+len(pending.MentionProfiles)+len(unspecified.MentionProfiles) != 0 {
		t.Error("a non-public, blocked or pending mention was linked")
	}
	if err := s.db.Delete(&old).Error; err != nil {
		t.Fatal(err)
	}
	loadMentionProfiles(s.db, &a, &b)
	if len(a.MentionProfiles) != 0 || b.MentionProfiles[handle] != current.ID {
		t.Error("deleted actor's handle was reused")
	}
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "social.example"}).Error; err != nil {
		t.Fatal(err)
	}
	loadMentionProfiles(s.db, &b)
	if len(b.MentionProfiles) != 0 || b.FederationMentions[handle] != current.ID {
		t.Error("blocked discovery domain retained a link or changed the delivery identity")
	}
}
