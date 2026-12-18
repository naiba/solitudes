//go:build postgres_test

package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// waitForLockWait waits until a backend of the test database waits for a
// row lock; false when none did within five seconds.
func waitForLockWait(t *testing.T, other *gorm.DB) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := other.Raw("SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database()").Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// lockedOnlyAfter holds first (on another connection) while run runs,
// then checks run has not locked second yet: it waits for first, as the
// lock order says (see prepared_state.go). Locked the other way round,
// two transactions waited for each other until PostgreSQL aborted one.
func lockedOnlyAfter(t *testing.T, db *gorm.DB, first, second string, run func() error) {
	t.Helper()
	// Each on its own connection, opened before run takes the test's one.
	holder, watcher, prober := otherTestConnection(t, db).Begin(), otherTestConnection(t, db), otherTestConnection(t, db)
	if err := holder.Exec(first).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	if !waitForLockWait(t, watcher) {
		// Released before failing: held, the operation and the test
		// schema's removal waited for it for good.
		holder.Rollback()
		t.Fatalf("the operation never waited for the first row (it returned %v)", <-done)
	}
	probe := prober.Begin()
	err := probe.Exec(second).Error
	probe.Rollback()
	holder.Rollback()
	if runErr := <-done; runErr != nil {
		t.Errorf("the operation failed: %v", runErr)
	}
	if err != nil {
		t.Fatalf("the second row was locked before the first: %v", err)
	}
}

func TestPostgresRowsAreLockedInTheLockOrder(t *testing.T) {
	t.Run("a comment after its article", func(t *testing.T) {
		site := newFollowingTestSite(t, "indie")
		comment := model.Comment{Nickname: "Remote", Content: "A reply", Source: "activitypub", ArticleID: &site.post.ID}
		if err := site.db.Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
		lockedOnlyAfter(t, site.db, "SELECT 1 FROM articles WHERE id = '"+site.post.ID+"' FOR UPDATE",
			"SELECT 1 FROM comments WHERE id = '"+comment.ID+"' FOR UPDATE NOWAIT", func() error { return removeComment(comment, nil) })
	})
	t.Run("a confirmation link after its account", func(t *testing.T) {
		db := newWebmentionTestSite(t)
		account := model.Account{Email: "lock@example.test", Nickname: "Lock", PendingEmail: "lock@new.example"}
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.EmailAction{AccountID: account.ID, TokenHash: secretHash("lock-order-link"), Purpose: "verify_email",
			Email: "lock@new.example", ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
		lockedOnlyAfter(t, db, "SELECT 1 FROM accounts WHERE id = '"+account.ID+"' FOR UPDATE",
			"SELECT 1 FROM email_actions WHERE account_id = '"+account.ID+"' FOR UPDATE NOWAIT", func() error { return verifyAccountEmail(context.Background(), "lock-order-link") })
	})
}

func TestPostgresARemoteReplyLocksItsArticleFirst(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	// Run first among the cleanups: the reply's notification, left running,
	// read the site settings while the site's cleanup put them back.
	t.Cleanup(workAfterResponse.wait)
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: "https://remote.example/users/f", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	parent := model.Comment{Nickname: "Morgan", Content: "A member's comment", AccountID: &site.reader.ID, ArticleID: &site.post.ID, Markdown: true}
	if err := site.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	sender := &model.RemoteActor{ID: "https://remote.example/users/x", Inbox: "https://remote.example/users/x/inbox"}
	activity := activitypub.Object{"type": "Create", "actor": sender.ID, "object": map[string]any{"id": "https://remote.example/notes/answer", "type": "Note",
		"attributedTo": sender.ID, "inReplyTo": commentObjectID(parent.ID), "content": "<p>An answer</p>", "to": []any{activitypub.PublicAudience}}}
	lockedOnlyAfter(t, site.db, "SELECT 1 FROM articles WHERE id = '"+site.post.ID+"' FOR UPDATE",
		"SELECT 1 FROM comments WHERE id = '"+parent.ID+"' FOR UPDATE NOWAIT", func() error { return storeRemoteReply(context.Background(), activity, sender) })
	var answers int64
	if err := site.db.Model(&model.Comment{}).Where("reply_to = ?", parent.ID).Count(&answers).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if answers != 1 {
		t.Fatalf("answers stored: %d", answers)
	}
}

// A remote reply that arrives as its article's comments are closed is
// held: read before the article's lock, the closing was missed and the
// reply shown.
func TestPostgresARemoteReplyArrivingAsCommentsCloseIsHeld(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	t.Cleanup(workAfterResponse.wait)
	sender := &model.RemoteActor{ID: "https://remote.example/users/x", Inbox: "https://remote.example/users/x/inbox"}
	activity := activitypub.Object{"type": "Create", "actor": sender.ID, "object": map[string]any{"id": "https://remote.example/notes/closing", "type": "Note",
		"attributedTo": sender.ID, "inReplyTo": articleObjectID(site.post.ID), "content": "<p>Just in time</p>", "to": []any{activitypub.PublicAudience}}}
	changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) {
		if err := db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("disable_comment", true).Error; err != nil {
			t.Error(err)
		}
	})
	if err := storeRemoteReply(context.Background(), activity, sender); err != nil {
		t.Fatal(err)
	}
	var reply model.Comment
	if err := site.db.Take(&reply, "remote_id = ?", "https://remote.example/notes/closing").Error; err != nil {
		t.Fatal(err)
	}
	if !reply.HeldWhileClosed {
		t.Fatal("the reply that arrived as comments closed is shown")
	}
}

