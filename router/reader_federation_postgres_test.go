//go:build postgres_test

package router

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func readerInteractionSite(t *testing.T, theme string) *followingTestSite {
	t.Helper()
	s := newFollowingTestSite(t, theme)
	migrateProfilePageTables(t, s.db)
	s.pages.Get("/account", requireAccount, accountPage)
	s.pages.Get("/account/profile", requireAccount, accountProfilePage)
	s.pages.Get("/account/security", requireAccount, accountSecurityPage)
	s.pages.Post("/account/poll", requireAccount, openReaderPoll)
	s.pages.Post("/account/profile", requireAccount, updateAccountProfile)
	s.pages.Post("/following/private/new", requireAccount, sendPrivateMessage)
	s.pages.Post("/api/comment", commentHandler)
	s.pages.Post("/admin/users/{id}/role", requireAdmin, setUserRole)
	s.pages.Post("/admin/users/{id}/profile", requireAdmin, adminUpdateUserProfile)
	s.app.Get("/ap/articles/:id/replies", publicReplies)
	if err := s.db.Model(&s.reader).Updates(map[string]any{"role": model.RoleUser, "username": nil}).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPostgresReaderUsernamePermissions(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := readerInteractionSite(t, theme)
			const session = "reader-session"
			verifyReader(t, s)
			code, body, _ := s.page(t, "GET", "/account", session, nil)
			if code != 200 || strings.Contains(body, `name="username"`) || strings.Contains(body, `/account/federation`) || !strings.Contains(body, "@reader_") || !strings.Contains(body, `action="/account/poll"`) {
				t.Errorf("reader profile %d must show a generated handle and voting, without controls for username or federation", code)
			}
			code, body, _ = s.page(t, "GET", "/account/profile", session, nil)
			if code != 200 || !strings.Contains(body, `data-testid="account-profile-form"`) || strings.Contains(body, `name="username"`) || strings.Contains(body, "/account/federation") || !strings.Contains(body, "@reader_") {
				t.Errorf("reader settings %d must show the assigned handle without letting the reader change it", code)
			}
			for _, values := range [][]string{{"forged"}, {""}, {"", "override"}, {"not valid"}} {
				if code, _, _ := s.page(t, "POST", "/account/profile", session, url.Values{"nickname": {"Changed"}, "username": values}); code != 403 {
					t.Errorf("reader submitting %q got %d", values, code)
				}
			}
			if code, _, _ := s.page(t, "POST", "/admin/users/"+s.reader.ID+"/profile", session, url.Values{"username": {"bypass"}, "nickname": {"Changed"}, "email": {s.reader.Email}}); code != 403 {
				t.Errorf("used admin edit as reader: %d", code)
			}
			var before model.Account
			if err := s.db.Take(&before, "id=?", s.reader.ID).Error; err != nil || before.Nickname != s.reader.Nickname || !isReaderActor(&before) || !strings.HasPrefix(derefOrEmpty(before.Username), "reader_") {
				t.Fatalf("denied update changed account: %v", err)
			}
			if code, _, _ := s.page(t, "POST", "/account/profile", session, url.Values{"nickname": {"Morgan"}, "role": {"admin"}, "reader_identity": {"false"}, "federation_paused_at": {"now"}, "federation_enabled": {"false"}}); code != 303 {
				t.Fatalf("profile update: %d", code)
			}
			var after model.Account
			if err := s.db.Take(&after, "id=?", s.reader.ID).Error; err != nil || !isReaderActor(&after) || derefOrEmpty(after.Username) != *before.Username {
				t.Fatalf("injected identity fields applied: %v", err)
			}
			if err := s.db.Model(&s.reader).Update("username", "existing").Error; err != nil {
				t.Fatal(err)
			}
			if code, _, _ := s.page(t, "POST", "/account/profile", session, url.Values{"nickname": {"Updated"}}); code != 303 {
				t.Errorf("could not edit nickname: %d", code)
			}
			var a model.Account
			if err := s.db.Take(&a, "id=?", s.reader.ID).Error; err != nil || derefOrEmpty(a.Username) != "existing" || a.Nickname != "Updated" {
				t.Fatalf("profile lost existing name: %v %v %q", err, a.Username, a.Nickname)
			}
			if code, _, _ := s.page(t, "POST", "/account/profile", session, url.Values{"nickname": {"Updated"}, "username": {"replacement"}}); code != 403 {
				t.Errorf("reader renamed: %d", code)
			}
			if code, _, _ := s.page(t, "POST", "/account/profile", "author-session", url.Values{"nickname": {"Ada"}, "username": {"editor_name"}}); code != 303 {
				t.Fatalf("author rename %d", code)
			}
		})
	}
}

