//go:build postgres_test

package router

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

func (s *followingTestSite) changeSavedPost(t *testing.T, token, action, id string, want int) {
	t.Helper()
	code, _, location := s.page(t, "POST", libraryPath, token, url.Values{"action": {action}, "id": {id}})
	if code != want || code == 303 && location != savedPostsPath {
		t.Fatalf("%s: got %d %s, want %d", action, code, location, want)
	}
}

func (s *followingTestSite) savedPage(t *testing.T, token string, ids ...string) string {
	t.Helper()
	return s.savedPageAt(t, token, savedPostsPath, ids...)
}

func (s *followingTestSite) savedPageAt(t *testing.T, token, path string, ids ...string) string {
	t.Helper()
	code, body, _ := s.page(t, "GET", path, token, nil)
	const link = "href=\"/following/posts/"
	if code != 200 || strings.Count(body, link) != len(ids) {
		t.Fatalf("saved page status %d, got %d visible posts, want %d", code, strings.Count(body, link), len(ids))
	}
	rest := body
	for _, id := range ids {
		var found bool
		_, rest, found = strings.Cut(rest, link+id+"\"")
		if !found {
			t.Fatalf("missing or out-of-order saved post %s", id)
		}
	}
	return body
}

func TestPostgresSavedRemotePostCapacity(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.Exec(`INSERT INTO remote_posts(kind,object_id,published_at)
		SELECT 'fediverse','https://social.test/posts/'||n,now() FROM generate_series(1,501) n`).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec(`INSERT INTO remote_post_recipients(post_id,account_id,received_at,public_mention)
		SELECT id,?,now(),true FROM remote_posts`, s.author.ID).Error; err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err := s.db.Model(&model.RemotePost{}).Order("id").Pluck("id", &ids).Error; err != nil || len(ids) != 501 {
		t.Fatalf("available posts: %d, %v", len(ids), err)
	}
	var saves []model.SavedRemotePost
	first := time.Now().Add(-time.Hour)
	for i, id := range ids[:499] {
		saves = append(saves, model.SavedRemotePost{PostID: id, AccountID: s.author.ID, SavedAt: first.Add(time.Duration(i) * time.Second)})
	}
	if err := s.db.Create(&saves).Error; err != nil {
		t.Fatal(err)
	}
	// Independent database sessions compete for the last slot.
	other := otherTestConnection(t, s.db)
	start := make(chan struct{})
	left, right := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		left <- changeRemoteBookmark(s.db, s.author.ID, ids[499], true)
	}()
	go func() {
		<-start
		right <- changeRemoteBookmark(other, s.author.ID, ids[500], true)
	}()
	close(start)
	a, b := <-left, <-right
	winner, rejected := ids[499], ids[500]
	if b == nil {
		a, b = b, a
		winner, rejected = rejected, winner
	}
	var conflict *httpError
	if a != nil || !errors.As(b, &conflict) || conflict.Code != 409 {
		t.Fatalf("expected a single save and a capacity conflict, got %v and %v", a, b)
	}
	s.changeSavedPost(t, "author-session", "save", rejected, 409)
	lastPage := slices.Clone(ids[:20])
	slices.Reverse(lastPage)
	s.savedPageAt(t, "author-session", savedPostsPath+"?page=25", lastPage...)
	// Saving an existing entry when full moves it to the front.
	s.changeSavedPost(t, "author-session", "save", strings.ToUpper(ids[0]), 303)
	firstPage := slices.Clone(ids[481:499])
	slices.Reverse(firstPage)
	s.savedPage(t, "author-session", append([]string{ids[0], winner}, firstPage...)...)
	s.changeSavedPost(t, "author-session", "unsave", winner, 303)
	s.changeSavedPost(t, "author-session", "save", rejected, 303)
	var count int64
	if err := s.db.Model(&model.SavedRemotePost{}).Where("account_id=?", s.author.ID).Count(&count).Error; err != nil || count != 500 {
		t.Fatalf("saved after replacing an entry: %d, %v", count, err)
	}
	if err := s.db.Model(&s.author).UpdateColumn("role", "user").Error; err != nil {
		t.Fatal(err)
	}
	var forbidden *httpError
	if err := changeRemoteBookmark(other, s.author.ID, winner, true); !errors.As(err, &forbidden) || forbidden.Code != 403 {
		t.Fatalf("expected a fresh role check before saving, got %v", err)
	}
}

