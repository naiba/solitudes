//go:build postgres_test

package router

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresPublicProfileFollowerCount(t *testing.T) {
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			check := func(locale, want string) {
				t.Helper()
				request := httptest.NewRequest("GET", "https://example.test/@morgan", nil)
				request.Header.Set("Accept-Language", locale)
				w := httptest.NewRecorder()
				s.pages.ServeHTTP(w, request)
				body := strings.ReplaceAll(w.Body.String(), "\u00a0", " ")
				if w.Code != 200 || strings.Contains(body, "follower.example") {
					t.Fatalf("profile status %d or follower identity exposed", w.Code)
				}
				doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				count := doc.Find("[data-testid=profile-follower-count]")
				if strings.Contains(body, `data-testid="public-profile-handle"`) != (want != "") {
					t.Fatal("unexpected handle visibility")
				}
				if want == "" {
					if count.Length() != 0 || doc.Find("nav.profile-connections").Length() != 0 {
						t.Fatal("inactive account shows follower count or profile navigation")
					}
					return
				}
				label := count.Text()
				if link := count.ParentFiltered("a"); link.Length() > 0 {
					label = link.Text()
				}
				if count.Length() != 1 || label != want {
					t.Fatalf("%s profile follower count %q, want %q", locale, label, want)
				}
			}
			check("en", "Followers 0")
			follow := func(account, name string) {
				t.Helper()
				if err := s.db.Create(&model.FediverseFollower{AccountID: account, ActorID: "https://follower.example/" + name, Inbox: "https://follower.example/inbox"}).Error; err != nil {
					t.Fatal(err)
				}
			}
			follow(s.author.ID, "other")
			follow(s.reader.ID, "alice")
			check("en", "Followers 1")
			follow(s.reader.ID, "bob")
			check("zh-CN", "关注者 2")
			check("en", "Followers 2")
			if err := s.db.Model(&s.reader).Update("public_follows", false).Error; err != nil {
				t.Fatal(err)
			}
			check("zh-CN", "2 位关注者")
			check("en", "2 followers")
			if err := s.db.Where("account_id=? AND actor_id=?", s.reader.ID, "https://follower.example/bob").Delete(&model.FediverseFollower{}).Error; err != nil {
				t.Fatal(err)
			}
			check("zh-CN", "1 位关注者")
			check("en", "1 follower")
			if err := s.db.Model(&s.reader).Update("public_follows", true).Error; err != nil {
				t.Fatal(err)
			}
			t.Run("count unavailable", func(t *testing.T) {
				failReads(t, s.db, "fediverse_followers")
				if status, body, _ := s.page(t, "GET", "/@morgan", "", nil); status != 200 || strings.Contains(body, "profile-follower-count") || !strings.Contains(body, "public-profile-handle") {
					t.Fatalf("failed count returned %d", status)
				}
			})
			solitudes.System.Config().Federation.ActivityPubDisabled = true
			check("en", "")
			solitudes.System.Config().Federation.ActivityPubDisabled = false
			if err := s.db.Model(&s.reader).Update("role", model.RoleUser).Error; err != nil {
				t.Fatal(err)
			}
			check("zh-CN", "")
		})
	}
}
