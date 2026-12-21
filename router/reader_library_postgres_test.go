//go:build postgres_test

package router

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresFollowerApprovalBoundaries(t *testing.T) {
	s := newFediverseTestSite(t)
	if err := s.db.Model(&s.author).Update("approve_followers", true).Error; err != nil {
		t.Fatal(err)
	}
	actor := model.RemoteActor{ID: "https://remote.test/@reader", Inbox: "https://remote.test/inbox"}
	if err := s.db.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	a := activitypub.Object{"id": actor.ID + "/follow", "type": "Follow", "actor": actor.ID, "object": actorID(s.author.ID)}
	if err := acceptFollow(a, &actor, &s.author); err != nil {
		t.Fatal(err)
	}
	var f model.FediverseFollower
	if err := s.db.Take(&f).Error; err != nil || !f.Pending {
		t.Errorf("approval bypassed: %v", err)
	}
	if n, err := fediverseFollowerCount(t.Context(), s.author.ID); err != nil || n != 0 {
		t.Errorf("pending follower counted %d", n)
	}
	if x, err := followerInboxes(s.author.ID); err != nil || len(x) != 0 {
		t.Errorf("pending inbox targeted %v", x)
	}
	var n int64
	if err := s.db.Model(&model.FediverseDelivery{}).Count(&n).Error; err != nil || n != 0 {
		t.Errorf("automatic accept %d", n)
	}
	doc, err := actorDocument(&s.author)
	if err != nil || doc["manuallyApprovesFollowers"] != true {
		t.Errorf("actor reports automatic approval %v", err)
	}
}
func TestPostgresReaderLibraryPrivacy(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	for _, tc := range []struct {
		token, action string
		code          int
		pinned        bool
	}{
		{"reader-session", "pin", 404, false},
		{"author-session", "pin", 303, true},
		{"author-session", "pin", 303, true},
		{"reader-session", "unpin", 404, true},
		{"author-session", "unpin", 303, false},
	} {
		code, _, location := s.page(t, "POST", libraryPath, tc.token, url.Values{"action": {tc.action}, "id": {s.post.ID}})
		var a model.Article
		if err := s.db.Take(&a, "id=?", s.post.ID).Error; err != nil {
			t.Fatal(err)
		}
		if a.Pinned != tc.pinned || code != tc.code || code == 303 && location != profilePath(&s.author) {
			t.Errorf("%s %s: status=%d location=%q pinned=%v", tc.token, tc.action, code, location, a.Pinned)
		}
	}
	code, body, _ := s.page(t, "GET", "/following/sources", "author-session", nil)
	if code != 200 || !strings.Contains(body, "/following/library/export") {
		t.Errorf("no subscription export from sources %d", code)
	}
}

func TestPostgresApprovalUndoAndLibraryControls(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	actor, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	action := func(token, kind, id string, code int) {
		t.Helper()
		form := url.Values{"action": {kind}, "id": {id}, "manual": {"1"}, "follow": {actor.ID + "/follow"}}
		if got, _, _ := s.page(t, "POST", libraryPath, token, form); got != code {
			t.Fatalf("%s: got %d want %d", kind, got, code)
		}
	}
	action("author-session", "approval", "", 303)
	follow := activitypub.Object{"id": actor.ID + "/follow", "type": "Follow", "object": actorID(s.author.ID), "actor": actor.ID}
	if err := acceptFollow(follow, actor, &s.author); err != nil {
		t.Fatal(err)
	}
	action("reader-session", "approve", actor.ID, 409)
	action("author-session", "approve", actor.ID, 303)
	action("author-session", "approve", actor.ID, 409)
	if n, e := fediverseFollowerCount(t.Context(), s.author.ID); e != nil || n != 1 {
		t.Fatalf("approved count %d: %v", n, e)
	}
	if err := undoActivity(activitypub.Object{"type": "Undo", "actor": actor.ID, "object": follow}, actor); err != nil {
		t.Fatal(err)
	}
	if err := acceptFollow(follow, actor, &s.author); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := s.db.Model(&model.FediverseDelivery{}).Where("activity='Accept Follow'").Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("stale accept %d %v", n, err)
	}
	if err := s.db.Model(&model.FediverseFollower{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("replayed follow %d %v", n, err)
	}
	note := f.note("bob", "hello", "hello world", true)
	note["cc"] = []string{actorID(s.author.ID)}
	if err := storePublicMentions(note, actor); err != nil {
		t.Fatal(err)
	}
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	action("reader-session", "save", post.ID, 404)
	action("author-session", "save", post.ID, 303)
	check := func(notice, saved bool) {
		t.Helper()
		for path, shouldLink := range map[string]bool{libraryPath: notice, savedPostsPath: saved} {
			code, body, _ := s.page(t, "GET", path, "author-session", nil)
			if code != 200 || strings.Count(body, "/following/posts/"+post.ID) != map[bool]int{true: 1}[shouldLink] {
				t.Errorf("%s notice=%v saved=%v links=%d status=%d", path, notice, saved, strings.Count(body, "/following/posts/"+post.ID), code)
			}
		}
	}
	check(true, true)
	action("author-session", "mute", actor.ID, 303)
	check(false, true)
	action("author-session", "block", actor.ID, 303)
	check(false, false)
	action("author-session", "unblock", actor.ID, 303)
	check(false, false)
}