// An approval and a token issuance lock the account before the client.
// Locked the other way round, an approval waited for the account a ban
// held while the ban waited to delete the request the approval held.
func TestPostgresOIDCLocksTheAccountBeforeTheClient(t *testing.T) {
	t.Run("an approval", func(t *testing.T) {
		f := newConsentFixture(t)
		// The production foreign keys (model.MigrateDatabasePolicy): their
		// checks lock the account the approval writes.
		for _, constraint := range []string{
			"ALTER TABLE o_id_c_consents ADD CONSTRAINT consent_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE",
			"ALTER TABLE o_id_c_auth_requests ADD CONSTRAINT auth_request_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE",
		} {
			if err := f.db.Exec(constraint).Error; err != nil {
				t.Fatal(err)
			}
		}
		location := consentLocation(t, f.authorize(t, "reader-session", url.Values{"prompt": {"consent"}}))
		form := url.Values{"request_id": {location.Query().Get("authRequestID")}, "allow": {"yes"}}
		lockedOnlyAfter(t, f.db, "SELECT 1 FROM accounts WHERE id = '"+f.reader.ID+"' FOR UPDATE",
			"SELECT 1 FROM o_id_c_clients WHERE id = '"+f.client.ID+"' FOR UPDATE NOWAIT", func() error {
				req := httptest.NewRequest(http.MethodPost, "/oidc/consent", strings.NewReader(form.Encode()))
				req.Host = "localhost:8080"
				req.Header.Set("Origin", "http://localhost:8080")
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
				response, err := testRequest(f.app, req)
				if err != nil {
					return err
				}
				defer response.Body.Close()
				if response.StatusCode != http.StatusFound || !strings.HasPrefix(response.Header.Get("Location"), "/authorize/callback") {
					return fmt.Errorf("approval answered %d %s", response.StatusCode, response.Header.Get("Location"))
				}
				return nil
			})
		f.storedConsent(t)
	})
	t.Run("a token", func(t *testing.T) {
		f := newConsentFixture(t)
		request := &oidcRefreshRequest{token: model.OIDCRefreshToken{AccountID: f.reader.ID, ClientID: f.client.ID}}
		lockedOnlyAfter(t, f.db, "SELECT 1 FROM accounts WHERE id = '"+f.reader.ID+"' FOR UPDATE",
			"SELECT 1 FROM o_id_c_clients WHERE id = '"+f.client.ID+"' FOR UPDATE NOWAIT", func() error {
				return f.db.Transaction(func(tx *gorm.DB) error { return lockOIDCTokenRequest(context.Background(), tx, request, f.client.ID) })
			})
	})
}

func TestPostgresResponsesUseTheLockedCommentPolicy(t *testing.T) {
	for _, kind := range []string{"Like", "Webmention"} {
		t.Run(kind, func(t *testing.T) {
			site := newFollowingTestSite(t, "indie")
			changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) {
				if err := db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("disable_comment", true).Error; err != nil {
					t.Error(err)
				}
			})
			const source = "https://remote.example/reaction"
			if kind == "Like" {
				if err := storeReaction(activitypub.Object{"type": kind, "id": source, "object": articleObjectID(site.post.ID)}, &model.RemoteActor{ID: "https://remote.example/users/alice"}); err != nil {
					t.Fatal(err)
				}
			} else {
				app := newTestRouter()
				app.Post("/webmention", receiveWebmention)
				if status, body := postWebmention(t, app, source, publicBaseURL()+"/"+site.post.Slug); status != http.StatusAccepted {
					t.Fatalf("%d: %s", status, body)
				}
			}
			var row model.Webmention
			if err := site.db.Take(&row, "source = ?", source).Error; err != nil || !row.HeldWhileClosed {
				t.Fatalf("%s not held under the current policy: %v", kind, err)
			}
		})
	}
}
