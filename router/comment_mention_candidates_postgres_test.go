//go:build postgres_test

package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

type commentCandidateSite struct{ *followingTestSite }

func newCommentCandidateSite(t *testing.T) *commentCandidateSite {
	t.Helper()
	s := &commentCandidateSite{newFollowingTestSite(t, "indie")}
	s.pages.Get("/api/comment/mentions", commentMentionCandidates)
	s.pages.Post("/api/comment/mentions/resolve", commentMentionCandidates)
	return s
}

func (s *commentCandidateSite) create(t *testing.T, row any) {
	t.Helper()
	if err := s.db.Create(row).Error; err != nil {
		t.Fatal(err)
	}
}

func (s *commentCandidateSite) member(t *testing.T, user, nickname string) model.Account {
	t.Helper()
	now := time.Now()
	a := model.Account{Email: user + "@example.test", Nickname: nickname, Username: &user, EmailVerifiedAt: &now}
	s.create(t, &a)
	return a
}

func (s *commentCandidateSite) actor(t *testing.T, user, host string) model.RemoteActor {
	t.Helper()
	id := "https://" + host + "/users/" + user
	a := model.RemoteActor{ID: id, PreferredUsername: user, Name: "Remote " + user, Inbox: id + "/inbox", FetchedAt: time.Now()}
	s.create(t, &a)
	return a
}

func (s *commentCandidateSite) request(path, body, token, origin, media string) *httptest.ResponseRecorder {
	method := http.MethodGet
	if path == "/resolve" {
		method = http.MethodPost
	}
	req := httptest.NewRequest(method, "https://example.test/api/comment/mentions"+path, strings.NewReader(body))
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", media)
	if token != "" {
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
	}
	w := httptest.NewRecorder()
	s.pages.ServeHTTP(w, req)
	return w
}

func checkCommentCandidates(t *testing.T, w *httptest.ResponseRecorder, remote bool, handles ...string) []commentMentionCandidate {
	t.Helper()
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("candidate response: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	var result commentMentionResults
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Candidates == nil || result.Remote != remote || !strings.Contains(w.Body.String(), `"remote":`) {
		t.Fatalf("want remote=%t and an array, got %s (%v)", remote, w.Body.String(), err)
	}
	var got []string
	for _, c := range result.Candidates {
		if c.Name == "" || c.Avatar == "" || !slices.Contains([]string{"", "author", "participant", "following"}, c.Role) {
			t.Errorf("missing or invalid fields: %+v", c)
		}
		if strings.Count(c.Handle, "@") == 2 && !strings.HasPrefix(c.Avatar, "/r/img") && c.Avatar != "/logo.png" {
			t.Errorf("remote avatar exposed directly: %+v", c)
		}
		got = append(got, c.Handle)
	}
	if !slices.Equal(got, handles) {
		t.Fatalf("got %q, want %q", got, handles)
	}
	return result.Candidates
}

func (s *commentCandidateSite) search(t *testing.T, query, reply string, remote bool, handles ...string) []commentMentionCandidate {
	t.Helper()
	path := "?" + url.Values{"slug": {s.post.Slug}, "q": {query}, "reply_to": {reply}}.Encode()
	return checkCommentCandidates(t, s.request(path, "", "reader-session", "", ""), remote, handles...)
}

func (s *commentCandidateSite) resolve(handle string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"slug": s.post.Slug, "handle": handle})
	return s.request("/resolve", string(body), "reader-session", "https://example.test", "application/json; charset=utf-8")
}