func TestPostgresSubscriptionExchange(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	input := "<opml><body><outline text=\"=reading\"><outline actor=\"" + f.actor("bob") + "\"/></outline></body></opml>"
	code, body, _ := s.page(t, "POST", libraryPath+"/import", "author-session", url.Values{"subscriptions": {input}})
	if code != 200 || !strings.Contains(body, "/following/sources") {
		t.Fatalf("OPML import: %d", code)
	}
	for _, format := range []string{"csv", "opml"} {
		path := libraryPath + "/export?format=" + format
		code, body, _ = s.page(t, "GET", path, "author-session", nil)
		rows, err := parseSubscriptions(body)
		if code != 200 || err != nil || len(rows) != 1 || rows[0].target != f.actor("bob") || rows[0].group != "=reading" || format == "csv" && !strings.Contains(body, "'=reading") {
			t.Errorf("round trip %s: %d %q %v", format, code, body, err)
		}
		code, body, _ = s.page(t, "GET", path, "reader-session", nil)
		if code != 200 || strings.Contains(body, f.actor("bob")) {
			t.Fatalf("other account export: %d", code)
		}
	}
	rows, err := parseSubscriptions("Account address,Show boosts\nname@example.org,true")
	if err != nil || len(rows) != 1 || rows[0].target != "@name@example.org" {
		t.Errorf("Mastodon CSV %v %v", rows, err)
	}
	for _, v := range []string{"", "<opml><outline>", strings.Repeat("x", 1<<20+1), "<opml>" + strings.Repeat("<outline>", 34)} {
		if _, err := parseSubscriptions(v); err == nil {
			t.Error("invalid import accepted")
		}
	}
}

func TestPostgresActorMoveAtCapacity(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := newFollowableServer(t)
	old, err := remoteActor(t.Context(), f.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	news := model.SourceGroup{AccountID: s.reader.ID, Name: "news"}
	if err := s.db.Create(&news).Error; err != nil {
		t.Fatal(err)
	}
	src := model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFediverse, Target: old.ID, State: model.FollowStateActive, GroupID: &news.ID, FollowActivityID: followActivityID(s.reader.ID)}
	if err := s.db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec("INSERT INTO followed_sources(id,account_id,target,kind,state,created_at) SELECT gen_random_uuid(),?, 'https://example.test/'||i,'feed','active',now()-interval '7 days' FROM generate_series(1,?)i", s.reader.ID, model.MaxFollowsPerAccount-1).Error; err != nil {
		t.Fatal(err)
	}
	move := activitypub.Object{"id": old.ID + "/move", "actor": old.ID, "type": "Move", "target": f.actor("carol"), "object": old.ID}
	if err := receiveMove(t.Context(), move, old); err == nil {
		t.Fatal("forged Move accepted")
	}
	f.mu.Lock()
	f.aliases = map[string][]string{"carol": {old.ID}}
	f.mu.Unlock()
	for range 2 {
		if err := receiveMove(t.Context(), move, old); err != nil {
			t.Fatal(err)
		}
	}
	var sources []model.FollowedSource
	if err := s.db.Find(&sources, "kind='fediverse'").Error; err != nil || len(sources) != 1 || sources[0].Target != f.actor("carol") || sources[0].State != "pending" || sources[0].GroupID == nil || *sources[0].GroupID != news.ID {
		t.Fatalf("migration %v %+v", err, sources)
	}
	var deliveries []model.FediverseDelivery
	if err := s.db.Order("activity").Find(&deliveries).Error; err != nil || len(deliveries) != 2 || deliveries[0].Activity != "Follow" || deliveries[1].Activity != "Undo Follow" {
		t.Fatalf("non-atomic migration %v %+v", err, deliveries)
	}
}

