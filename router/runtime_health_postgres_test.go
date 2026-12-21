//go:build postgres_test

package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func TestPostgresFeedTransportRecovery(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	for _, tc := range []struct {
		name                    string
		first                   error
		status, calls, failures int
	}{
		{"ok", nil, 200, 1, 0}, {"missing", nil, 404, 1, 1}, {"refused", egress.ErrUnsafeAddress, 0, 1, 1}, {"offline", egress.ErrNoProxy, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := model.FeedSource{URL: "https://" + tc.name + ".example/feed", NextFetchAt: time.Now().Add(-time.Hour).Truncate(time.Microsecond), ETag: "known"}
			if err := s.db.Create(&src).Error; err != nil {
				t.Fatal(err)
			}
			calls := 0
			newFediverseClient = func() *http.Client {
				return &http.Client{Timeout: time.Second, Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if d, _ := r.Context().Deadline(); time.Until(d) < 25*time.Second || time.Until(d) > 30*time.Second {
						t.Errorf("poll budget %s", time.Until(d))
					}
					if r.Header.Get("If-None-Match") != "known" {
						t.Error("dropped validator")
					}
					if calls == 1 && tc.first != nil {
						return nil, tc.first
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(`<rss version="2.0"><channel><title>Recovered</title></channel></rss>`)), Request: r, Header: http.Header{"Etag": {"new"}}}, nil
				})}
			}
			pollFeed(&src)
			var got model.FeedSource
			if err := s.db.Take(&got, "url=?", src.URL).Error; err != nil {
				t.Fatal(err)
			}
			if calls != tc.calls || got.Failures != tc.failures || (got.LocalFailureSince != nil) != errors.Is(tc.first, egress.ErrNoProxy) || (got.LastFetchedAt != nil) != (tc.status == 200) || tc.status == 200 && got.ETag != "new" {
				t.Fatalf("calls=%d poll=%+v", calls, got)
			}
		})
	}
}

func TestPostgresFeedTunnelBudget(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	newFediverseClient = publicFetchClient
	for _, tc := range []struct {
		name                         string
		drop, status, attempts, fail int
	}{{"disconnect", 1, 200, 2, 0}, {"down", 1, 503, 2, 1}, {"exhausted", 7, 0, 3, 1}, {"parse", 0, 200, 1, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("If-None-Match") != "known" {
					t.Error("lost validator")
				}
				if int(calls.Add(1)) <= tc.drop {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				w.Header().Set("ETag", "new")
				w.WriteHeader(tc.status)
				if tc.name != "parse" {
					io.WriteString(w, `<rss version="2.0"><channel><title>Recovered</title></channel></rss>`)
				}
			}))
			defer site.Close()
			const dest = "93.184.215.14:80"
			proxy := egresstest.UseRouted(t, map[string][]string{"reader.example": {"93.184.215.14"}}, func(addr string) bool { return addr == dest }, map[string]string{dest: site.Listener.Addr().String()})
			src := model.FeedSource{URL: "http://reader.example/" + tc.name, NextFetchAt: time.Now().Add(-time.Hour), ETag: "known"}
			if err := s.db.Create(&src).Error; err != nil {
				t.Fatal(err)
			}
			pollFeed(&src)
			var got model.FeedSource
			if err := s.db.Take(&got, "url=?", src.URL).Error; err != nil {
				t.Fatal(err)
			}
			if len(proxy.Targets()) != tc.attempts || int(calls.Load()) != tc.attempts || got.Failures != tc.fail || (got.LastFetchedAt != nil) != (tc.fail == 0) || tc.fail == 0 && got.ETag != "new" || tc.fail > 0 && got.ETag != "known" {
				t.Fatalf("tunnels=%v calls=%d poll=%+v", proxy.Targets(), calls.Load(), got)
			}
		})
	}
}