func TestPostgresCommentCandidatesPermissions(t *testing.T) {
	s := newCommentCandidateSite(t)
	createWebmentionArticle(t, s.db, "closed", model.VisibilityPublic, true)
	createWebmentionArticle(t, s.db, "hidden", model.VisibilityPrivate, true)
	for _, tc := range []struct {
		path, token string
		status      int
	}{
		{"?slug=hello-fediverse", "", 401},
		{"?slug=hello-fediverse", "expired", 401},
		{"?slug=hidden", "reader-session", 404},
		{"?slug=missing", "reader-session", 404},
		{"?slug=closed", "reader-session", 403},
		{"?slug=", "reader-session", 400},
		{"?slug=hello-fediverse&q=%00", "reader-session", 400},
		{"?slug=hello-fediverse&q=%ff", "reader-session", 400},
		{"?slug=hello-fediverse&q=" + strings.Repeat("a", maxCommentMentionLength+1), "reader-session", 400},
	} {
		if w := s.request(tc.path, "", tc.token, "", ""); w.Code != tc.status || strings.Contains(w.Body.String(), "@ada") {
			t.Errorf("%s, session %q: %d %s, want %d", tc.path, tc.token, w.Code, w.Body.String(), tc.status)
		}
	}
	for _, tc := range []struct {
		token, origin, media, body string
		status                     int
	}{
		{"", "https://example.test", "application/json", `{}`, 401},
		{"reader-session", "https://other.test", "application/json", `{}`, 403},
		{"reader-session", "https://example.test", "text/plain", `{}`, 400},
		{"reader-session", "https://example.test", "application/json", `{`, 400},
		{"reader-session", "https://example.test", "application/json", `{"slug":"hidden"}`, 404},
		{"reader-session", "https://example.test", "application/json", `{"slug":"closed"}`, 403},
	} {
		if w := s.request("/resolve", tc.body, tc.token, tc.origin, tc.media); w.Code != tc.status {
			t.Errorf("POST %+v: %d %s", tc, w.Code, w.Body.String())
		}
	}
	candidates := s.search(t, "", "", true, "@ada")
	if c := candidates[0]; c.Role != "author" || c.Name != s.author.Nickname || c.Avatar != avatarPNG(s.author.ID) {
		t.Fatalf("author mismatch: %+v", c)
	}
	s.search(t, "morgan", "", true)
	if err := s.db.Model(&s.reader).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	s.search(t, "", "", false, "@ada")
	if w := s.resolve("@someone@social.test"); w.Code != 403 {
		t.Fatalf("local-only lookup: %d %s", w.Code, w.Body.String())
	}
	if err := s.db.Model(&s.reader).Update("reader_identity", true).Error; err != nil {
		t.Fatal(err)
	}
	s.search(t, "", "", true, "@ada")
	if err := s.db.Model(&s.post).Update("visibility", model.VisibilityMembers).Error; err != nil {
		t.Fatal(err)
	}
	s.search(t, "", "", false, "@ada")
	if err := s.db.Model(&s.reader).Update("disabled_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	if w := s.request("?slug="+s.post.Slug, "", "reader-session", "", ""); w.Code != 401 {
		t.Fatalf("disabled session: %d", w.Code)
	}
}

func TestPostgresCommentCandidatesCancellation(t *testing.T) {
	s := newCommentCandidateSite(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Interrupt exactly the candidate query, after the article check. The same
	// database error must still propagate when the client has not disconnected.
	interrupted := 0
	err := s.db.Callback().Row().Before("gorm:row").Register("test:cancel_comment_candidates", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "discussion_articles") {
			interrupted++
			cancel()
			tx.AddError(context.Canceled)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Callback().Row().Remove("test:cancel_comment_candidates") })
	for i, tc := range []struct {
		ctx  context.Context
		want error
	}{{ctx, nil}, {t.Context(), context.Canceled}} {
		r := httptest.NewRequestWithContext(tc.ctx, http.MethodGet, "/api/comment/mentions?slug="+s.post.Slug, nil)
		requestValue(r, solitudes.CtxAccount, &s.reader)
		w := httptest.NewRecorder()
		err := commentMentionCandidates(w, r)
		if interrupted != i+1 || w.Body.Len() != 0 || w.Header().Get("Content-Type") != "" {
			t.Fatalf("query %d: interrupted %d times, response %s", i, interrupted, w.Body.String())
		}
		if err != tc.want {
			t.Fatalf("request error %v: handler returned %v, want %v", tc.ctx.Err(), err, tc.want)
		}
	}
}