func TestPostgresFollowingSourceGroups(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			sources := []model.FollowedSource{
				{AccountID: s.author.ID, Kind: model.FollowKindFeed, Target: "https://garden.test/feed"},
				{AccountID: s.author.ID, Kind: model.FollowKindFediverse, Target: "https://social.test/user"},
				{AccountID: s.reader.ID, Kind: model.FollowKindFeed, Target: "https://books.test/feed"},
			}
			for i := range sources {
				sources[i].State = model.FollowStateActive
				if err := s.db.Create(&sources[i]).Error; err != nil {
					t.Fatal(err)
				}
			}
			const path = "/following/sources"
			post := func(action, id, name string, want int) {
				t.Helper()
				code, _, loc := s.page(t, "POST", libraryPath, "author-session", url.Values{"action": {action}, "id": {id}, "name": {name}})
				if code != want || want == 303 && loc != path {
					t.Fatalf("%s: got %d %q, want %d", action, code, loc, want)
				}
			}
			longest := strings.Repeat("书", 60)
			for _, invalid := range []string{"  ", "a\nb", longest + "目"} {
				post("group_create", "", invalid, 400)
			}
			post("group_create", "", " Art & design ", 303)
			post("group_create", "", "Art & design", 409)
			post("group_create", "", longest, 303)
			lookup := func(name string) string {
				t.Helper()
				var id string
				if err := s.db.Table("source_groups").Select("id").Where("account_id=? AND name=?", s.author.ID, name).Take(&id).Error; err != nil {
					t.Fatal(err)
				}
				return id
			}
			art, books := lookup("Art & design"), lookup(longest)
			page := func(query string) string {
				t.Helper()
				code, body, _ := s.page(t, "GET", path+query, "author-session", nil)
				if code != 200 {
					t.Fatalf("sources %s: %d", query, code)
				}
				return body
			}
			index := page("")
			if strings.Contains(index, "garden.test") || !strings.Contains(index, "Art &amp; design") || !strings.Contains(index, `data-count="0"`) || !strings.Contains(index, `data-count="2"`) {
				t.Error("group index should show counts and empty groups before sources")
			}
			if _, all, ok := strings.Cut(index, `href="/following/sources?group=all"`); !ok || !strings.Contains(strings.SplitN(all, "</a>", 2)[0], "2 / 300") {
				t.Error("the follow quota belongs to all sources, not to groups")
			}
			post("group_up", books, "", 303)
			if body := page(""); !strings.Contains(body, books) || strings.Index(body, books) >= strings.Index(body, art) {
				t.Error("group order unchanged")
			}
			move := func(ids []string, target string, want int) {
				t.Helper()
				code, _, location := s.page(t, "POST", libraryPath, "author-session", url.Values{"action": {"group"}, "id": ids, "group": {target}})
				if code != want || want == 303 && location != path+"?group="+target {
					t.Fatalf("move %q: %d %s", ids, code, location)
				}
			}
			move(nil, art, 400)
			move([]string{sources[0].ID, sources[2].ID}, art, 404)
			if strings.Contains(page("?group="+art), "garden.test") {
				t.Fatal("cross-account batch partially moved")
			}
			move([]string{sources[0].ID, sources[1].ID}, art, 303)
			post("group_rename", art, longest, 409)
			post("group_rename", art, "Studio", 303)
			if body := page("?group=" + art); !strings.Contains(body, "Studio") || !strings.Contains(body, "garden.test") || !strings.Contains(body, "social.test") || strings.Contains(body, "books.test") {
				t.Error("wrong group detail after rename")
			}
			if code, _, _ := s.page(t, "GET", path+"?group="+art, "reader-session", nil); code != 404 {
				t.Errorf("foreign group readable: %d", code)
			}
			for _, action := range []string{"group_rename", "group_delete", "group"} {
				id := art
				if action == "group" {
					id = sources[2].ID
				}
				if code, _, _ := s.page(t, "POST", libraryPath, "reader-session", url.Values{"action": {action}, "name": {"Other"}, "id": {id}, "group": {art}}); code != 404 {
					t.Errorf("foreign %s returned %d", action, code)
				}
			}
			post("group_delete", art, "", 303)
			move([]string{sources[0].ID}, art, 404)
			if body := page("?group=ungrouped"); !strings.Contains(body, "garden.test") || !strings.Contains(body, "social.test") || strings.Contains(body, "Studio") {
				t.Fatal("deleting a group lost its subscriptions")
			}
		})
	}
}

