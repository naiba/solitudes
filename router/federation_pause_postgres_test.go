//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// An author who loses the right to publish is paused the way Mastodon
// suspends an account: followers' servers are told, queued deliveries are
// dropped, followers are kept; given the role back, the author resumes.
func TestPostgresAuthorWhoCannotPublishIsPausedAndResumes(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	// Disabling an account also ends its sessions and grants; the user list counts applications.
	if err := site.db.AutoMigrate(&model.AuditEvent{}, &model.LoginSummary{}, &model.OIDCClient{}, &model.OIDCAuthRequest{}, &model.OIDCAccessToken{}, &model.OIDCRefreshToken{}); err != nil {
		t.Fatal(err)
	}
	site.pages.Post("/admin/users/{id}/role", requireAdmin, setUserRole)
	site.pages.Post("/admin/users/{id}/disable", requireAdmin, disableUser)
	site.pages.Get("/admin/users", requireAdmin, usersPage)
	remote := newFakeFediverseServer(t)
	follow := map[string]any{"id": remote.actorID() + "#follow/1", "type": "Follow", "actor": remote.actorID(), "object": actorID(site.reader.ID)}
	if status, body := site.do(t, remote.signedActivity(t, "/ap/users/"+site.reader.ID+"/inbox", follow)); status != http.StatusAccepted {
		t.Fatalf("follow: %d %s", status, body)
	}
	deliverDueActivities()
	sent := func(kind string) []activitypub.Object {
		var found []activitypub.Object
		for _, delivery := range remote.deliveries() {
			if delivery.Type() == kind {
				found = append(found, delivery)
			}
		}
		return found
	}
	// Something queued for Morgan before the change is not sent after it.
	if err := enqueueDelivery(site.reader.ID, []string{remote.server.URL + "/users/alice/inbox"}, map[string]any{"id": "https://example.test/stale",
		"type": "Create", "actor": actorID(site.reader.ID), "object": map[string]any{"id": "https://example.test/stale-note", "type": "Note"}}); err != nil {
		t.Fatal(err)
	}
	role := func(value string) {
		t.Helper()
		if status, _, _ := site.page(t, http.MethodPost, "/admin/users/"+site.reader.ID+"/role", "author-session", url.Values{"role": {value}}); status != http.StatusSeeOther {
			t.Fatalf("role %s: %d", value, status)
		}
	}
	paused := func() *model.Account {
		t.Helper()
		var account model.Account
		if err := site.db.Take(&account, "id = ?", site.reader.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return &account
	}
	// The admin is warned before an author with a fediverse account is
	// made a reader. The list rendered an author's row with a confirm that
	// read a field the list rows did not have, and failed for every author.
	roleConfirms := func() int {
		t.Helper()
		status, body, _ := site.page(t, http.MethodGet, "/admin/users", "author-session", nil)
		if status != http.StatusOK {
			t.Fatalf("admin user list: %d", status)
		}
		return strings.Count(body, "confirm(")
	}
	if count := roleConfirms(); count != 1 {
		t.Fatalf("role forms that warn before pausing: %d, want only Morgan's", count)
	}

	role(string(model.RoleUser))
	if paused().FederationPausedAt == nil {
		t.Fatal("a demoted author's fediverse account is not paused")
	}
	if count := roleConfirms(); count != 0 {
		t.Fatalf("role forms that warn after Morgan is a reader: %d", count)
	}
	var queued []model.FediverseDelivery
	site.db.Find(&queued, "account_id = ?", site.reader.ID)
	if len(queued) != 1 || queued[0].Activity != profileUpdateActivity {
		t.Fatalf("queued for the paused author: %+v", queued)
	}
	deliverDueActivities()
	updates := sent("Update")
	if len(updates) != 1 || len(sent("Create")) != 0 {
		t.Fatalf("sent while pausing: %+v", remote.deliveries())
	}
	suspended := updates[0].Embedded("object")
	if suspended.String("id") != actorID(site.reader.ID) || suspended["suspended"] != true || suspended["summary"] != nil {
		t.Fatalf("the suspension as sent: %+v", suspended)
	}
	// Other servers can still look the account up, and see it suspended.
	if status, body, _ := site.get(t, "/ap/users/"+site.reader.ID, activitypub.ContentType); status != http.StatusOK || !strings.Contains(string(body), "\"suspended\":true") {
		t.Fatalf("paused actor: %d %s", status, body)
	}
	if status, _, _ := site.get(t, "/.well-known/webfinger?resource=acct:morgan@example.test", ""); status != http.StatusOK {
		t.Fatalf("paused account by WebFinger: %d", status)
	}
	var followers int64
	if err := site.db.Model(&model.FediverseFollower{}).Where("account_id = ?", site.reader.ID).Count(&followers).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if followers != 1 {
		t.Fatal("a paused author lost their followers")
	}
	if _, body, _ := site.page(t, http.MethodGet, "/following", "reader-session", nil); !strings.Contains(body, "following-authors-only") {
		t.Fatal("a paused author can still use the following pages")
	}
	// An article of a paused author is not sent.
	article := model.Article{Title: "While paused", Slug: "while-paused", Content: "Quiet.", TemplateID: solitudes.ArticleTemplateID, Version: 1,
		Visibility: model.VisibilityPublic, AuthorID: &site.reader.ID}
	if err := site.db.Create(&article).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateArticle(&article, "Create"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	deliverDueActivities()
	if len(sent("Create")) != 0 {
		t.Fatal("a paused author's article was sent")
	}

	// The role comes back: the full profile goes out, lifting the suspension.
	if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("bio", "Writes about rivers.").Error; err != nil {
		t.Fatal(err)
	}
	role(string(model.RoleEditor))
	if paused().FederationPausedAt != nil {
		t.Fatal("an author given the role back is still paused")
	}
	deliverDueActivities()
	updates = sent("Update")
	if len(updates) != 2 {
		t.Fatalf("updates after resuming: %d", len(updates))
	}
	resumed := updates[1].Embedded("object")
	if _, flagged := resumed["suspended"]; flagged || !strings.Contains(resumed.String("summary"), "Writes about rivers.") || resumed.String("preferredUsername") != "morgan" {
		t.Fatalf("the resumed profile as sent: %+v", resumed)
	}

	// Disabling an author pauses them too.
	if status, _, _ := site.page(t, http.MethodPost, "/admin/users/"+site.reader.ID+"/disable", "author-session", url.Values{"confirm": {"disable"}}); status != http.StatusSeeOther {
		t.Fatalf("disable: %d", status)
	}
	if paused().FederationPausedAt == nil {
		t.Fatal("a disabled author is not paused")
	}

	// A reader who never had a fediverse account has nothing to pause.
	username := "lee"
	reader := model.Account{Email: "lee@example.test", Nickname: "Lee", Username: &username, Role: model.RoleUser}
	if err := site.db.Create(&reader).Error; err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{string(model.RoleEditor), string(model.RoleUser)} {
		if status, _, _ := site.page(t, http.MethodPost, "/admin/users/"+reader.ID+"/role", "author-session", url.Values{"role": {value}}); status != http.StatusSeeOther {
			t.Fatalf("role %s: %d", value, status)
		}
	}
	var lee model.Account
	if err := site.db.Take(&lee, "id = ?", reader.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	var leeDeliveries int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("account_id = ?", reader.ID).Count(&leeDeliveries).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if lee.FederationPausedAt != nil || leeDeliveries != 0 {
		t.Fatalf("an account that never federated was paused: %+v, %d deliveries", lee.FederationPausedAt, leeDeliveries)
	}
	if status, _, _ := site.get(t, "/ap/users/"+reader.ID, activitypub.ContentType); status != http.StatusNotFound {
		t.Fatalf("a reader is a fediverse actor: %d", status)
	}
}

// A short post goes out as a Note, so Mastodon shows it
// whole; its pictures are attachments. Other articles stay Articles.
func TestPostgresShortPostsGoOutAsNotes(t *testing.T) {
	site := newFediverseTestSite(t)
	short := model.Article{ID: "4f9f3a6e-0c56-4e1c-9a33-5c0a8e2f7d11", Title: "20261215093000", Slug: "20261215093000",
		Content: "Coffee by the **river**.\n\n![a cat on a wall](/upload/cat.png)\n\nSee you soon.", TemplateID: solitudes.ArticleTemplateID,
		Version: 1, Visibility: model.VisibilityPublic, AuthorID: &site.author.ID, ObjectType: "Note", RawTags: "life"}
	if err := site.db.Create(&short).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Take(&short, "id = ?", short.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	object := activitypub.Object(articleObject(&short))
	content := object.String("content")
	attachments, _ := object["attachment"].([]any)
	tags, _ := object["tag"].([]any)
	if object.Type() != "Note" || object["name"] != nil || object["summary"] != nil || !strings.Contains(content, "<strong>river</strong>") ||
		!strings.Contains(content, "See you soon.") || strings.Contains(content, "<img") || strings.Contains(content, "<figure") {
		t.Fatalf("short post as sent: %+v", object)
	}
	if len(attachments) != 1 {
		t.Fatalf("attachments %+v", attachments)
	}
	picture := activitypub.Object(attachments[0].(map[string]any))
	if picture.String("url") != publicBaseURL()+"/upload/cat.png" || picture.String("mediaType") != "image/png" || picture.String("name") != "a cat on a wall" {
		t.Fatalf("picture %+v", picture)
	}
	if len(tags) != 1 || activitypub.Object(tags[0].(map[string]any)).String("name") != "#life" {
		t.Fatalf("tags %+v", tags)
	}
	if object.String("url") != publicBaseURL()+"/20261215093000/v1" {
		t.Fatalf("url %q", object.String("url"))
	}
	long := activitypub.Object(articleObject(&site.post))
	if long.Type() != "Article" || long.String("name") != site.post.Title {
		t.Fatalf("an article as sent: %+v", long)
	}
}

// federatedReader is Morgan, an editor with a fediverse account and one
// follower.
func federatedReader(t *testing.T) *followingTestSite {
	t.Helper()
	site := newFollowingTestSite(t, "indie")
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: "https://remote.example/users/x", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := actorKey(site.reader.ID); err != nil {
		t.Fatal(err)
	}
	return site
}

func readerPausedAt(t *testing.T, site *followingTestSite) *time.Time {
	t.Helper()
	var account model.Account
	if err := site.db.Take(&account, "id = ?", site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	return account.FederationPausedAt
}

// An author given the right to publish back is resumed even when the
// Update telling followers' servers could not be queued at once: the
// next pass (the start, the hourly maintenance) resumes it. Only pauses
// were made again at start, and a resume that failed left the account
// shown as suspended on those servers for good.
func TestPostgresAResumeThatCouldNotBeQueuedIsMadeLater(t *testing.T) {
	site := federatedReader(t)
	if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("federation_paused_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	failInserts(t, site.db, "fediverse_deliveries")
	syncFederationState(site.reader.ID)
	if readerPausedAt(t, site) == nil {
		t.Fatal("resumed, though followers' servers were never told")
	}
	site.db.Callback().Create().Remove("test:fail-inserts-fediverse_deliveries")
	syncFederationStates()
	var updates int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("account_id = ? AND activity = ?", site.reader.ID, profileUpdateActivity).Count(&updates).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if readerPausedAt(t, site) != nil || updates == 0 {
		t.Fatalf("not resumed later: paused %v, %d Updates queued", readerPausedAt(t, site), updates)
	}
}

// A pause or resume is decided on the account as read, checked again,
// locked, when it is saved, and decided again when it changed meanwhile.
// Unchecked, an author given the right back meanwhile was paused anyway,
// and a resume prepared before a profile save replaced that save's
// Update with the old profile.
func TestPostgresAPauseOrResumeIsDecidedOnTheAccountAsItIsSaved(t *testing.T) {
	t.Run("paused while given the right back", func(t *testing.T) {
		site := federatedReader(t)
		if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleUser).Error; err != nil {
			t.Fatal(err)
		}
		changeBeforeLocking(t, site.db, "accounts", func(db *gorm.DB) {
			db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleEditor)
		})
		syncFederationState(site.reader.ID)
		var notices int64
		if err := site.db.Model(&model.FediverseDelivery{}).Where("account_id = ?", site.reader.ID).Count(&notices).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if readerPausedAt(t, site) != nil || notices != 0 {
			t.Fatalf("an author who may publish was paused: %v, %d notices", readerPausedAt(t, site), notices)
		}
	})
	t.Run("resumed while the profile changes", func(t *testing.T) {
		site := federatedReader(t)
		if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("federation_paused_at", time.Now()).Error; err != nil {
			t.Fatal(err)
		}
		changeBeforeLocking(t, site.db, "accounts", func(db *gorm.DB) {
			db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("nickname", "Renamed meanwhile")
		})
		syncFederationState(site.reader.ID)
		payloads := queuedPayloads(t, site.db, "Update", actorID(site.reader.ID))
		if readerPausedAt(t, site) != nil || len(payloads) != 1 || payloads[0]["object"].(map[string]any)["name"] != "Renamed meanwhile" {
			t.Fatalf("resumed with %v, paused %v", payloads, readerPausedAt(t, site))
		}
	})
}