func TestPostgresReaderIdentityAndComments(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	const session = "reader-session"
	code, old := postComment(t, s, "Only here.")
	if code != 200 || old == "" {
		t.Fatalf("local comment %d", code)
	}
	verifyReader(t, s)
	var a model.Account
	if err := s.db.Take(&a, "id=?", s.reader.ID).Error; err != nil || !strings.HasPrefix(derefOrEmpty(a.Username), "reader_") || a.Role != model.RoleUser {
		t.Fatalf("identity %v %v", a.Username, err)
	}
	original := *a.Username
	actor := func() activitypub.Object {
		code, raw, _ := s.get(t, "/ap/users/"+a.ID, activitypub.ContentType)
		var doc activitypub.Object
		if code != 200 || json.Unmarshal(raw, &doc) != nil || doc.String("id") != actorID(a.ID) || doc.Embedded("publicKey").String("publicKeyPem") == "" {
			t.Fatalf("actor %d %s", code, raw)
		}
		return doc
	}
	before := actor()
	if before.String("preferredUsername") != original || before["discoverable"] != false {
		t.Fatal("wrong reader profile")
	}
	for _, path := range []string{"/following/sources", "/following/private/new", "/following/library", "/account/profile"} {
		if code, _, _ := s.page(t, "POST", path, session, url.Values{"action": {"publish_status"}, "username": {"stolen"}, "nickname": {"test"}}); code != 403 {
			t.Errorf("%s %d", path, code)
		}
	}
	f := newFollowableServer(t)
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: f.actor("bob"), Inbox: f.actor("bob") + "/inbox", FollowID: "follow"}).Error; err != nil {
		t.Fatal(err)
	}
	code, id := postComment(t, s, "A public answer.")
	if code != 200 || id == "" {
		t.Fatalf("reader comment %d", code)
	}
	assertAccess := func(id string, want int) {
		t.Helper()
		if code, _, _ := s.get(t, "/ap/comments/"+id, activitypub.ContentType); code != want {
			t.Errorf("comment %s %d want %d", id, code, want)
		}
	}
	assertAccess(old, 404)
	assertAccess(id, 200)
	code, body, _ := s.get(t, "/ap/articles/"+s.post.ID+"/replies", activitypub.ContentType)
	if code != 200 || !strings.Contains(string(body), id) || strings.Contains(string(body), old) {
		t.Errorf("replies %d %s", code, body)
	}
	deliverDueActivities()
	f.mu.Lock()
	sent := append([][]byte(nil), f.bodies...)
	f.mu.Unlock()
	var create activitypub.Object
	if len(sent) != 1 || json.Unmarshal(sent[0], &create) != nil || create.String("actor") != actorID(a.ID) || create.Embedded("object").String("inReplyTo") != articleObjectID(s.post.ID) {
		t.Fatalf("reader delivery %q", sent)
	}
	solitudes.System.Config().Federation.ActivityPubDisabled = true
	assertAccess(id, 404)
	code, local := postComment(t, s, "Paused")
	if code != 200 || local == "" {
		t.Fatalf("paused comment %d", code)
	}
	solitudes.System.Config().Federation.ActivityPubDisabled = false
	assertAccess(id, 200)
	assertAccess(local, 404)
	if code, _, _ := s.page(t, "POST", "/admin/users/"+a.ID+"/role", "author-session", url.Values{"role": {"editor"}}); code != 303 {
		t.Fatalf("promotion %d", code)
	}
	if code, _, _ := s.page(t, "POST", "/account/profile", session, url.Values{"nickname": {"Morgan"}, "username": {"morgan"}}); code != 303 {
		t.Fatalf("rename %d", code)
	}
	after := actor()
	if after.String("preferredUsername") != "morgan" || before.Embedded("publicKey").String("publicKeyPem") != after.Embedded("publicKey").String("publicKeyPem") {
		t.Fatal("actor/key changed on promotion")
	}
	assertAccess(old, 404)
	assertAccess(local, 404)
	assertAccess(id, 200)
	for _, name := range []string{original, "morgan"} {
		code, raw, _ := s.get(t, "/.well-known/webfinger?resource=acct:"+name+"@"+siteHost(), "application/jrd+json")
		if code != 200 || !strings.Contains(string(raw), actorID(a.ID)) || !strings.Contains(string(raw), "acct:morgan@") {
			t.Fatalf("alias %s %d %s", name, code, raw)
		}
	}
	if code, _, _ := s.page(t, "POST", "/account/profile", "author-session", url.Values{"nickname": {"Ada"}, "username": {original}}); code != 409 {
		t.Errorf("old handle reassigned %d", code)
	}
	other := model.Account{Nickname: "Other", Email: "other@example.test", Role: model.RoleEditor}
	if err := s.db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", "/admin/users/"+other.ID+"/profile", "author-session", url.Values{"nickname": {"Ada"}, "email": {other.Email}, "username": {original}}); code != 409 {
		t.Errorf("old handle claimed in admin %d", code)
	}
}