func TestPostgresSubscriptionGroupChanges(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	var workers sync.WaitGroup
	results := make(chan int, 2)
	for range 2 {
		workers.Go(func() {
			code, _, _ := s.page(t, "POST", libraryPath, "reader-session", url.Values{"action": {"group_create"}, "name": {"News"}})
			results <- code
		})
	}
	workers.Wait()
	if a, b := <-results, <-results; !(a == 303 && b == 409 || a == 409 && b == 303) {
		t.Fatalf("concurrent group creation: %d, %d", a, b)
	}
	var group model.SourceGroup
	if err := s.db.Take(&group, "account_id=? AND name=?", s.reader.ID, "News").Error; err != nil {
		t.Fatal(err)
	}
	followActor := func(name string) (int, string) {
		t.Helper()
		code, _, loc := s.page(t, "POST", sourcesPath, "reader-session", url.Values{"group": {group.ID}, "target": {"@" + name + "@" + remote.host()}})
		return code, loc
	}
	if code, loc := followActor("bob"); code != 303 || loc != noticePath(sourcesPath+"?group="+group.ID, "follow_requested") {
		t.Fatalf("follow in group: %d %q", code, loc)
	}
	followFeed := func(target string) error {
		_, err := followResolvedCandidate(&s.reader, &followCandidate{Kind: model.FollowKindFeed, Target: target}, sourceDestination{id: group.ID})
		return err
	}
	if err := followFeed("https://news.test/feed"); err != nil {
		t.Fatal(err)
	}
	count := func(table any, where string, want int64) {
		t.Helper()
		var got int64
		if err := s.db.Model(table).Where(where).Count(&got).Error; err != nil || got != want {
			t.Fatalf("%T %s: got %d, want %d: %v", table, where, got, want, err)
		}
	}
	count(&model.FollowedSource{}, "group_id IS NOT NULL", 2)
	// Discovery started in News. Deleting and recreating a group with the
	// same name before the save must never reassign or charge either follow.
	if code, _, _ := s.page(t, "POST", libraryPath, "reader-session", url.Values{"action": {"group_delete"}, "id": {group.ID}}); code != 303 {
		t.Fatal(code)
	}
	if code, _, _ := s.page(t, "POST", libraryPath, "reader-session", url.Values{"action": {"group_create"}, "name": {"News"}}); code != 303 {
		t.Fatal(code)
	}
	var failure *httpError
	if err := followFeed("https://later.test/feed"); !errors.As(err, &failure) || failure.Code != 404 {
		t.Errorf("feed with deleted group: %v", err)
	}
	if code, loc := followActor("carol"); code != 404 || loc != "" {
		t.Errorf("actor with deleted group: %d %q", code, loc)
	}
	count(&model.SourceGroup{}, "name='News'", 1)
	count(&model.FollowedSource{}, "group_id IS NULL", 2)
	count(&model.FollowedSource{}, "group_id IS NOT NULL", 0)
	count(&model.FeedSource{}, "url='https://later.test/feed'", 0)
	count(&model.OutgoingCharge{}, "", 2)
	count(&model.FediverseDelivery{}, "activity='Follow'", 1)
}