func TestPostgresSavedRemotePostRetention(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	now := time.Now()
	old := now.Add(-2 * model.FollowedContentRetention)
	source := model.FollowedSource{Kind: "feed", Target: "https://garden.test/feed", State: "active", AccountID: s.author.ID}
	social := model.FollowedSource{Kind: "fediverse", Target: "https://social.test/author", State: "active", AccountID: s.author.ID}
	entry := model.RemotePost{ObjectID: "entry", Kind: "feed", Title: "Saved feed story", PublishedAt: old, CreatedAt: old}
	other := model.RemotePost{ObjectID: "other", Kind: "feed", PublishedAt: old, CreatedAt: old}
	root := model.RemotePost{ObjectID: "https://social.test/root", Kind: "fediverse", AuthorID: social.Target, PublishedAt: old, CreatedAt: old}
	child := model.RemotePost{ObjectID: "https://social.test/answer", Kind: "fediverse", AuthorID: social.Target, ThreadRootID: &root.ID, InReplyTo: root.ObjectID, PublishedAt: old, CreatedAt: old}
	for _, row := range []any{&source, &social, &entry, &other, &root, &child} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for post, target := range map[string]string{entry.ID: source.Target, other.ID: source.Target, root.ID: social.Target} {
		if err := s.db.Create(&model.RemotePostOrigin{Source: target, PostID: post, ReceivedAt: old}).Error; err != nil {
			t.Fatal(err)
		}
	}
	prune := func() {
		t.Helper()
		if _, _, err := model.PruneFollowedContent(t.Context(), s.db, now); err != nil {
			t.Fatal(err)
		}
	}
	s.changeSavedPost(t, "author-session", "save", "", 400)
	s.changeSavedPost(t, "reader-session", "save", entry.ID, 404)
	s.changeSavedPost(t, "author-session", "save", entry.ID, 303)
	s.changeSavedPost(t, "author-session", "save", child.ID, 303)
	s.savedPage(t, "author-session", child.ID, entry.ID)
	s.changeSavedPost(t, "author-session", "save", entry.ID, 303)
	s.changeSavedPost(t, "reader-session", "unsave", entry.ID, 303)
	s.savedPage(t, "reader-session")
	s.savedPage(t, "author-session", entry.ID, child.ID)
	prune()
	s.savedPage(t, "author-session", entry.ID, child.ID)
	var count int64
	if err := s.db.Model(&model.RemotePost{}).Where("id=?", other.ID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("ordinary expired entry retained: %d, %v", count, err)
	}
	if err := s.db.Delete(&source).Error; err != nil {
		t.Fatal(err)
	}
	if body := s.savedPage(t, "author-session", child.ID); strings.Contains(body, entry.Title) || !strings.Contains(body, entry.ID) {
		t.Fatal("revoked feed entry should only be available for removal")
	}
	s.changeSavedPost(t, "author-session", "save", entry.ID, 404)
	s.changeSavedPost(t, "author-session", "unsave", entry.ID, 303)
	if body := s.savedPage(t, "author-session", child.ID); strings.Contains(body, entry.ID) {
		t.Fatal("could not remove an unavailable entry")
	}
	s.changeSavedPost(t, "author-session", "unsave", child.ID, 303)
	prune()
	if err := s.db.Model(&model.RemotePost{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("retained a post after unsubscribe or unsave: %d, %v", count, err)
	}
	if body := s.savedPage(t, "author-session"); strings.Contains(body, entry.ID) {
		t.Fatal("pruned post still consumes a saved slot")
	}
}

func TestPostgresSavedRemotePostWithdrawal(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	post := receivePrivate(t, s, model.RemotePost{ObjectID: "https://social.test/letter", AuthorID: "https://social.test/author", Title: "Confidential letter"}, &s.reader, &s.author)
	for _, token := range []string{"reader-session", "author-session"} {
		s.changeSavedPost(t, token, "save", post.ID, 303)
		s.savedPage(t, token, post.ID)
	}
	if err := s.db.Delete(&model.RemotePostRecipient{}, "account_id=? AND post_id=?", s.reader.ID, post.ID).Error; err != nil {
		t.Fatal(err)
	}
	if body := s.savedPage(t, "reader-session"); strings.Contains(body, post.Title) {
		t.Fatal("the former recipient can see the private title")
	}
	s.changeSavedPost(t, "reader-session", "save", post.ID, 404)
	s.savedPage(t, "author-session", post.ID)
	// A reply keeps a tombstone. Neither account should lose a slot to it.
	if err := s.db.Create(&model.Comment{RemotePostID: &post.ID, AccountID: &s.author.ID, Private: true, Content: "Reply"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := removePostCopy(&post, nil, remoteWithdrawal); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"reader-session", "author-session"} {
		if body := s.savedPage(t, token); strings.Contains(body, post.ID) {
			t.Error("withdrawn post still occupies a saved slot")
		}
		s.changeSavedPost(t, token, "save", post.ID, 404)
	}
}

func TestPostgresSavedRemotePostRecipientRetention(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	now := time.Now()
	old := now.Add(-2 * model.FollowedContentRetention)
	post := model.RemotePost{Kind: "fediverse", ObjectID: "https://social.test/private", Visibility: model.AudienceFollowers, PublishedAt: old, CreatedAt: old}
	if err := s.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{s.author.ID, s.reader.ID} {
		if err := s.db.Create(&model.RemotePostRecipient{PostID: post.ID, AccountID: id, ReceivedAt: old}).Error; err != nil {
			t.Fatal(err)
		}
	}
	s.changeSavedPost(t, "author-session", "save", post.ID, 303)
	if _, _, err := model.PruneFollowedContent(t.Context(), s.db, now); err != nil {
		t.Fatal(err)
	}
	s.savedPage(t, "author-session", post.ID)
	if err := s.db.Delete(&model.RemotePostRecipient{}, "account_id=? AND post_id=?", s.author.ID, post.ID).Error; err != nil {
		t.Fatal(err)
	}
	// Another account's grant must not extend the former recipient's save.
	if _, _, err := model.PruneFollowedContent(t.Context(), s.db, now); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := s.db.Model(&model.SavedRemotePost{}).Where("post_id=?", post.ID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("retained an expired post using another recipient's grant: %d, %v", count, err)
	}
}

func TestPostgresSavedRemoteReplyInboxMerge(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	root := model.RemotePost{Kind: "fediverse", ObjectID: bob + "/root", AuthorID: bob, PublishedAt: time.Now()}
	parent := model.Comment{RemotePostID: &root.ID, AccountID: &s.reader.ID, Content: "My reply"}
	note := remote.note("bob", "answer", "A response", true)
	answer := model.RemotePost{Kind: "fediverse", AuthorID: bob, ObjectID: note["id"].(string), ThreadRootID: &root.ID, Content: "A response", PublishedAt: time.Now()}
	for _, row := range []any{&root, &parent, &answer} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	s.changeSavedPost(t, "reader-session", "save", answer.ID, 303)
	note["inReplyTo"] = commentObjectID(parent.ID)
	s.inbox(t, remote, "bob", map[string]any{"id": bob + "/create", "actor": bob, "type": "Create", "object": note})
	var replies int64
	if err := s.db.Model(&model.Comment{}).Where("reply_to=? AND remote_id=?", parent.ID, answer.ObjectID).Count(&replies).Error; err != nil || replies != 1 {
		t.Fatalf("did not receive the inbox copy: %d %v", replies, err)
	}
	s.savedPage(t, "reader-session", answer.ID)
}