func TestPostgresCommentCandidatesRanking(t *testing.T) {
	s := newCommentCandidateSite(t)
	now := time.Now().UTC().Truncate(time.Second)
	older := s.member(t, "alice", "爱丽丝")
	newer := s.member(t, "alina", "新参与者")
	other := s.member(t, "ally", "其他作者")
	remote := s.actor(t, "alex", "social.test")
	followed := s.actor(t, "alfred", "else.test")
	s.create(t, &model.FollowedSource{Kind: model.FollowKindFediverse, AccountID: s.reader.ID, Target: followed.ID, State: model.FollowStateActive})
	// A newer follow must not bump an older participant over a newer reply.
	s.create(t, &model.FollowedSource{Kind: model.FollowKindFediverse, AccountID: s.reader.ID, Target: remote.ID, State: model.FollowStateActive, CreatedAt: now})
	first := model.Comment{ArticleID: &s.post.ID, AccountID: &older.ID, CreatedAt: now.Add(-time.Minute)}
	s.create(t, &first)
	s.create(t, &model.Comment{ArticleID: &s.post.ID, AccountID: &older.ID, CreatedAt: now.Add(-time.Hour)})
	s.create(t, &model.Comment{ArticleID: &s.post.ID, AccountID: &newer.ID, CreatedAt: now.Add(-time.Second), ReplyTo: &first.ID})
	reply := model.Comment{ArticleID: &s.post.ID, Source: "activitypub", RemoteAuthorURL: remote.ID, CreatedAt: now.Add(-2 * time.Second), ReplyTo: &first.ID}
	s.create(t, &reply)
	article := model.Article{Slug: "other", AuthorID: &other.ID, Version: 1, Visibility: model.VisibilityPublic}
	s.create(t, &article)
	foreign := model.Comment{ArticleID: &article.ID, AccountID: &s.reader.ID, CreatedAt: now}
	s.create(t, &foreign)
	s.member(t, "al", "Name")
	s.member(t, "taylor", "AL")
	s.member(t, "james", "Albert")
	s.member(t, "robin", "Daniel Alvarez")
	s.member(t, "dev_", "Literal %")
	s.member(t, "devx", "Developer")
	for _, id := range []string{"", "bad", foreign.ID} {
		got := s.search(t, "@", id, true, "@ada", "@alina", "@alex@social.test", "@alice", "@ally", "@alfred@else.test")
		for i, role := range []string{"author", "participant", "participant", "participant", "", "following"} {
			if got[i].Role != role {
				t.Errorf("wrong role %+v, want %s", got[i], role)
			}
		}
	}
	s.search(t, "", first.ID, true, "@alice", "@ada", "@alina", "@alex@social.test", "@ally", "@alfred@else.test")
	s.search(t, "", reply.ID, true, "@alex@social.test", "@ada", "@alina", "@alice", "@ally", "@alfred@else.test")
	s.search(t, " @AL ", first.ID, true, "@al", "@taylor", "@alice", "@alina", "@alex@social.test", "@ally", "@alfred@else.test", "@james")
	s.search(t, "Alv", "", true, "@robin")
	s.search(t, "丽", "", true, "@alice")
	s.search(t, "SOC", "", true, "@alex@social.test")
	s.search(t, "@Al@Soc", "", true, "@alex@social.test")
	s.search(t, "Al@", "", true, "@alex@social.test", "@alfred@else.test")
	s.search(t, "alex@social.test", "", true, "@alex@social.test")
	s.search(t, "alex@else", "", true)
	s.search(t, "dev_", "", true, "@dev_")
	s.search(t, "%", "", true, "@dev_")
	s.search(t, `\`, "", true)
	s.search(t, "' OR TRUE --", "", true)
	for i := range 10 {
		s.member(t, fmt.Sprintf("equal%d", i), "Same name")
	}
	s.search(t, "same name", "", true, "@equal0", "@equal1", "@equal2", "@equal3", "@equal4", "@equal5", "@equal6", "@equal7")
}

func TestPostgresCommentCandidatesVisibility(t *testing.T) {
	s := newCommentCandidateSite(t)
	now := time.Now()
	viewerID := actorID(s.reader.ID)
	for user, account := range map[string]model.Account{
		"deniedhidden":     {DirectoryHidden: true, EmailVerifiedAt: &now},
		"denieddisabled":   {DisabledAt: &now, EmailVerifiedAt: &now},
		"deniedunverified": {},
		"deniedbyreader":   {BlockedActors: []string{viewerID}, EmailVerifiedAt: &now},
	} {
		account.Username, account.Email = &user, user+"@example.test"
		s.create(t, &account)
		s.create(t, &model.Comment{ArticleID: &s.post.ID, AccountID: &account.ID})
	}
	anonymous := model.Account{Nickname: "deniedanonymous", Email: "anonymous@example.test", EmailVerifiedAt: &now}
	s.create(t, &anonymous)
	s.create(t, &model.Comment{ArticleID: &s.post.ID, AccountID: &anonymous.ID})
	s.create(t, &model.Comment{ArticleID: &s.post.ID, Nickname: "deniedguest"})
	blocked := s.member(t, "deniedblocked", "Blocked member")
	muted := s.member(t, "deniedmuted", "Muted member")
	authorBlocked := s.member(t, "deniedbyauthor", "Author blocked member")
	s.member(t, "denied-invalid", "Invalid local handle")
	s.reader.BlockedActors = []string{actorID(blocked.ID)}
	s.reader.MutedActors = []string{actorID(muted.ID)}
	s.author.BlockedActors = []string{actorID(authorBlocked.ID)}
	spam := model.Comment{ArticleID: &s.post.ID, IsSpam: true, Source: "activitypub", RemoteAuthorURL: s.actor(t, "deniedspam", "social.test").ID}
	s.create(t, &spam)
	for name, comment := range map[string]model.Comment{
		"child":    {ReplyTo: &spam.ID},
		"private":  {Private: true},
		"held":     {HeldWhileClosed: true},
		"direct":   {DirectTo: viewerID},
		"personal": {PrivateTo: viewerID},
	} {
		comment.ArticleID, comment.Source, comment.RemoteAuthorURL = &s.post.ID, "activitypub", s.actor(t, "denied"+name, "social.test").ID
		s.create(t, &comment)
	}
	other := createWebmentionArticle(t, s.db, "private-discussion", model.VisibilityPrivate, false)
	hidden := model.Comment{ArticleID: &other.ID, Source: "activitypub", RemoteAuthorURL: s.actor(t, "deniedelsewhere", "social.test").ID}
	s.create(t, &hidden)
	s.create(t, &model.Comment{ArticleID: &other.ID, AccountID: &s.reader.ID, ReplyTo: &hidden.ID})
	s.create(t, &model.Comment{ArticleID: &s.post.ID, ReplyTo: &hidden.ID, Source: "activitypub", RemoteAuthorURL: s.actor(t, "deniedforeignparent", "social.test").ID})
	for _, name := range []string{"viewerblock", "authorblock", "mute", "siteblock", "domainblock", "inbox", "malformed"} {
		actor := s.actor(t, "denied"+name, name+".social.test")
		switch name {
		case "viewerblock":
			s.reader.BlockedActors = append(s.reader.BlockedActors, actor.ID)
		case "authorblock":
			s.author.BlockedActors = append(s.author.BlockedActors, actor.ID)
		case "mute":
			s.reader.MutedActors = append(s.reader.MutedActors, actor.ID)
		case "siteblock":
			s.create(t, &model.FediverseBlock{Kind: model.FediverseBlockActor, Target: actor.ID})
		case "domainblock":
			s.create(t, &model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "domainblock.social.test"})
		case "inbox":
			if err := s.db.Model(&actor).Update("inbox", "https://unrelated.test/inbox").Error; err != nil {
				t.Fatal(err)
			}
		case "malformed":
			if err := s.db.Model(&actor).Update("preferred_username", "denied@invalid").Error; err != nil {
				t.Fatal(err)
			}
		}
		s.create(t, &model.Comment{ArticleID: &s.post.ID, Source: "activitypub", RemoteAuthorURL: actor.ID})
	}
	if err := s.db.Model(&s.reader).Select("blocked_actors", "muted_actors").Updates(&s.reader).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.author).Update("blocked_actors", s.author.BlockedActors).Error; err != nil {
		t.Fatal(err)
	}
	s.search(t, "denied", spam.ID, true)
	s.search(t, "", hidden.ID, true, "@ada")
	// Do not apply the limit before filtering, even with many blocked hits.
	visible := s.actor(t, "deniedvisible", "allowed.test")
	s.create(t, &model.Comment{ArticleID: &s.post.ID, Source: "activitypub", RemoteAuthorURL: visible.ID, CreatedAt: now.Add(-time.Hour)})
	s.search(t, "denied", "", true, "@deniedvisible@allowed.test")
	solitudes.System.Config().Federation.ActivityPubDisabled = true
	s.search(t, "", "", false, "@ada")
	s.search(t, "deniedvisible@allowed.test", "", false)
}

func TestPostgresCommentCandidatesAuthorizedContacts(t *testing.T) {
	s := newCommentCandidateSite(t)
	const host = "contacts.test"
	s.actor(t, "cached", host)
	for _, test := range []struct{ user, account, state string }{
		{"following", s.reader.ID, model.FollowStateActive},
		{"pending", s.reader.ID, model.FollowStatePending},
		{"refused", s.reader.ID, model.FollowStateRefused},
		{"elsewhere", s.author.ID, model.FollowStateActive},
	} {
		a := s.actor(t, test.user, host)
		s.create(t, &model.FollowedSource{Kind: model.FollowKindFediverse, AccountID: test.account, Target: a.ID, State: test.state})
	}
	for _, user := range []string{"follower", "waiting", "otherfollower"} {
		a := s.actor(t, user, host)
		f := model.FediverseFollower{AccountID: s.reader.ID, ActorID: a.ID, Inbox: a.Inbox, Pending: user == "waiting", CreatedAt: time.Now().Add(-time.Hour)}
		if user == "otherfollower" {
			f.AccountID = s.author.ID
		}
		s.create(t, &f)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, user := range []string{"direct", "public", "someoneelse", "spam", "revoked", "deleted", "unrelated"} {
		a := s.actor(t, user, host)
		p := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: a.ID, ObjectID: a.ID + "/note", Visibility: model.AudienceDirect}
		r := model.RemotePostRecipient{AccountID: s.reader.ID, Mentioned: true, ReceivedAt: now}
		switch user {
		case "public":
			p.Visibility, r.PublicMention, r.Mentioned, r.ReceivedAt = model.AudienceUnlisted, true, false, now.Add(-time.Minute)
		case "someoneelse":
			r.AccountID = s.author.ID
		case "spam":
			r.HeldAsSpam = true
		case "revoked":
			r.PublicMention = true
		case "deleted":
			p.DeletedAt = &now
		case "unrelated":
			r.Mentioned = false
		}
		s.create(t, &p)
		r.PostID = p.ID
		s.create(t, &r)
	}
	s.search(t, "contacts", "", true, "@direct@contacts.test", "@public@contacts.test", "@following@contacts.test", "@follower@contacts.test")
	s.search(t, "cached@contacts.test", "", true)
	s.search(t, "someoneelse@contacts.test", "", true)
	if err := s.db.Model(&s.reader).Updates(map[string]any{"role": model.RoleUser, "reader_identity": true}).Error; err != nil {
		t.Fatal(err)
	}
	// A reader identity allows public replies, not access to an author's inbox.
	s.search(t, "contacts", "", true)
}

func TestPostgresCommentCandidatesKnownDiscussions(t *testing.T) {
	s := newCommentCandidateSite(t)
	other := createWebmentionArticle(t, s.db, "public-discussion", model.VisibilityPublic, false)
	private := createWebmentionArticle(t, s.db, "former-public", model.VisibilityPrivate, false)
	local := s.member(t, "alex", "Alex Local")
	s.member(t, "oldname", "Different account")
	s.member(t, "dev", "Dev Local")
	remote := s.actor(t, "dev", "social.test")
	unrelated := s.actor(t, "alex", "elsewhere.test")
	followed := s.actor(t, "another", "elsewhere.test")
	s.create(t, &model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFediverse, Target: followed.ID, State: model.FollowStateActive})
	otherReply := model.Comment{ArticleID: &other.ID, Source: "activitypub", RemoteAuthorURL: unrelated.ID}
	s.create(t, &otherReply)
	// The identity pinned at send time survives a local username change.
	now := time.Now().UTC().Truncate(time.Second)
	s.create(t, &model.Comment{ArticleID: &other.ID, AccountID: &s.reader.ID, CreatedAt: now.Add(-time.Hour), MentionTargets: map[string]string{"@oldname": local.ID}})
	s.create(t, &model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, CreatedAt: now, MentionTargets: map[string]string{"@dev@social.test": remote.ID}})
	for name, c := range map[string]model.Comment{
		"stranger": {AccountID: &s.author.ID, ArticleID: &s.post.ID},
		"hidden":   {AccountID: &s.reader.ID, ArticleID: &private.ID},
		"private":  {AccountID: &s.reader.ID, ArticleID: &s.post.ID, Private: true},
		"held":     {AccountID: &s.reader.ID, ArticleID: &other.ID, HeldWhileClosed: true},
		"spam":     {AccountID: &s.reader.ID, ArticleID: &other.ID, IsSpam: true},
	} {
		a := s.actor(t, name, "secret.test")
		c.MentionTargets = map[string]string{remoteHandle(&a): a.ID}
		s.create(t, &c)
	}
	s.search(t, "", otherReply.ID, true, "@ada", "@dev@social.test", "@alex", "@another@elsewhere.test")
	s.search(t, "dev", "", true, "@dev", "@dev@social.test")
	s.search(t, "@alex", otherReply.ID, true, "@alex", "@alex@elsewhere.test")
	s.search(t, "elsewhere", "", true, "@another@elsewhere.test", "@alex@elsewhere.test")
	s.search(t, "secret", "", true)
	if err := s.db.Model(&other).Update("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	s.search(t, "alex@elsewhere.test", "", true)
	s.search(t, "", "", true, "@ada", "@dev@social.test", "@another@elsewhere.test")
}

func TestPostgresCommentCandidatesExplicitDiscovery(t *testing.T) {
	s := newCommentCandidateSite(t)
	remote := newFollowableServer(t)
	checkRequests := func(lookups, bob, carol int) {
		t.Helper()
		remote.mu.Lock()
		defer remote.mu.Unlock()
		if remote.webfingerGets != lookups || remote.actorGets["bob"] != bob || remote.actorGets["carol"] != carol {
			t.Fatalf("WebFinger=%d actor=%v, want WebFinger=%d bob=%d carol=%d", remote.webfingerGets, remote.actorGets, lookups, bob, carol)
		}
	}
	bob := "@bob@" + remote.host()
	for _, input := range []string{"", "bob", "bob@", "@bob@127", bob, bob[1:]} {
		if input == "" {
			s.search(t, input, "", true, "@ada")
		} else {
			s.search(t, input, "", true)
		}
	}
	for _, handle := range []string{"", "@bob", bob[1:], bob + "/", "@bob@example.test", remote.actor("bob"), "@alice@" + remote.host() + "#fragment"} {
		if w := s.resolve(handle); w.Code != http.StatusBadRequest {
			t.Errorf("invalid handle %q: %d %s", handle, w.Code, w.Body.String())
		}
	}
	checkRequests(0, 0, 0)
	result := checkCommentCandidates(t, s.resolve(strings.ToUpper(bob)), true, bob)
	if result[0].Name != "Bob Remote" || result[0].Role != "" {
		t.Fatalf("unexpected resolved account: %+v", result[0])
	}
	// A successfully cached actor does not enter GET results by itself.
	s.search(t, bob, "", true)
	checkRequests(1, 1, 0)
	s.create(t, &model.Comment{ArticleID: &s.post.ID, Source: "activitypub", RemoteAuthorURL: remote.actor("bob")})
	s.search(t, bob, "", true, bob)
	checkRequests(1, 1, 0)
	s.reader.BlockedActors = []string{remote.actor("carol")}
	if err := s.db.Model(&s.reader).Update("blocked_actors", s.reader.BlockedActors).Error; err != nil {
		t.Fatal(err)
	}
	checkCommentCandidates(t, s.resolve("@carol@"+remote.host()), true)
	checkCommentCandidates(t, s.resolve("@unknown@"+remote.host()), true)
	checkRequests(3, 1, 0)
	s.create(t, &model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "127.0.0.1"})
	if w := s.resolve(bob); w.Code != 400 {
		t.Fatalf("blocked host: %d %s", w.Code, w.Body.String())
	}
	s.search(t, bob, "", true)
	checkRequests(3, 1, 0)
}

func TestPostgresCommentCandidatesResolvedRole(t *testing.T) {
	s := newCommentCandidateSite(t)
	remote := newFollowableServer(t)
	// WebFinger delegates to another host. Preserve the requested handle but
	// derive the role from the verified actor ID, not from the handle.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/jrd+json")
		fmt.Fprintf(w, `{"subject":"acct:bob@%s","links":[{"rel":"self","type":"application/activity+json","href":%q}]}`, r.Host, remote.actor("bob"))
	}))
	defer server.Close()
	handle := "@bob@" + strings.TrimPrefix(server.URL, "http://")
	s.create(t, &model.FollowedSource{Kind: model.FollowKindFediverse, AccountID: s.reader.ID, Target: remote.actor("bob"), State: model.FollowStateActive})
	s.create(t, &model.Comment{ArticleID: &s.post.ID, Source: "activitypub", RemoteAuthorURL: remote.actor("bob"), IsSpam: true})
	if c := checkCommentCandidates(t, s.resolve(handle), true, handle)[0]; c.Role != "following" {
		t.Fatalf("hidden comment changed resolved role: %+v", c)
	}
	s.create(t, &model.Comment{ArticleID: &s.post.ID, Source: "activitypub", RemoteAuthorURL: remote.actor("bob")})
	if c := checkCommentCandidates(t, s.resolve(handle), true, handle)[0]; c.Role != "participant" {
		t.Fatalf("participant role lost to following: %+v", c)
	}
}

func TestPostgresCommentCandidatesDiscoveryFailures(t *testing.T) {
	s := newCommentCandidateSite(t)
	remote := newFollowableServer(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Query().Get("resource"), "acct:unavailable@") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/jrd+json")
		fmt.Fprintf(w, `{"subject":"acct:imposter@%s","links":[{"rel":"self","type":"application/activity+json","href":%q}]}`, r.Host, remote.actor("bob"))
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	checkCommentCandidates(t, s.resolve("@bob@"+host), true)
	if w := s.resolve("@unavailable@" + host); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("transient WebFinger error: %d %s", w.Code, w.Body.String())
	}
	remote.mu.Lock()
	gets := remote.actorGets["bob"]
	remote.mu.Unlock()
	if gets != 0 {
		t.Fatalf("mismatched subject fetched an actor %d time(s)", gets)
	}
	attempts := failWrites(t, s.db, "remote_actors")
	if w := s.resolve("@bob@" + remote.host()); w.Code != http.StatusInternalServerError || attempts() != 1 {
		t.Fatalf("cache write error: %d %s (%d writes)", w.Code, w.Body.String(), attempts())
	}
}

func TestPostgresCommentCandidatesPermissionChangeDuringLookup(t *testing.T) {
	s := newCommentCandidateSite(t)
	remote := newFollowableServer(t)
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/jrd+json")
		fmt.Fprintf(w, `{"subject":"acct:bob@%s","links":[{"rel":"self","type":"application/activity+json","href":%q}]}`, r.Host, remote.actor("bob"))
	}))
	defer server.Close()
	handle := "@bob@" + strings.TrimPrefix(server.URL, "http://")
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() { finished <- s.resolve(handle) }()
	select {
	case <-started:
	case w := <-finished:
		close(release)
		t.Fatalf("discovery ended before WebFinger: %d %s", w.Code, w.Body.String())
	}
	err := s.db.Model(&s.post).Update("disable_comment", true).Error
	close(release)
	w := <-finished
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "Bob Remote") {
		t.Fatalf("stale permission after WebFinger: %d %s", w.Code, w.Body.String())
	}
}

func TestPostgresCommentCandidatesSharedLimit(t *testing.T) {
	s := newCommentCandidateSite(t)
	remote := newFollowableServer(t)
	for range followLookupsPerWindow - 1 {
		if !allowFollowLookup(s.reader.ID, time.Now()) {
			t.Fatal("follow lookup exhausted the window early")
		}
	}
	// Two concurrent requests share the last slot. A miss also consumes it.
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- s.resolve("@unknown@" + remote.host()) }()
	}
	first, second := <-results, <-results
	if second.Code == http.StatusOK {
		first, second = second, first
	}
	checkCommentCandidates(t, first, true)
	if second.Code != http.StatusTooManyRequests || allowFollowLookup(s.reader.ID, time.Now()) {
		t.Fatalf("lookup did not share the follow limit: %d %s", second.Code, second.Body.String())
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if remote.webfingerGets != 1 || len(remote.actorGets) != 0 {
		t.Fatalf("unexpected network activity: %d lookups, actors %v", remote.webfingerGets, remote.actorGets)
	}
}

func TestPostgresPublicationMentionScope(t *testing.T) {
	s := newCommentCandidateSite(t)
	s.pages.Get("/account/api/mentions", requireAccount, requirePublishRole, publicationMentionCandidates)
	s.member(t, "garden_reader", "Garden local")
	other := s.actor(t, "garden", "hidden.example")
	contact := s.actor(t, "garden", "social.example")
	s.create(t, &model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFediverse, Target: contact.ID, State: model.FollowStateActive})
	s.create(t, &model.FollowedSource{AccountID: s.author.ID, Kind: model.FollowKindFediverse, Target: other.ID, State: model.FollowStateActive})
	path := "/account/api/mentions?q=garden"
	for token, want := range map[string]string{"reader-session": "@garden@social.example", "author-session": "@garden@hidden.example"} {
		status, body, _ := s.page(t, "GET", path, token, nil)
		var got commentMentionResults
		if status != 200 || json.Unmarshal([]byte(body), &got) != nil || !got.Remote || len(got.Candidates) != 1 || got.Candidates[0].Handle != want || got.Candidates[0].Role != "following" {
			t.Fatalf("wrong editor scope: %d %s", status, body)
		}
	}
	if err := s.db.Model(&s.reader).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"", "reader-session"} {
		if code, body, _ := s.page(t, "GET", path, session, nil); code == 200 || strings.Contains(body, "garden@") {
			t.Fatalf("publisher lookup granted: %d %s", code, body)
		}
	}
}