func TestPostgresWorkspaceAccess(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	migrateProfilePageTables(t, site.db)
	if err := site.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}); err != nil {
		t.Fatal(err)
	}
	old := activeOIDCProvider
	t.Cleanup(func() { activeOIDCProvider = old })
	app := newApp()
	request := func(token, method, path string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "https://example.test"+path, nil)
		r.Header.Set("Origin", "https://example.test")
		if method == http.MethodGet {
			r.Header.Set("Accept", "text/html")
		}
		if token != "" {
			r.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s %s %s got %d, want %d", token, method, path, w.Code, want)
		}
		return w.Body.String()
	}
	for _, path := range []string{"/admin", "/admin/publish", "/account/publish"} {
		request("", "GET", path, 302)
	}
	for _, path := range []string{"/admin/note", "/admin/publish"} {
		request("author-session", "GET", path, 404)
	}
	for _, path := range []string{"/admin/publish", "/admin/publish/check", "/admin/upload"} {
		request("author-session", "POST", path, 404)
	}
	// Even for the same administrator, the page title must identify which
	// collection is being managed when the mobile sidebar is collapsed.
	for _, path := range []string{"/admin/articles", "/admin/comments", "/account/articles"} {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(request("author-session", "GET", path, 200)))
		if err != nil {
			t.Fatal(err)
		}
		nav := doc.Find("#admin-navigation")
		label := strings.TrimSpace(nav.Find(`a[aria-current="page"][href="` + path + `"]`).Text())
		for _, selector := range []string{"#admin-current-page", "h1.page-title", "title"} {
			if got := strings.TrimSpace(strings.TrimSuffix(doc.Find(selector).Text(), " - "+solitudes.System.Config().Site.SpaceName)); label == "" || got != label {
				t.Errorf("%s %s says %q, selected menu says %q", path, selector, got, label)
			}
		}
		if strings.HasPrefix(path, "/admin/") && nav.Find(`a[href^="/account"], a[href^="/following"], .sidebar-compose`).Length() != 0 {
			t.Errorf("site management includes personal tools on %s", path)
		}
	}
	// The same administrator has a personal list and a site-wide list.
	// An author filter from the administrative view cannot change whose
	// articles appear in either user's personal workspace.
	editorPost := model.Article{AuthorID: &site.reader.ID, Title: "Editor article", Slug: "editor-article", Content: "Written by Morgan.", TemplateID: solitudes.ArticleTemplateID, Version: 1}
	if err := site.db.Create(&editorPost).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token, path                         string
		adminPostVisible, editorPostVisible bool
	}{
		{"author-session", "/admin/articles", true, true},
		{"author-session", "/admin/articles?author=" + site.reader.ID, false, true},
		{"author-session", "/account/articles", true, false},
		{"author-session", "/account/articles?author=" + site.reader.ID, true, false},
		{"reader-session", "/account/articles", false, true},
		{"reader-session", "/account/articles?author=" + site.author.ID, false, true},
	} {
		body := request(tc.token, "GET", tc.path, 200)
		if strings.HasPrefix(tc.path, "/admin/") && (strings.Contains(body, "/admin/publish") || strings.Contains(body, "/admin/note") || !strings.Contains(body, `href="/account/publish?id=`)) {
			t.Errorf("management should link existing content to the personal editor: %s", tc.path)
		}
		if strings.Contains(body, site.post.ID) != tc.adminPostVisible || strings.Contains(body, editorPost.ID) != tc.editorPostVisible {
			t.Errorf("wrong article ownership for %s on %s", tc.token, tc.path)
		}
	}
	tools := map[string][]string{
		"GET":    {"/publish", "/note", "/articles", "/api/search-tags", "/api/search-books", "/api/polls"},
		"POST":   {"/publish", "/publish/check", "/upload", "/batch/articles"},
		"DELETE": {"/articles"},
	}
	for _, role := range []model.Role{model.RoleEditor, model.RoleUser} {
		if err := site.db.Model(&site.reader).Update("role", role).Error; err != nil {
			t.Fatal(err)
		}
		for method, paths := range tools {
			for _, path := range paths {
				request("reader-session", method, "/admin"+path, 403)
				if role == model.RoleUser {
					request("reader-session", method, "/account"+path, 403)
				}
			}
		}
		for _, path := range []string{"/admin", "/admin/users", "/admin/settings", "/admin/theme/preview/site/indie"} {
			body := request("reader-session", "GET", path, 403)
			if strings.Contains(body, "admin-nav-content-menu") || !strings.Contains(body, "personal-navigation") || !strings.Contains(body, `href="/account"`) {
				t.Errorf("forbidden page for %v should link back to the personal workspace on %s", role, path)
			}
		}
		for _, path := range []string{"/fetch", "/batch/comments", "/settings"} {
			request("reader-session", "POST", "/admin"+path, 403)
			want := http.StatusMethodNotAllowed // The public catch-all accepts GET only.
			if path == "/batch/comments" {
				want = http.StatusNotFound
			}
			request("reader-session", "POST", "/account"+path, want)
		}
		if role == model.RoleEditor {
			for _, path := range []string{"/account/api/search-tags", "/account/api/search-books", "/account/api/polls"} {
				if body := request("reader-session", "GET", path, 200); !json.Valid([]byte(body)) {
					t.Errorf("expected JSON for %s", path)
				}
			}
			payload, err := json.Marshal(batchRequest{Action: "delete", IDs: []string{site.post.ID}})
			if err != nil {
				t.Fatal(err)
			}
			batch := httptest.NewRequest(http.MethodPost, "https://example.test/account/batch/articles", strings.NewReader(string(payload)))
			batch.Header.Set("Origin", "https://example.test")
			batch.Header.Set("Content-Type", "application/json")
			batch.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
			result := httptest.NewRecorder()
			app.ServeHTTP(result, batch)
			var response batchResult
			if err := json.Unmarshal(result.Body.Bytes(), &response); err != nil || result.Code != 200 || response.Done != 0 || len(response.Failed) != 1 || response.Failed[0] != site.post.ID {
				t.Errorf("editor batch deleting another author's article: %d %+v %v", result.Code, response, err)
			}
			if err := site.db.Take(&model.Article{}, "id = ?", site.post.ID).Error; err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/account", "/account/publish", "/account/note", "/account/articles"} {
				body := request("reader-session", "GET", path, 200)
				if !strings.Contains(body, "personal-navigation") || strings.Contains(body, `href="/admin`) || strings.Contains(body, "/admin/fetch") || !strings.Contains(body, `href="/account/publish"`) {
					t.Errorf("editor navigation or requests cross workspaces on %s", path)
				}
			}
		}
	}
}