func TestPostgresDeferredArticleDiscovery(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	handle := "@bob@" + remote.host()
	s.post.Content = handle + " @missing@" + remote.host() + "\n\n```access:private\n@carol@" + remote.host() + "\n```"
	if err := s.db.Save(&s.post).Error; err != nil {
		t.Fatal(err)
	}
	original := newFediverseClient
	newFediverseClient = func() *http.Client {
		return &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Query().Get("resource"), "bob@") {
				return &http.Response{StatusCode: 503, Body: http.NoBody, Request: r}, nil
			}
			return http.DefaultTransport.RoundTrip(r)
		})}
	}
	if err := federateArticle(&s.post, "Create"); err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := s.db.Raw("SELECT to_jsonb(a)->>'mention_next_attempt_at' IS NOT NULL FROM articles a WHERE id=?", s.post.ID).Row().Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if !pending {
		t.Error("transient WebFinger failure silently lost the sole recipient")
	}
	_, _, err := webfingerActor(context.Background(), "bob", remote.host())
	if !retryDocumentFetch(err) {
		t.Error("503 should be retryable")
	}
	newFediverseClient = original
	var queued model.Article
	if err := s.db.Take(&queued, "id=?", s.post.ID).Error; err != nil || len(queued.MentionRetries) != 1 || queued.MentionRetries[0].Handle != handle {
		t.Fatalf("wanted only the transient recipient: %+v %v", queued.MentionRetries, err)
	}
	due := *queued.MentionNextAttemptAt
	discoverDueMentions(due.Add(-time.Microsecond))
	var count int64
	if err := s.db.Model(&model.FediverseDelivery{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("premature attempt", count, err)
	}
	discoverDueMentions(due)
	discoverDueMentions(due.Add(time.Hour))
	var after model.Article
	if err := s.db.Take(&after, "id=?", s.post.ID).Error; err != nil || len(after.MentionRetries) != 0 || after.MentionNextAttemptAt != nil || after.FederationMentions[handle] != remote.actor("bob") || !after.UpdatedAt.After(queued.UpdatedAt) {
		t.Fatalf("not recovered: %v %v %v", after.MentionRetries, after.FederationMentions, err)
	}
	var deliveries []model.FediverseDelivery
	if err := s.db.Find(&deliveries).Error; err != nil || len(deliveries) != 1 || deliveries[0].Activity != "Create Article" || deliveries[0].Inbox != remote.actor("bob")+"/inbox" || strings.Contains(deliveries[0].Payload, "carol") {
		t.Fatalf("bad route: %+v %v", deliveries, err)
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if remote.actorGets["carol"] != 0 || remote.actorGets["bob"] != 1 || remote.webfingerGets != 2 {
		t.Errorf("unexpected requests: %v, %d", remote.actorGets, remote.webfingerGets)
	}
}

func TestPostgresAdminRuntimeHealth(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.AutoMigrate(&model.OIDCClient{}, &model.AuditEvent{}, &model.LoginSummary{}, &model.FeedVisit{}, &model.OperationDay{}); err != nil {
		t.Fatal(err)
	}
	s.pages.Get("/admin", requireAdmin, manager)
	now := time.Now()
	src := model.FeedSource{URL: "https://news.example/private?token=feed-secret", LastError: "feed-secret", NextFetchAt: now, Failures: 3, LastFetchedAt: &now}
	if err := s.db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FollowedSource{AccountID: s.reader.ID, Target: src.URL, Kind: model.FollowKindFeed, State: model.FollowStateFailing}).Error; err != nil {
		t.Fatal(err)
	}
	for rank := 1; rank <= 11; rank++ {
		for n := 0; n < rank; n++ {
			if err := s.db.Create(&model.FeedVisit{IP: fmt.Sprintf("192.0.2.%02d", rank), CreatedAt: now}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	for n := 0; n < 12; n++ {
		if err := s.db.Create(&model.FeedVisit{IP: "192.0.2.99", CreatedAt: now.Add(-25 * time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	status, body, _ := s.page(t, "GET", "/admin", "author-session", nil)
	last := 0
	for rank := 11; rank >= 2; rank-- {
		at := strings.Index(body, fmt.Sprintf("192.0.2.%02d", rank))
		if at <= last {
			t.Errorf("RSS top ten missing or misordered rank %d", rank)
			break
		}
		last = at
	}
	if strings.Contains(body, "192.0.2.01") || strings.Contains(body, "192.0.2.99") {
		t.Error("RSS top ten includes old or over-limit entries")
	}
	if status != 200 || !strings.Contains(body, "health-history") || !strings.Contains(body, "health-database") || !strings.Contains(body, "/refresh") || !strings.Contains(body, "runtime-health") || !strings.Contains(body, "news.example") || strings.Contains(body, "feed-secret") {
		t.Fatalf("missing or unsafe operational status: http %d", status)
	}
	if !strings.Contains(body, `<section class="wf-card runtime-health"`) || strings.Contains(body, `id="noteContent"`) || strings.Contains(body, `href="/admin/note"`) || strings.Contains(body, `href="/admin/publish"`) || strings.Contains(body, `data-testid="dashboard-quick-note"`) {
		t.Error("dashboard must show service health without personal publishing actions")
	}
	if status, body, _ := s.page(t, "GET", "/admin", "reader-session", nil); status != 403 || strings.Contains(body, "news.example") {
		t.Fatal("non-admin saw private diagnostics", status)
	}
}

func TestPostgresBookNavigationCurrentPage(t *testing.T) {
	for _, theme := range []string{"cactus", "indie", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			data, err := os.ReadFile("resource/themes/site/" + theme + "/metadata.json")
			if err != nil {
				t.Fatal(err)
			}
			var meta struct{ Config map[string]any }
			if err := json.Unmarshal(data, &meta); err != nil {
				t.Fatal(err)
			}
			solitudes.System.Config().Site.ThemeConfig = meta.Config
			s.pages.Get("/books/", book)
			status, body, _ := s.page(t, "GET", "/books/", "", nil)
			doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
			if status != 200 || err != nil {
				t.Fatal(status, err)
			}
			links := doc.Find(`a[href="/books/"]`)
			if links.Length() == 0 || links.Not(`[aria-current="page"]`).Length() != 0 {
				t.Errorf("current page marked on %d/%d links", links.Filter(`[aria-current="page"]`).Length(), links.Length())
			}
		})
	}
}

func TestPostgresDeferredMentionRecipientChange(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	bob := newFollowableServer(t)
	replacement := newFollowableServer(t)
	s.post.Content = "@bob@" + bob.host()
	if err := s.db.Save(&s.post).Error; err != nil {
		t.Fatal(err)
	}
	phase := 0
	newFediverseClient = func() *http.Client {
		return &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
			if phase == 0 && r.URL.Path == "/users/bob" {
				return &http.Response{StatusCode: 503, Body: http.NoBody, Request: r}, nil
			}
			if phase == 1 && r.URL.Path == "/.well-known/webfinger" {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/jrd+json"}}, Body: io.NopCloser(strings.NewReader(`{"subject":"acct:bob@` + bob.host() + `","links":[{"rel":"self","type":"application/activity+json","href":"` + replacement.actor("bob") + `"}]}`)), Request: r}, nil
			}
			return http.DefaultTransport.RoundTrip(r)
		})}
	}
	if err := federateArticle(&s.post, "Create"); err != nil || s.post.MentionNextAttemptAt == nil {
		t.Fatal("unavailable actor was lost", err)
	}
	phase = 1
	discoverDueMentions(*s.post.MentionNextAttemptAt)
	var after model.Article
	if err := s.db.Take(&after, "id=?", s.post.ID).Error; err != nil || after.MentionNextAttemptAt != nil || after.MentionFailures != 1 || len(after.FederationMentions) != 0 {
		t.Fatalf("handle reassignment after successful WebFinger: %v, failures %d, %v", after.FederationMentions, after.MentionFailures, err)
	}
	var n int64
	if err := s.db.Model(&model.FediverseDelivery{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestPostgresDeferredMentionPublicationState(t *testing.T) {
	for _, state := range []string{"success", "withdraw", "blocked", "missing"} {
		t.Run(state, func(t *testing.T) {
			s, save := editorSite(t)
			remote := newFollowableServer(t)
			post := s.post
			handle := "@bob@" + remote.host()
			// The editor submits the object type independently of tags, even on withdrawal.
			post.ObjectType = model.ObjectNote
			post.Content = "Note " + handle
			original := newFediverseClient
			newFediverseClient = func() *http.Client {
				return &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 429, Body: http.NoBody, Request: r}, nil
				})}
			}
			if status := save(articleForm(post, model.VisibilityPublic, "")); status != 200 {
				t.Fatal(status)
			}
			s.pages.Get("/{slug}", article)
			pending := mentionTestSection(t, s, articlePathOf(&post), "", "#article-body")
			if !strings.Contains(pending.Text(), handle) || pending.Find("a").Length() != 0 {
				t.Fatal("a pending mention must stay visible as plain text")
			}
			var job, stale model.Article
			for _, copy := range []*model.Article{&job, &stale} {
				if err := s.db.Take(copy, "id=?", post.ID).Error; err != nil || copy.MentionNextAttemptAt == nil {
					t.Fatal("no queued mention", err)
				}
				if copy.ObjectType != model.ObjectNote || copy.RawTags != "" {
					t.Fatalf("expected an untagged Note, got %q with tags %q", copy.ObjectType, copy.RawTags)
				}
			}
			due := *job.MentionNextAttemptAt
			if err := s.db.Model(&s.author).Update("federation_paused_at", time.Now()).Error; err != nil {
				t.Fatal(err)
			}
			discoverDueMentions(due)
			var unchanged model.Article
			if err := s.db.Take(&unchanged, "id=?", post.ID).Error; err != nil || unchanged.MentionNextAttemptAt == nil || !unchanged.MentionNextAttemptAt.Equal(due) {
				t.Fatal("paused account consumed retries", err)
			}
			if err := s.db.Model(&s.author).Update("federation_paused_at", nil).Error; err != nil {
				t.Fatal(err)
			}
			newFediverseClient = original
			switch state {
			case "withdraw", "missing":
				newFediverseClient = func() *http.Client {
					return &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
						if r.URL.Path == "/.well-known/webfinger" {
							if state == "missing" {
								return &http.Response{StatusCode: 404, Body: http.NoBody, Request: r}, nil
							}
							if status := save(articleForm(post, model.VisibilityPrivate, "")); status != 200 {
								t.Errorf("withdraw status %d", status)
							}
						}
						return http.DefaultTransport.RoundTrip(r)
					})}
				}
			case "blocked":
				if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: remote.actor("bob")}).Error; err != nil {
					t.Fatal(err)
				}
			}
			err := retryArticleMention(&job, due)
			if state == "withdraw" {
				if !errors.Is(err, errChangedMeanwhile) {
					t.Fatal("stale worker did not notice withdrawal", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if state == "success" {
				if err := retryArticleMention(&stale, due); !errors.Is(err, errChangedMeanwhile) {
					t.Fatal("duplicate retry", err)
				}
			}
			var after model.Article
			if err := s.db.Take(&after, "id=?", post.ID).Error; err != nil || after.MentionNextAttemptAt != nil || len(after.MentionRetries) != 0 {
				t.Fatal("stale jobs", err)
			}
			var deliveries []model.FediverseDelivery
			if err := s.db.Find(&deliveries).Error; err != nil {
				t.Fatal(err)
			}
			var named, updated int
			for _, d := range deliveries {
				if d.Inbox == remote.actor("bob")+"/inbox" {
					named++
					if d.Activity != "Create Note" {
						t.Errorf("new recipient got %s", d.Activity)
					}
				}
				if d.Inbox == "https://remote.example/inbox" && d.Activity == "Update Note" && strings.Contains(d.Payload, remote.actor("bob")) {
					updated++
				}
			}
			if state == "success" {
				if named != 1 || updated < 1 || after.FederationMentions[handle] != remote.actor("bob") || after.MentionFailures != 0 {
					t.Errorf("delivery copies %d to Bob and %d to followers, saved %v", named, updated, after.FederationMentions)
				}
				body := mentionTestSection(t, s, articlePathOf(&post), "", "#article-body")
				link := body.Find("a.mention")
				if link.Text() != handle || link.AttrOr("href", "") != remote.server.URL+"/@bob" {
					t.Error("successful discovery did not link the published short post")
				}
			} else if named != 0 || updated != 0 || len(after.FederationMentions) > 0 || state == "withdraw" && after.Visibility != model.VisibilityPrivate || state == "missing" && after.MentionFailures != 1 {
				t.Errorf("stale or missing terminal state %d, %d, %v, %d", named, updated, after.Visibility, after.MentionFailures)
			}
		})
	}
}
