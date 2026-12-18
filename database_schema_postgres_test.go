//go:build postgres_test

package solitudes

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/naiba/solitudes/internal/model"
)

// migrationStatementRecorder keeps every SQL statement a migration runs.
type migrationStatementRecorder struct {
	logger.Interface
	mu         sync.Mutex
	statements []string
}

func (r *migrationStatementRecorder) LogMode(logger.LogLevel) logger.Interface { return r }

func (r *migrationStatementRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	statement, _ := fc()
	r.mu.Lock()
	r.statements = append(r.statements, statement)
	r.mu.Unlock()
}

// Every start ran AlterColumn on articles.tags (gorm compared
// "varchar(255)[]" with PostgreSQL's "character varying(255)[]") and on the
// two e-mail columns of comments (DEFAULT NULL is stored as
// "NULL::character varying"): each restart rebuilt the tags GIN index under
// an exclusive lock on articles and comments.
func TestPostgresRepeatedStartupLeavesTheSchemaAlone(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	// Databases created before the fix carry the old column defaults.
	for _, statement := range []string{
		"ALTER TABLE comments ALTER COLUMN email_read_status SET DEFAULT NULL",
		"ALTER TABLE comments ALTER COLUMN email_tracking_token SET DEFAULT NULL",
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	recorder := &migrationStatementRecorder{Interface: logger.Discard}
	if err := initializeDatabase(db.Session(&gorm.Session{Logger: recorder})); err != nil {
		t.Fatal(err)
	}
	if len(recorder.statements) == 0 {
		t.Fatal("the statement recorder saw nothing")
	}
	// gorm creates an index a model declares whenever it is missing: an
	// index still declared after the start dropped it as unused
	// (obsoleteIndexes) was built and dropped again at every start.
	created, dropped := map[string]bool{}, map[string]bool{}
	indexName := regexp.MustCompile(`(?i)^(CREATE (?:UNIQUE )?INDEX|DROP INDEX)(?: CONCURRENTLY)?(?: IF (?:NOT )?EXISTS)? "?([a-z0-9_]+)"?`)
	for _, statement := range recorder.statements {
		trimmed := strings.TrimSpace(statement)
		if strings.HasPrefix(strings.ToUpper(trimmed), "ALTER TABLE") {
			t.Errorf("a start on a migrated database changed the schema: %s", statement)
		}
		if match := indexName.FindStringSubmatch(trimmed); match != nil {
			if strings.HasPrefix(strings.ToUpper(match[1]), "CREATE") {
				created[match[2]] = true
			} else {
				dropped[match[2]] = true
			}
		}
	}
	for name := range dropped {
		if created[name] {
			t.Errorf("a start builds index %s and drops it again", name)
		}
	}
}

func TestPostgresStartupRemovesUnusedIndexesAndColumns(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	obsolete := map[string]string{
		"idx_email": "comments (email)", "idx_nickname_email": "comments (nickname, email)", "idx_feed_visits_ip": "feed_visits (ip)",
	}
	for name, definition := range obsolete {
		if err := db.Exec("CREATE INDEX IF NOT EXISTS " + name + " ON " + definition).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("ALTER TABLE article_histories ADD COLUMN IF NOT EXISTS \"desc\" text").Error; err != nil {
		t.Fatal(err)
	}
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	var left []string
	if err := db.Raw("SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND indexname IN ?", keysOf(obsolete)).Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("unused indexes survived the migration: %v", left)
	}
	if db.Migrator().HasColumn(&model.ArticleHistory{}, "desc") {
		t.Error("article_histories.desc, written and read by nothing, survived the migration")
	}
	// The queues are found through indexes of their waiting rows only.
	for name, want := range map[string]string{
		"idx_webmention_article_source_target":    "(article_id, source, target)",
		"idx_followed_source_account_kind_target": "(account_id, kind, target)",
		"idx_remote_posts_thread_fetch_due":       "(updated_at) WHERE thread_fetch_pending",
		"idx_fediverse_deliveries_due":            "(next_attempt_at) WHERE (NOT failed)",
		"idx_fediverse_deliveries_failed_at":      "(updated_at) WHERE failed",
		"idx_webmentions_check_due":               "(next_check_at) WHERE needs_check",
		"idx_outgoing_webmentions_due":            "(next_attempt_at) WHERE ((status)::text = 'pending'::text)",
	} {
		var definition string
		if err := db.Raw("SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?", name).Scan(&definition).Error; err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(definition, want) {
			t.Errorf("index %s = %q, want it to end with %q", name, definition, want)
		}
	}
}

func keysOf(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

// What a followed post brought (its origins, recipients and the reactions
// sent to it) goes with the post: rows of deleted posts stayed until the
// hourly cleanup swept every table for them, and one written for a post
// already gone was kept. Rows of a member belong to an existing account.
func TestPostgresFollowedPostRowsFollowTheirPostAndAccount(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	member := model.Account{ID: uuid.NewString(), Email: "member@example.test", Nickname: "Member", Role: model.RoleUser}
	if err := db.Create(&member).Error; err != nil {
		t.Fatal(err)
	}
	post := model.RemotePost{ObjectID: "https://remote.example/notes/1", Kind: model.FollowKindFediverse, AuthorID: "https://remote.example/users/a", PublishedAt: time.Now()}
	if err := db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.RemotePostOrigin{PostID: post.ID, Source: post.AuthorID, ReceivedAt: time.Now()},
		&model.RemotePostRecipient{PostID: post.ID, AccountID: member.ID, Mentioned: true, ReceivedAt: time.Now()},
		&model.RemoteReaction{AccountID: member.ID, PostID: post.ID, Kind: model.ReactionLike, ActivityID: "https://site.example/likes/1"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("DELETE FROM remote_posts WHERE id = ?", post.ID).Error; err != nil {
		t.Fatal(err)
	}
	var left int64
	if err := db.Raw("SELECT (SELECT count(*) FROM remote_post_origins) + (SELECT count(*) FROM remote_post_recipients) + (SELECT count(*) FROM remote_reactions)").Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d rows of a deleted post stayed", left)
	}
	missingPost := uuid.NewString()
	missingAccount := uuid.NewString()
	for name, row := range map[string]any{
		"origin of a missing post":      &model.RemotePostOrigin{PostID: missingPost, Source: "https://remote.example/users/a", ReceivedAt: time.Now()},
		"recipient of a missing post":   &model.RemotePostRecipient{PostID: missingPost, AccountID: member.ID, ReceivedAt: time.Now()},
		"follow of a missing account":   &model.FollowedSource{AccountID: missingAccount, Kind: model.FollowKindFeed, Target: "https://feed.example/rss"},
		"follower of a missing account": &model.FediverseFollower{AccountID: missingAccount, ActorID: "https://remote.example/users/b", Inbox: "https://remote.example/inbox"},
		"delivery of a missing account": &model.FediverseDelivery{AccountID: missingAccount, Inbox: "https://remote.example/inbox", Payload: "{}", NextAttemptAt: time.Now()},
	} {
		if err := db.Create(row).Error; err == nil {
			t.Errorf("stored the %s", name)
		}
	}
}

// The cache of remote accounts kept every account whose signature was
// ever checked (a stray Delete, a relay) for good. Those nothing here
// refers to any more leave it once they have not been fetched for a while.
func TestPostgresUnusedRemoteActorsLeaveTheCache(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	stale := now.Add(-60 * 24 * time.Hour)
	member := model.Account{ID: uuid.NewString(), Email: "member@example.test", Nickname: "Member", Role: model.RoleUser}
	if err := db.Create(&member).Error; err != nil {
		t.Fatal(err)
	}
	actor := func(name string) string { return "https://remote.example/users/" + name }
	for _, name := range []string{"unused", "fresh", "follower", "followed", "author", "addressee", "replier", "reactor", "blocked", "messaged"} {
		fetched := stale
		if name == "fresh" {
			fetched = now
		}
		if err := db.Create(&model.RemoteActor{ID: actor(name), KeyID: actor(name) + "#main-key", Icon: actor(name) + ".png", FetchedAt: fetched}).Error; err != nil {
			t.Fatal(err)
		}
	}
	article := model.Article{Slug: "remote-actor-cache", Title: "Cache", Content: "x", TemplateID: 1, AuthorID: &member.ID}
	if err := db.Create(&article).Error; err != nil {
		t.Fatal(err)
	}
	post := model.RemotePost{ObjectID: "https://remote.example/notes/1", Kind: model.FollowKindFediverse, AuthorID: actor("author"),
		Addressees: actor("addressee"), PublishedAt: now}
	for _, row := range []any{
		&model.FediverseFollower{AccountID: member.ID, ActorID: actor("follower"), Inbox: "https://remote.example/inbox"},
		&model.FollowedSource{AccountID: member.ID, Kind: model.FollowKindFediverse, Target: actor("followed")},
		&post,
		&model.Comment{Nickname: "Replier", Content: "hi", Source: "activitypub", RemoteAuthorURL: actor("replier"), ArticleID: &article.ID},
		&model.Webmention{ArticleID: article.ID, Source: "https://remote.example/likes/1", Target: "https://site.example/remote-actor-cache",
			Type: "like", NextCheckAt: now, RemoteActorID: actor("reactor")},
		&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: actor("blocked")},
		&model.Comment{Nickname: "Member", Content: "hello", AccountID: &member.ID, Private: true, Markdown: true, DirectTo: actor("follower") + " " + actor("messaged")},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	icons, err := model.PruneUnusedRemoteActors(t.Context(), db, now)
	if err != nil {
		t.Fatal(err)
	}
	// The pictures of the accounts removed are returned, to be forgotten.
	if len(icons) != 1 || icons[0] != actor("unused")+".png" {
		t.Errorf("pictures of removed accounts = %q, want the one of the unused account", icons)
	}
	var kept []string
	if err := db.Model(&model.RemoteActor{}).Order("id").Pluck("id", &kept).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{actor("addressee"), actor("author"), actor("blocked"), actor("followed"), actor("follower"), actor("fresh"), actor("messaged"), actor("reactor"), actor("replier")}
	if strings.Join(kept, " ") != strings.Join(want, " ") {
		t.Errorf("remote accounts kept = %v, want %v", kept, want)
	}
}

func TestPostgresRecipientLookupPlans(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO comments (private,direct_to,private_to) SELECT true,'https://one.example/'||i,'https://two.example/'||i FROM generate_series(1,5000) i`,
		`INSERT INTO remote_posts (object_id,kind,published_at,addressees) SELECT 'https://one.example/'||i,'fediverse',now(),'https://two.example/'||i FROM generate_series(1,5000) i`,
		"VACUUM ANALYZE comments", "VACUUM ANALYZE remote_posts"} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{"comments WHERE private AND " + model.RecipientMatchSQL(model.PrivateRecipientsSQL, "'https://unknown.example/user'"), "remote_posts WHERE addressees<>'' AND " + model.RecipientMatchSQL(model.PostRecipientsSQL, "'https://unknown.example/user'")} {
		var plan []string
		if err := db.Raw("EXPLAIN ANALYZE SELECT 1 FROM " + q).Scan(&plan).Error; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(plan, " "), "Index Scan") {
			t.Error(plan)
		}
	}
}

func TestPostgresStartupPreservesSuspendedFollowUps(t *testing.T) {
	db := administratorTestDB(t)
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	author := model.Account{Email: "sender@example.test", Nickname: "Sender", Role: model.RoleEditor}
	parent := model.Comment{AccountID: &author.ID, Private: true, DirectTo: "https://example.test/bob", Content: "first", IsSpam: true}
	reply := model.Comment{AccountID: &author.ID, Private: true, DirectTo: parent.DirectTo, Content: "second", ReplyTo: &parent.ID}
	child := model.Comment{AccountID: &author.ID, Private: true, DirectTo: parent.DirectTo, Content: "third", ReplyTo: &reply.ID, FederationGeneration: 2}
	for _, v := range []any{&author, &parent, &reply, &child} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{parent.ID, reply.ID, child.ID + "/g2", child.ID} {
		row := model.FediverseDelivery{AccountID: author.ID, Activity: "Create Note", Inbox: parent.DirectTo + "/inbox", ObjectID: "https://local.example/ap/comments/" + suffix, Payload: "{}", NextAttemptAt: time.Now(), Attempts: 3, HeldForParent: suffix == reply.ID || suffix == child.ID+"/g2"}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := initializeDatabase(db); err != nil {
			t.Fatal(err)
		}
		var rows []model.FediverseDelivery
		if err := db.Find(&rows).Error; err != nil || len(rows) != 4 {
			t.Fatal(err, len(rows))
		}
		for _, d := range rows {
			want := strings.HasSuffix(d.ObjectID, reply.ID) || strings.HasSuffix(d.ObjectID, child.ID+"/g2")
			if d.HeldForParent != want || d.Attempts != 3 {
				t.Error(d.ObjectID, d.HeldForParent, d.Attempts)
			}
		}
	}
}