func TestPostgresPersonalWorkspace(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := readerInteractionSite(t, theme)
			if err := s.db.AutoMigrate(&model.OIDCConsent{}); err != nil {
				t.Fatal(err)
			}
			s.pages.Get("/account/oidc/clients", requireAccount, oidcClientsPage)
			s.pages.Get("/account/oidc/authorizations", requireAccount, authorizedApplicationsPage)
			for _, path := range []string{"/account", "/account/profile", "/account/security", "/account/oidc/clients", "/account/oidc/authorizations", accountStatusesPath, interactionSettingsPath, "/following", "/following/sources", "/following/private", libraryPath, savedPostsPath, followedTagsPath} {
				code, body, _ := s.page(t, "GET", path, "author-session", nil)
				if code != 200 || !strings.Contains(body, `data-testid="personal-navigation"`) || !strings.Contains(body, `href="/static/admin/default/account.css`) || !strings.Contains(body, `href="/account"`) {
					t.Errorf("%s returned %d without the personal workspace", path, code)
				}
				for _, leak := range []string{"/static/site/" + theme + "/", `data-testid="admin-nav-identity-menu"`, `href="/admin/settings"`, `data-testid="egress-missing-notice"`} {
					if strings.Contains(body, leak) {
						t.Errorf("%s mixes personal and public/system UI: %s", path, leak)
					}
				}
			}
			code, body, _ := s.page(t, "GET", "/account", "reader-session", nil)
			if code != 200 || !strings.Contains(body, `data-testid="personal-navigation"`) || strings.Contains(body, `href="/admin`) || !strings.Contains(body, `href="/account/oidc/clients"`) {
				t.Errorf("reader must see own settings without management access (%d)", code)
			}
			code, body, _ = s.page(t, "GET", "/account/note", "author-session", nil)
			if code != 200 || strings.Contains(body, `data-testid="admin-account-nav"`) || !strings.Contains(body, `data-testid="personal-navigation"`) {
				t.Errorf("publishing should stay in its own workspace (%d)", code)
			}
			code, body, _ = s.page(t, "GET", profilePath(&s.author), "author-session", nil)
			if code != 200 || !strings.Contains(body, "/static/site/"+theme+"/") || strings.Contains(body, `data-testid="personal-navigation"`) {
				t.Errorf("public profile lost its site theme (%d)", code)
			}
		})
	}
}

func TestPostgresAccountDestinations(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := readerInteractionSite(t, theme)
			paths := []string{"/account/note", "/account/interactions", "/following", "/following/saved", libraryPath, "/following/private"}
			for _, token := range []string{"author-session", "reader-session"} {
				code, body, _ := s.page(t, "GET", "/account", token, nil)
				if code != 200 {
					t.Fatalf("account returned %d", code)
				}
				if strings.Contains(body, `class="account-shortcuts"`) != (token == "author-session") {
					t.Error("incorrect author shortcuts for account role")
				}
				if strings.Contains(body, `href="/account/statuses"`) {
					t.Error("dashboard offers a second short-post composer instead of one entry with audience choices")
				}
				for _, path := range paths {
					if strings.Contains(body, `href="`+path+`"`) != (token == "author-session" || path == savedPostsPath) {
						t.Errorf("%s wrong access link %s", token, path)
					}
				}
			}
			for _, active := range []string{"/account/note", accountStatusesPath} {
				code, body, _ := s.page(t, "GET", active, "author-session", nil)
				_, nav, found := strings.Cut(body, `data-testid="note-audiences"`)
				nav, _, _ = strings.Cut(nav, "</nav>")
				if code != 200 || !found || !strings.Contains(nav, `href="/account/note"`) ||
					!strings.Contains(nav, `href="/account/statuses"`) || !strings.Contains(nav, `href="`+active+`" aria-current="page"`) {
					t.Errorf("%s does not distinguish public and off-list posting", active)
				}
				if active == accountStatusesPath && (!strings.Contains(body, `id="statuses"`) || strings.Contains(body, `value="public"`)) {
					t.Error("off-list composer must keep history accessible and cannot publish publicly")
				}
			}
			for _, tc := range []struct {
				path, want string
				exclude    []string
			}{
				{libraryPath, `id="notifications"`, []string{`value="quote_policy"`, `value="publish_status"`, `value="approval"`, `value="tag"`, `type="file"`}},
				{"/account/statuses", `value="publish_status"`, []string{`value="quote_policy"`, `class="following-tabs"`}},
				{"/account/interactions", `value="quote_policy"`, []string{`value="publish_status"`, `class="following-tabs"`}},
				{"/following/saved", `id="saved"`, []string{`value="approval"`, `value="publish_status"`}},
				{"/following/tags", `value="tag"`, []string{`value="approval"`, `value="publish_status"`}},
				{"/account/note", `id="noteContent"`, []string{`data-testid="health-database"`}},
			} {
				code, body, _ := s.page(t, "GET", tc.path, "author-session", nil)
				if code != 200 || !strings.Contains(body, tc.want) {
					t.Errorf("%s status %d missing %s", tc.path, code, tc.want)
				}
				for _, forbidden := range tc.exclude {
					if strings.Contains(body, forbidden) {
						t.Errorf("%s contains %s", tc.path, forbidden)
					}
				}
				want := 403
				if tc.path == savedPostsPath {
					want = 200
				}
				if code, _, _ := s.page(t, "GET", tc.path, "reader-session", nil); code != want {
					t.Errorf("reader GET %s returned %d", tc.path, code)
				}
			}
			for _, tc := range []struct{ action, id, location string }{
				{"quote_policy", "manual", "/account/interactions#quotes"},
				{"approval", "", "/account/interactions#followers"},
				{"tag", "garden", "/following/tags"},
				{"untag", "garden", "/following/tags"},
			} {
				code, _, location := s.page(t, "POST", libraryPath, "author-session", url.Values{"action": {tc.action}, "id": {tc.id}, "manual": {"1"}, "return_to": {"https://elsewhere.example/"}})
				if code != 303 || location != tc.location {
					t.Errorf("%s redirected %d to %s", tc.action, code, location)
				}
			}
			code, settings, _ := s.page(t, "GET", interactionSettingsPath, "author-session", nil)
			if code != 200 || !strings.Contains(settings, `value="manual" selected`) || !strings.Contains(settings, `name="manual" checked`) {
				t.Errorf("saved quote and follow policies missing from settings, status %d", code)
			}

			// An editor without a handle can still write on the blog and reach
			// the sign-up guidance, but cannot open the federation forms.
			if err := s.db.Model(&s.author).Updates(map[string]any{"role": model.RoleEditor, "username": nil}).Error; err != nil {
				t.Fatal(err)
			}
			code, account, _ := s.page(t, "GET", "/account", "author-session", nil)
			if code != 200 || !strings.Contains(account, `href="/account/note"`) || !strings.Contains(account, `href="/following"`) || strings.Contains(account, `href="/admin/"`) {
				t.Errorf("editor account has incorrect navigation, status %d", code)
			}
			for _, path := range []string{accountStatusesPath, interactionSettingsPath, followedTagsPath, libraryPath} {
				code, _, _ := s.page(t, "GET", path, "author-session", nil)
				if strings.Contains(account, `href="`+path+`"`) || code != 403 {
					t.Errorf("editor without a handle has access to %s, status %d", path, code)
				}
			}
			if code, body, _ := s.page(t, "GET", "/account/note", "author-session", nil); code != 200 || strings.Contains(body, `href="/account/statuses"`) || !strings.Contains(body, `id="noteContent"`) {
				t.Errorf("editor quick post status %d", code)
			}
		})
	}
}

