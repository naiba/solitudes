//go:build postgres_test

package router

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// An edit of a followed post applies to the post as it is when written:
// one withdrawn meanwhile (its Delete arrived during the edit) stays
// withdrawn, its text was written back. An edit that names no audience
// keeps the post's: read as not public, a public post was withdrawn.
func TestPostgresAnEditOfAFollowedPostKeepsWhatHappenedToIt(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	sender := &model.RemoteActor{ID: "https://remote.example/users/bob", PreferredUsername: "bob", Inbox: "https://remote.example/users/bob/inbox"}
	newPost := func(id string) model.RemotePost {
		t.Helper()
		post := model.RemotePost{ObjectID: "https://remote.example/notes/" + id, Kind: model.FollowKindFediverse, AuthorID: sender.ID,
			Content: "<p>As first written</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
		if err := site.db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		// Answered by a member, it stays as an empty marker when withdrawn.
		if err := site.db.Create(&model.Comment{Nickname: "Morgan", Content: "An answer", AccountID: &site.reader.ID, RemotePostID: &post.ID, Markdown: true}).Error; err != nil {
			t.Fatal(err)
		}
		return post
	}
	edit := func(post model.RemotePost, addressed bool) activitypub.Object {
		object := activitypub.Object{"id": post.ObjectID, "type": "Note", "attributedTo": sender.ID, "content": "<p>Edited</p>"}
		if addressed {
			object["to"] = []any{activitypub.PublicAudience}
		}
		return object
	}
	stored := func(post model.RemotePost) model.RemotePost {
		t.Helper()
		var got model.RemotePost
		if err := site.db.Take(&got, "id = ?", post.ID).Error; err != nil {
			t.Fatal(err)
		}
		return got
	}

	unaddressed := newPost("unaddressed")
	if err := updateFollowedPost(edit(unaddressed, false), sender); err != nil {
		t.Fatal(err)
	}
	if got := stored(unaddressed); got.DeletedAt != nil || got.Content != "<p>Edited</p>" {
		t.Errorf("an edit naming no audience: deleted %v, content %q", got.DeletedAt, got.Content)
	}

	raced := newPost("raced")
	// Commit the withdrawal after the initial read but before the locked
	// reread. By UPDATE the editor already holds this row's write lock.
	changeBeforeLocking(t, site.db, "remote_posts", func(db *gorm.DB) {
		if err := db.Model(&model.RemotePost{}).Where("id = ?", raced.ID).Updates(map[string]any{"deleted_at": time.Now(), "content": ""}).Error; err != nil {
			t.Error(err)
		}
	})
	if err := updateFollowedPost(edit(raced, true), sender); err != nil {
		t.Fatal(err)
	}
	if got := stored(raced); got.DeletedAt == nil || got.Content != "" {
		t.Fatalf("an edit made as the post was withdrawn: deleted %v, content %q", got.DeletedAt, got.Content)
	}
}
