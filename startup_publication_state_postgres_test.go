//go:build postgres_test

package solitudes

import (
	"fmt"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresStartupPreservesModerationAndDeliveryState(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	a := model.Account{Email: "author@example.test", Nickname: "Author", Role: model.RoleEditor}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	account := a.ID
	p := model.Article{AuthorID: &account, Slug: "story", Title: "Original"}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	article := p.ID
	follower := model.FediverseFollower{AccountID: account, ActorID: "https://remote.example/a", Inbox: "https://remote.example/inbox", FollowID: "https://remote.example/follow"}
	actor := "https://local.example/ap/users/" + account
	payload := fmt.Sprintf(`{"id":%q,"type":"Accept","actor":%q,"object":{"id":%q,"type":"Follow","actor":%q,"object":%q}}`, actor+"/accept", actor, follower.FollowID, follower.ActorID, actor)
	queued := model.FediverseDelivery{AccountID: account, Inbox: follower.Inbox, Activity: "Accept Follow", ObjectID: follower.FollowID, Payload: payload, NextAttemptAt: time.Now(), Failed: true, Attempts: 4}
	post := model.RemotePost{Kind: "feed", ObjectID: "feed:story", FeedDigest: model.FeedDigest("https://remote.example/feed"), Title: "retained", PublishedAt: time.Now()}
	mention := model.Webmention{ArticleID: article, Source: "https://remote.example/response", Target: "https://local.example/article/story", Status: model.WebmentionVerified, IsSpam: true}
	for _, row := range []any{&follower, &queued, &post, &mention} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := initializeDatabase(db); err != nil {
			t.Fatal(err)
		}
		if err := db.Take(&model.FediverseFollower{}, "account_id=? AND follow_id=?", account, follower.FollowID).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Take(&model.FediverseDelivery{}, "id=? AND failed AND attempts=4 AND payload=?", queued.ID, queued.Payload).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Take(&model.RemotePost{}, "id=? AND title='retained' AND deleted_at IS NULL", post.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Take(&model.Webmention{}, "id=? AND is_spam AND source_digest=?", mention.ID, mention.SourceDigest).Error; err != nil {
			t.Fatal(err)
		}
	}
}
