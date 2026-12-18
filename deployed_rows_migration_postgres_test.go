//go:build postgres_test

package solitudes

import (
	"fmt"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/deployedschema"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresReleasedSchemaAndRestart(t *testing.T) {
	for _, start := range []string{"released", "empty"} {
		t.Run(start, func(t *testing.T) {
			db := administratorTestDB(t)
			var account, article string
			if start == "released" {
				if err := db.Exec(`CREATE EXTENSION IF NOT EXISTS "uuid-ossp"`).Error; err != nil {
					t.Fatal(err)
				}
				if err := deployedschema.Create(db); err != nil {
					t.Fatal(err)
				}
				if err := db.Raw("INSERT INTO accounts(email,nickname,bio,role) VALUES ('author@example.test','Author',?,'editor') RETURNING id", "original\r\nbio").Scan(&account).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Raw("INSERT INTO articles(author_id,slug,title,disable_comment) VALUES (?,'story','Original',true) RETURNING id", account).Scan(&article).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Exec("INSERT INTO comments(article_id,account_id,content) VALUES (?,?,'local')", article, account).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := initializeDatabase(db); err != nil {
				t.Fatal(err)
			}
			if start == "empty" {
				a := model.Account{Email: "author@example.test", Nickname: "Author", Role: model.RoleEditor}
				if err := db.Create(&a).Error; err != nil {
					t.Fatal(err)
				}
				account = a.ID
				p := model.Article{AuthorID: &account, Slug: "story", Title: "Original"}
				if err := db.Create(&p).Error; err != nil {
					t.Fatal(err)
				}
				article = p.ID
			}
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
				if start == "released" {
					var c model.Comment
					if err := db.Joins("JOIN accounts a ON a.id=comments.account_id JOIN articles p ON p.id=comments.article_id").Take(&c, "a.id=? AND a.bio=? AND a.username IS NULL AND p.id=? AND p.comments_closed_at IS NOT NULL AND p.title='Original'", account, "original\nbio", article).Error; err != nil || c.Source != "" || c.Content != "local" {
						t.Fatal(c, err)
					}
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
				var n int64
				if err := db.Model(&model.DatabaseMigration{}).Where("name IN ?", []string{"private_audience_revocations", "isolate_ambiguous_feed_history", "webmention_reaction_accounts"}).Count(&n).Error; err != nil || n != 0 {
					t.Errorf("unexpected backfill %d %v", n, err)
				}
			}
		})
	}
}