func verifyReader(t *testing.T, s *followingTestSite) {
	t.Helper()
	if err := s.db.Model(&s.reader).Update("email_verified_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.EmailAction{AccountID: s.reader.ID, TokenHash: secretHash("reader-verification"), Email: s.reader.Email, Purpose: "verify_email", ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := verifyAccountEmail(t.Context(), "reader-verification"); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresReaderRemotePoll(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	verifyReader(t, s)
	f := newFollowableServer(t)
	const session = "reader-session"
	question := func(name string, public bool) string {
		q := f.note("bob", name, "Pick one", public)
		q["type"] = "Question"
		q["oneOf"] = []any{map[string]any{"type": "Note", "name": "Tea"}, map[string]any{"type": "Note", "name": "Coffee"}}
		return q["id"].(string)
	}
	open := func(link string, want int) string {
		t.Helper()
		code, _, path := s.page(t, "POST", "/account/poll", session, url.Values{"url": {link}})
		if code != want {
			t.Fatalf("open %s %d want %d", link, code, want)
		}
		return path
	}
	open(question("private", false), 404)
	link := question("public", true)
	path := open(link, 303)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", link).Error; err != nil || path != "/account?poll="+p.ID+"#reader-poll" {
		t.Fatalf("poll link %q %v", path, err)
	}
	view := func(voted bool) {
		t.Helper()
		code, body, _ := s.page(t, "GET", strings.Split(path, "#")[0], session, nil)
		if code != 200 || !strings.Contains(body, "Coffee") || !strings.Contains(body, "Pick one") || strings.Contains(body, `name="choice"`) == voted {
			t.Fatalf("preview voted=%t status=%d", voted, code)
		}
	}
	view(false)
	if _, err := remotePostFor(s.db, &s.reader, p.ID); !isMissingLibraryPost(err) {
		t.Fatalf("library grant: %v", err)
	}
	if code, body, _ := s.page(t, "GET", "/following/posts/"+p.ID, session, nil); code != 200 || !strings.Contains(body, "following-authors-only") || strings.Contains(body, "Pick one") {
		t.Error("poll link granted timeline access")
	}
	form := url.Values{"action": {"vote"}, "id": {p.ID}, "choice": {"Tea"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 404 {
		t.Errorf("shared grant %d", code)
	}
	if code, _, dst := s.page(t, "POST", libraryPath, session, form); code != 303 || dst != path {
		t.Fatalf("vote %d %s", code, dst)
	}
	if code, _, _ := s.page(t, "POST", libraryPath, session, form); code != 409 {
		t.Errorf("duplicate %d", code)
	}
	view(true)
	deliverDueActivities()
	sent := f.received("Create")
	if len(sent) != 1 || sent[0].IsPublic() || sent[0].String("actor") != actorID(s.reader.ID) || sent[0].Embedded("object").String("name") != "Tea" || sent[0].Embedded("object").String("inReplyTo") != link {
		t.Fatalf("reader vote %+v", sent)
	}
	if err := s.db.Model(&p).Update("visibility", "direct").Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", libraryPath, session, form); code != 404 {
		t.Errorf("revoked grant %d", code)
	}
	// Losing public access after admission also revokes a queued vote.
	changedLink := question("changed", true)
	open(changedLink, 303)
	var changed model.RemotePost
	if err := s.db.Take(&changed, "object_id=?", changedLink).Error; err != nil {
		t.Fatal(err)
	}
	form.Set("id", changed.ID)
	if code, _, _ := s.page(t, "POST", libraryPath, session, form); code != 303 {
		t.Fatalf("queue vote %d", code)
	}
	if err := s.db.Model(&changed).Update("visibility", "direct").Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	var left int64
	if err := s.db.Model(&model.FediverseDelivery{}).Where("account_id=? AND activity='Vote'", s.reader.ID).Count(&left).Error; err != nil || left != 0 || len(f.received("Create")) != 1 {
		t.Fatalf("private vote still pending or sent: %d %v", left, err)
	}
	solitudes.System.Config().Federation.ActivityPubDisabled = true
	open(link, 403)
	if code, _, _ := s.page(t, "POST", libraryPath, session, form); code != 403 {
		t.Errorf("disabled vote %d", code)
	}
}

func TestPostgresReaderRegistrationAndRoleChanges(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	now := time.Now()
	existing := "prior_name"
	named := model.Account{Email: "named@example.test", Nickname: "Named", Username: &existing, EmailVerifiedAt: &now}
	pending := model.Account{Email: "pending@example.test", Nickname: "Pending"}
	for _, a := range []*model.Account{&named, &pending} {
		if err := s.db.Create(a).Error; err != nil {
			t.Fatal(err)
		}
	}
	old := model.Comment{Nickname: "Morgan", Content: "Historical", ArticleID: &s.post.ID, AccountID: &s.reader.ID}
	if err := s.db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	load := func(id string) model.Account {
		t.Helper()
		var a model.Account
		if err := s.db.Take(&a, "id=?", id).Error; err != nil {
			t.Fatal(err)
		}
		return a
	}
	if err := model.InitializeReaderIdentities(s.db, s.reader.ID, named.ID, pending.ID); err != nil {
		t.Fatal(err)
	}
	first := load(s.reader.ID)
	if !isReaderActor(&first) || isFederated(&first) || !strings.HasPrefix(derefOrEmpty(first.Username), "reader_") {
		t.Fatal("existing verified account did not get a restricted identity")
	}
	if a := load(named.ID); !isReaderActor(&a) || derefOrEmpty(a.Username) != existing {
		t.Fatal("changed existing handle")
	}
	if a := load(pending.ID); hasActorIdentity(&a) || a.Username != nil {
		t.Fatal("provisioned unverified user")
	}
	if code, _, _ := s.get(t, "/ap/comments/"+old.ID, activitypub.ContentType); code != 404 {
		t.Fatalf("published historical comment %d", code)
	}
	code, id := postComment(t, s, "New public comment")
	if code != 200 || id == "" {
		t.Fatalf("new %d", code)
	}
	if err := model.InitializeReaderIdentities(s.db, s.reader.ID, named.ID, pending.ID); err != nil {
		t.Fatal(err)
	}
	if a := load(first.ID); derefOrEmpty(a.Username) != *first.Username {
		t.Fatal("handle changed on repeated provisioning")
	}
	if code, _, _ := s.get(t, "/ap/comments/"+id, activitypub.ContentType); code != 200 {
		t.Fatalf("new comment after repeated provisioning %d", code)
	}
	for _, name := range []string{"", "mailbox@example.test"} {
		email := "mailbox@example.test"
		if name == "" {
			email = "missing@example.test"
		}
		a, err := findOrLinkExternalIdentity(&model.OAuthAttempt{Provider: "google"}, upstreamIdentity{Email: email, Name: name, Subject: email, Verified: true}, nil)
		if err != nil || a.Nickname == "" || a.Nickname != derefOrEmpty(a.Username) {
			t.Errorf("OAuth used a login address as public display name: %v", err)
		}
	}
	identity := upstreamIdentity{Email: "external@example.test", Subject: "external", Name: "Morgan", Verified: true}
	ext, err := findOrLinkExternalIdentity(&model.OAuthAttempt{Provider: "github"}, identity, nil)
	if err != nil || !isReaderActor(ext) || derefOrEmpty(ext.Username) == *first.Username || strings.Contains(*ext.Username, "external") {
		t.Fatalf("oauth identity %v", err)
	}
	again, err := findOrLinkExternalIdentity(&model.OAuthAttempt{Provider: "github"}, identity, nil)
	if err != nil || again.ID != ext.ID || derefOrEmpty(again.Username) != *ext.Username {
		t.Fatalf("oauth identity changed %v", err)
	}
	if code, _, _ := s.page(t, "POST", "/admin/users/"+s.reader.ID+"/role", "author-session", url.Values{"role": {"editor"}}); code != 303 {
		t.Fatalf("promotion %d", code)
	}
	if code, _, _ := s.get(t, "/ap/comments/"+old.ID, activitypub.ContentType); code != 404 {
		t.Fatalf("historical comment after promotion %d", code)
	}
}

// Demotion must take effect in the role transaction itself.
func TestPostgresReaderIdentityAfterRoleChange(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	now := time.Now()
	chosen := "existing_editor"
	for email, handle := range map[string]*string{"unnamed@example.test": nil, "named@example.test": &chosen} {
		editor := model.Account{Role: model.RoleEditor, Email: email, Nickname: "Editor", Username: handle, EmailVerifiedAt: &now}
		if err := s.db.Create(&editor).Error; err != nil {
			t.Fatal(err)
		}
		if code, _, _ := s.page(t, "POST", "/admin/users/"+editor.ID+"/role", "author-session", url.Values{"role": {"user"}}); code != 303 {
			t.Fatalf("demotion %d", code)
		}
		var reader model.Account
		if err := s.db.Take(&reader, "id=?", editor.ID).Error; err != nil {
			t.Fatal(err)
		}
		if !isReaderActor(&reader) || isFederated(&reader) || (handle != nil && derefOrEmpty(reader.Username) != chosen) {
			t.Errorf("demoted editor %s missing restricted reader identity, got %q", editor.Nickname, derefOrEmpty(reader.Username))
		}
	}
}

func TestPostgresReaderDeliveryAudience(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	verifyReader(t, s)
	f := newFollowableServer(t)
	follower := model.FediverseFollower{AccountID: s.author.ID, ActorID: f.actor("bob"), Inbox: f.actor("bob") + "/inbox", FollowID: "first"}
	if err := s.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	post := func(content string) model.Comment {
		t.Helper()
		code, id := postComment(t, s, content)
		if code != 200 || id == "" {
			t.Fatalf("post %d", code)
		}
		var cm model.Comment
		if err := s.db.Take(&cm, "id=?", id).Error; err != nil || cm.LocalOnly || !cm.ReaderReply {
			t.Fatalf("missing reply %v", err)
		}
		return cm
	}
	post("Before unfollow")
	if err := s.db.Delete(&follower).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if len(f.received("Create")) != 0 {
		t.Fatal("ended follow received a queued reply")
	}
	follower.FollowID = "second"
	if err := s.db.Create(&follower).Error; err != nil {
		t.Fatal(err)
	}
	cm := post("After follow")
	deliverDueActivities()
	if len(f.received("Create")) != 1 {
		t.Fatal("missing public reply")
	}
	note := f.note("bob", "answer", "Thanks!", true)
	note["inReplyTo"] = commentObjectID(cm.ID)
	note["cc"] = []string{actorID(s.reader.ID)}
	activity := map[string]any{"id": f.actor("bob") + "#answer", "type": "Create", "actor": f.actor("bob"), "to": note["to"], "object": note}
	if code, raw := s.do(t, f.signed(t, "bob", "/ap/users/"+s.reader.ID+"/inbox", activity)); code != 202 {
		t.Fatalf("inbox %d %s", code, raw)
	}
	var answer model.Comment
	if err := s.db.Take(&answer, "remote_id=?", note["id"]).Error; err != nil || derefOrEmpty(answer.ReplyTo) != cm.ID || derefOrEmpty(answer.ArticleID) != s.post.ID {
		t.Fatalf("wrong parent: %v", err)
	}
	if err := deleteCommentAndWithdraw(cm, nil); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	withdrawn := f.received("Delete")
	if len(withdrawn) != 1 || withdrawn[0].String("actor") != actorID(s.reader.ID) || activitypub.ID(withdrawn[0]["object"]) != commentObjectID(cm.ID) {
		t.Fatalf("withdrawal %v", withdrawn)
	}
}

func TestPostgresReaderFederationBoundaries(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	verifyReader(t, s)
	if err := s.db.Model(&s.post).Update("visibility", model.VisibilityMembers).Error; err != nil {
		t.Fatal(err)
	}
	code, id := postComment(t, s, "Members only")
	if code != 200 || id == "" {
		t.Fatalf("members comment %d", code)
	}
	if err := s.db.Model(&s.post).Update("visibility", model.VisibilityPublic).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.get(t, "/ap/comments/"+id, activitypub.ContentType); code != 404 {
		t.Fatalf("members reply exposed %d", code)
	}
	if err := s.db.Create(&model.OutgoingCharge{AccountID: s.reader.ID, Units: outgoingPerHour, CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if code, id := postComment(t, s, "Throttled"); code != 429 || id != "" {
		t.Fatalf("quota %d %s", code, id)
	}
	var count int64
	if err := s.db.Model(&model.Comment{}).Where("account_id=?", s.reader.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("quota saved comment: %d %v", count, err)
	}
	if code, _, _ := s.get(t, "/ap/users/"+s.reader.ID, activitypub.ContentType); code != 200 {
		t.Fatal(code)
	}
	if err := s.db.Model(&s.reader).Update("disabled_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	syncFederationState(s.reader.ID)
	if code, doc, _ := s.get(t, "/ap/users/"+s.reader.ID, activitypub.ContentType); code != 200 || !strings.Contains(string(doc), `"suspended":true`) {
		t.Errorf("disabled actor %d", code)
	}
	if err := s.db.Model(&s.reader).Update("disabled_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	syncFederationState(s.reader.ID)
	if code, doc, _ := s.get(t, "/ap/users/"+s.reader.ID, activitypub.ContentType); code != 200 || strings.Contains(string(doc), `"suspended":true`) {
		t.Errorf("resumed actor %d", code)
	}
}

// Simulate a multi-select submission whose second private Note cannot
// enter the queue. Neither the first Note nor the reservation may survive.
func TestPostgresReaderBallotAtomicity(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	verifyReader(t, s)
	f := newFollowableServer(t)
	q := f.note("bob", "drinks", "Choose drinks", true)
	q["type"] = "Question"
	q["anyOf"] = []any{map[string]any{"type": "Note", "name": "Tea"}, map[string]any{"type": "Note", "name": "Coffee"}}
	link := q["id"].(string)
	for range 2 {
		if code, _, _ := s.page(t, "POST", "/account/poll", "reader-session", url.Values{"url": {link}}); code != 303 {
			t.Fatalf("preview %d", code)
		}
	}
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", link).Error; err != nil {
		t.Fatal(err)
	}
	check := func(ballots, queued, units int64) {
		t.Helper()
		for _, tc := range []struct {
			table any
			want  int64
		}{
			{&model.ReaderPollAccess{}, 1}, {&model.RemotePostRecipient{}, 0}, {&model.RemoteBallot{}, ballots}, {&model.FediverseDelivery{}, queued},
		} {
			var n int64
			if err := s.db.Model(tc.table).Where("account_id=?", s.reader.ID).Count(&n).Error; err != nil || n != tc.want {
				t.Fatalf("%T: got %d, want %d: %v", tc.table, n, tc.want, err)
			}
		}
		var charged int64
		if err := s.db.Model(&model.OutgoingCharge{}).Where("account_id=?", s.reader.ID).Select("coalesce(sum(units),0)").Scan(&charged).Error; err != nil || charged != units {
			t.Fatalf("charged %d want %d: %v", charged, units, err)
		}
	}
	submit := func(want int, choices ...string) {
		t.Helper()
		code, body, location := s.page(t, "POST", libraryPath, "reader-session", url.Values{"action": {"vote"}, "id": {p.ID}, "choice": choices})
		if code != want || code == 303 && location != readerPollPath(p.ID) || strings.Contains(body, "reject_coffee") {
			t.Fatalf("vote %v got %d %s want %d: %.100s", choices, code, location, want, body)
		}
	}
	submit(400)
	submit(409, "Tea", "Tea")
	submit(409, "Tea", "Soda")
	check(0, 0, 0)
	charge := model.OutgoingCharge{AccountID: s.reader.ID, Units: outgoingPerHour - 1, CreatedAt: time.Now()}
	if err := s.db.Create(&charge).Error; err != nil {
		t.Fatal(err)
	}
	submit(429, "Tea", "Coffee")
	check(0, 0, outgoingPerHour-1)
	if err := s.db.Delete(&charge).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec(`ALTER TABLE fediverse_deliveries ADD CONSTRAINT reject_coffee CHECK (activity <> 'Vote' OR payload::jsonb->'object'->>'name' <> 'Coffee')`).Error; err != nil {
		t.Fatal(err)
	}
	submit(500, "Tea", "Coffee")
	check(0, 0, 0)
	if err := s.db.Exec("ALTER TABLE fediverse_deliveries DROP CONSTRAINT reject_coffee").Error; err != nil {
		t.Fatal(err)
	}
	// An Update can remove an option after discovery but before the grant
	// and choices are checked under lock. Use another actual connection.
	changeBeforeLocking(t, s.db, "remote_posts", func(db *gorm.DB) {
		updated, changed := updatedPoll(p.Poll, activitypub.Object{"anyOf": []any{
			map[string]any{"type": "Note", "name": "Tea"}, map[string]any{"type": "Note", "name": "Milk"},
		}})
		if !changed {
			t.Fatal("expected changed poll options")
		}
		if q := db.Model(&p).Update("poll", updated); q.Error != nil || q.RowsAffected != 1 {
			t.Fatalf("update poll options: rows=%d error=%v", q.RowsAffected, q.Error)
		}
	})
	submit(409, "Tea", "Coffee")
	check(0, 0, 0)
	submit(303, "Tea", "Milk")
	submit(409, "Milk")
	check(1, 2, 2)
	deliverDueActivities()
	check(1, 0, 2)
	votes := f.received("Create")
	names := map[string]bool{}
	for _, v := range votes {
		note := v.Embedded("object")
		if v.IsPublic() || note.IsPublic() || note.String("inReplyTo") != link || v.String("actor") != actorID(s.reader.ID) {
			t.Fatalf("wrong vote %+v", v)
		}
		names[note.String("name")] = true
	}
	if len(votes) != 2 || !names["Tea"] || !names["Milk"] {
		t.Fatalf("received %+v", votes)
	}
}