func TestPostgresReaderLibraryThemes(t *testing.T) {
	// Folio puts navigation in the header. Calling a standalone menu partial
	// breaks both the status composer and import feedback on that theme.
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			if code, body, _ := s.page(t, "GET", accountStatusesPath, "author-session", nil); code != 200 || !strings.Contains(body, "publish_status") {
				t.Fatalf("status composer %d", code)
			}
			if code, body, _ := s.page(t, "POST", libraryPath+"/import", "author-session", url.Values{"subscriptions": {"not-an-address"}}); code != 200 || !strings.Contains(body, "not-an-address") {
				t.Fatalf("import failure hidden %d", code)
			}
		})
	}
}

func TestPostgresPendingFollowersStayOutOfAdminTotals(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/admin/fediverse/followers", requireAdmin, fediverseFollowersPage)
	for _, name := range []string{"pending-request", "approved-reader"} {
		actor := "https://remote.test/users/" + name
		if err := s.db.Create(&model.FediverseFollower{Pending: name == "pending-request", AccountID: s.author.ID, ActorID: actor, Inbox: actor + "/inbox", FollowID: actor + "/follow"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	code, body, _ := s.page(t, "GET", "/admin/fediverse/followers", "author-session", nil)
	if code != 200 || !strings.Contains(body, "approved-reader") || strings.Contains(body, "pending-request") {
		t.Errorf("admin followers status %d accepted %v pending %v", code, strings.Contains(body, "approved-reader"), strings.Contains(body, "pending-request"))
	}
}

func TestPostgresPersonalBlockRetiresPendingMessages(t *testing.T) {
	s, remote := newGroupMessageSite(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	if code, _, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipient": {bob, carol}, "mode": {"together"}, "content": {"Dinner on Friday?"}}); code != 303 {
		t.Fatal(code)
	}
	for _, kind := range []string{"block", "unblock"} {
		if code, _, _ := s.page(t, "POST", libraryPath, "reader-session", url.Values{"action": {kind}, "id": {bob}}); code != 303 {
			t.Fatalf("%s %d", kind, code)
		}
		if kind == "block" {
			// A form can have resolved the recipient just before the block.
			var actor model.RemoteActor
			if err := s.db.Take(&actor, "id=?", bob).Error; err != nil {
				t.Fatal(err)
			}
			candidate := model.Comment{Private: true, DirectTo: bob}
			err := s.db.Transaction(func(tx *gorm.DB) error {
				return confirmReplySubmission(tx, &s.reader, &candidate, nil, []*model.RemoteActor{&actor}, "")
			})
			if !errors.Is(err, errChangedMeanwhile) {
				t.Errorf("stale private audience: %v", err)
			}
		}
	}
	var cm model.Comment
	if err := s.db.Take(&cm, "account_id=? AND private", s.reader.ID).Error; err != nil || cm.DirectTo != carol {
		t.Errorf("removed actor retained an old grant: %q %v", cm.DirectTo, err)
	}
	deliverDueActivities()
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if len(remote.bodies) != 1 || strings.Contains(string(remote.bodies[0]), bob) || !strings.Contains(string(remote.bodies[0]), carol) {
		t.Errorf("delivery after unblock: %d", len(remote.bodies))
	}
}

func TestPostgresOlderStatusWithdrawal(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.Exec("INSERT INTO federated_statuses(id,account_id,body,audience,created_at) SELECT gen_random_uuid(),?,'post-'||i,'followers',now()-i*interval '1 hour' FROM generate_series(1,31)i", s.author.ID).Error; err != nil {
		t.Fatal(err)
	}
	var oldest model.FederatedStatus
	if err := s.db.Order("created_at ASC").First(&oldest).Error; err != nil {
		t.Fatal(err)
	}
	path := accountStatusesPath + "?statuses_page=2"
	code, body, _ := s.page(t, "GET", accountStatusesPath, "author-session", nil)
	if code != 200 || !strings.Contains(body, path+"#statuses") || strings.Contains(body, oldest.ID) {
		t.Errorf("no next page for old statuses %d", code)
	}
	code, body, _ = s.page(t, "GET", path, "author-session", nil)
	if code != 200 || !strings.Contains(body, oldest.ID) || strings.Contains(body, "post-30") {
		t.Errorf("cannot find older withdrawal form %d", code)
	}
	if code, _, to := s.page(t, "POST", libraryPath, "author-session", url.Values{"id": {oldest.ID}, "action": {"withdraw_status"}}); code != 303 || to != accountStatusesPath+"#statuses" {
		t.Fatalf("withdrawal %d", code)
	}
	if err := s.db.First(&model.FederatedStatus{}, "id=?", oldest.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("withdrawal not persisted: %v", err)
	}
	if code, _, _ := s.page(t, "GET", accountStatusesPath+"?statuses_page=-1", "author-session", nil); code != 400 {
		t.Errorf("invalid page %d", code)
	}
}

func TestPostgresPersonalBlockEndsIncomingGrantsAndReactions(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	public := r.note("bob", "greeting", "hello", true)
	public["cc"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	direct := r.note("bob", "invitation", "dinner", false)
	direct["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	receive := func() {
		for _, n := range []map[string]any{public, direct} {
			s.inbox(t, r, "bob", map[string]any{"id": n["id"].(string) + "/create", "actor": bob, "type": "Create", "object": n})
		}
	}
	receive()
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", public["id"]).Error; err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"reader-session", "author-session"} {
		for _, kind := range []string{"like", "announce"} {
			if code, _, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/react", token, url.Values{"kind": {kind}}); code != 303 {
				t.Fatalf("reaction %d", code)
			}
		}
	}
	countGrants := func(owner string, want int64) {
		t.Helper()
		var n int64
		if err := s.db.Model(&model.RemotePostRecipient{}).Where("account_id=?", owner).Count(&n).Error; err != nil || n != want {
			t.Errorf("recipient grants %d want %d %v", n, want, err)
		}
	}
	countGrants(s.reader.ID, 2)
	for _, action := range []string{"block", "unblock"} {
		if code, _, _ := s.page(t, "POST", libraryPath, "reader-session", url.Values{"action": {action}, "id": {bob}}); code != 303 {
			t.Fatal(code)
		}
	}
	receive()
	countGrants(s.reader.ID, 0)
	countGrants(s.author.ID, 2)
	var reactions []model.RemoteReaction
	if err := s.db.Find(&reactions).Error; err != nil || len(reactions) != 2 || reactions[0].AccountID != s.author.ID || reactions[1].AccountID != s.author.ID {
		t.Errorf("stale or unrelated reactions: %d %v", len(reactions), err)
	}
	deliverDueActivities()
	for _, kind := range []string{"Like", "Announce", "Undo"} {
		received := r.received(kind)
		expected, author := 1, s.author.ID
		if kind == "Undo" {
			expected, author = 2, s.reader.ID
		}
		if len(received) != expected {
			t.Errorf("%s deliveries %d want %d", kind, len(received), expected)
		}
		for _, activity := range received {
			if activity.String("actor") != actorID(author) {
				t.Errorf("wrong sender for %s", kind)
			}
		}
	}
}

func TestPostgresPersonalBlockDuringMention(t *testing.T) {
	s, r := newGroupMessageSite(t)
	sender, err := remoteActor(t.Context(), r.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	blocked := false
	if err := s.db.Callback().Query().After("gorm:query").Register("block_after_mention_resolution", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]model.Account); !ok || blocked {
			return
		}
		blocked = true
		if err := updateReaderList(s.db, &s.reader, "block", sender.ID); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	note := r.note("bob", "mention", "hello", true)
	note["cc"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	if err := storePublicMentions(note, sender); err != nil {
		t.Fatal(err)
	}
	var grants []model.RemotePostRecipient
	if err := s.db.Find(&grants).Error; err != nil || !blocked || len(grants) != 1 || grants[0].AccountID != s.author.ID {
		t.Fatalf("block raced public grant, recipients=%d blocked=%v %v", len(grants), blocked, err)
	}
}
