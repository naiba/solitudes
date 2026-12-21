//go:build postgres_test

package router

import (
	"fmt"
	"html/template"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// referenceActiveReaders and referenceReaderActivity are the reader
// circle's queries before they read contributions incrementally; the
// optimized ones must give the same lists.
const referenceContributions = `
	SELECT author_id AS account_id, articles.id AS event_id, 'article' AS kind, articles.slug AS article_slug,
	       articles.title AS article_title, articles.generated_note_title, '' AS comment_id, articles.content AS excerpt, false AS markdown, created_at AS happened_at
	FROM articles WHERE author_id IS NOT NULL AND visibility = 'public'
	UNION ALL
	SELECT comments.account_id, comments.id, 'comment', articles.slug, articles.title, articles.generated_note_title, comments.id::text,
	       comments.content, comments.markdown, comments.created_at
	FROM comments JOIN articles ON articles.id = comments.article_id
	WHERE comments.account_id IS NOT NULL AND comments.is_spam = false AND articles.visibility = 'public'
	  AND NOT EXISTS (
		WITH RECURSIVE ancestors AS (
			SELECT parent.id, parent.reply_to, parent.is_spam FROM comments AS parent WHERE parent.id = comments.reply_to
			UNION ALL
			SELECT parent.id, parent.reply_to, parent.is_spam FROM comments AS parent JOIN ancestors ON ancestors.reply_to = parent.id
		)
		SELECT 1 FROM ancestors WHERE ancestors.is_spam = true)`

func referenceActiveReaders(t *testing.T) []readerCircleMember {
	var readers []readerCircleMember
	if err := solitudes.System.DB.Raw(`
		SELECT a.id, a.nickname, a.bio, a.role, a.created_at, a.username, MAX(activity.happened_at) AS latest, count(*) FILTER (WHERE kind='article') AS post_count, count(*) FILTER (WHERE kind='comment') AS comment_count,
        SUM(count(*) FILTER (WHERE kind='article')) OVER () AS total_posts, SUM(count(*) FILTER (WHERE kind='comment')) OVER () AS total_comments
		FROM accounts AS a JOIN (` + referenceContributions + `) AS activity ON activity.account_id = a.id
		WHERE a.directory_hidden = false AND a.email_verified_at IS NOT NULL AND a.disabled_at IS NULL
		GROUP BY a.id, a.nickname, a.bio, a.role, a.created_at, a.username
		ORDER BY MAX(activity.happened_at) DESC, a.id DESC LIMIT 8`).Scan(&readers).Error; err != nil {
		t.Fatal(err)
	}
	return readers
}

func referenceReaderActivity(t *testing.T, limit int) []readerCircleActivity {
	var activity []readerCircleActivity
	if err := solitudes.System.DB.Raw(`
		SELECT a.id AS account_id, a.username, a.nickname, a.role, feed.kind, feed.article_slug, feed.article_title, feed.generated_note_title,
		       feed.comment_id, feed.excerpt, feed.markdown, feed.happened_at
		FROM (`+referenceContributions+`) AS feed JOIN accounts AS a ON a.id = feed.account_id
		WHERE a.directory_hidden = false AND a.email_verified_at IS NOT NULL AND a.disabled_at IS NULL
		ORDER BY feed.happened_at DESC, feed.event_id DESC LIMIT ?`, limit).Scan(&activity).Error; err != nil {
		t.Fatal(err)
	}
	for i := range activity {
		if activity[i].Kind == "article" {
			activity[i].PublicationType = "article"
			// Every publication in this fixture uses the same plain body.
			if activity[i].Excerpt != "Text" {
				t.Fatalf("missing public excerpt: %q", activity[i].Excerpt)
			}
			continue
		}
		activity[i].Excerpt = template.HTML(template.HTMLEscapeString(clipText(commentText(string(activity[i].Excerpt), activity[i].Markdown), 160)))
	}
	return activity
}

func TestPostgresReaderCircleListsAsTheFullQueriesDid(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}, &model.Comment{}, &model.Webmention{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(&model.Config{})
	random := rand.New(rand.NewSource(1215))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Few distinct times, so contributions tie.
	at := func() time.Time { return base.Add(time.Duration(random.Intn(400)) * time.Minute) }
	var accounts []model.Account
	for i := 0; i < 24; i++ {
		verified := base
		account := model.Account{Nickname: fmt.Sprintf("Member %d", i), Email: fmt.Sprintf("member%d@example.test", i), Role: model.RoleUser, EmailVerifiedAt: &verified}
		switch i % 6 {
		case 1:
			account.EmailVerifiedAt = nil
		case 2:
			account.DisabledAt = &verified
		}
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
		if i%6 == 3 {
			if err := db.Model(&account).Update("directory_hidden", true).Error; err != nil {
				t.Fatal(err)
			}
		}
		accounts = append(accounts, account)
	}
	var articles []model.Article
	for i := 0; i < 60; i++ {
		article := model.Article{AuthorID: &accounts[random.Intn(len(accounts))].ID, Title: fmt.Sprintf("Story %d", i), Slug: fmt.Sprintf("story-%d", i),
			Content: "Text", Version: 1, CreatedAt: at()}
		if i%7 == 0 {
			article.Visibility = model.VisibilityPrivate
		}
		if err := db.Create(&article).Error; err != nil {
			t.Fatal(err)
		}
		articles = append(articles, article)
	}
	var comments []model.Comment
	addComment := func(account *model.Account, created time.Time) {
		comment := model.Comment{AccountID: &account.ID, ArticleID: &articles[random.Intn(len(articles))].ID, Content: fmt.Sprintf("Comment **%d**", len(comments)),
			Markdown: random.Intn(2) == 0, IsSpam: random.Intn(10) == 0, CreatedAt: created}
		if len(comments) > 0 && random.Intn(2) == 0 {
			parent := comments[random.Intn(len(comments))]
			comment.ReplyTo, comment.ArticleID = &parent.ID, parent.ArticleID
		}
		if err := db.Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
		comments = append(comments, comment)
	}
	for i := 0; i < 500; i++ {
		addComment(&accounts[random.Intn(len(accounts))], at())
	}
	check := func(stage string) {
		t.Helper()
		if got, want := mustActiveReaders(t), referenceActiveReaders(t); !reflect.DeepEqual(normalizeMembers(got), normalizeMembers(want)) {
			t.Fatalf("%s: active readers\n got %+v\nwant %+v", stage, got, want)
		}
		for _, limit := range []int{1, readerCircleFeedSize, 300} {
			got, err := recentReaderActivity(limit)
			if err != nil {
				t.Fatal(err)
			}
			if want := referenceReaderActivity(t, limit); !reflect.DeepEqual(normalizeActivity(got), normalizeActivity(want)) {
				t.Fatalf("%s: activity (%d)\n got %+v\nwant %+v", stage, limit, got, want)
			}
		}
	}
	check("mixed")
	// One member writes more than a page of the newest comments: the 8
	// active members are found past it.
	for i := 0; i < 300; i++ {
		addComment(&accounts[0], base.Add(time.Duration(500+i)*time.Minute))
	}
	check("one busy member")
	if err := db.Model(&model.Account{}).Where("id<>?", accounts[0].ID).Update("directory_hidden", true).Error; err != nil {
		t.Fatal(err)
	}
	reads := 0
	if err := db.Callback().Row().Before("gorm:row").Register("count_reader_queries", func(*gorm.DB) { reads++ }); err != nil {
		t.Fatal(err)
	}
	got := mustActiveReaders(t)
	if reads != 1 || len(got) != 1 {
		t.Error("sparse circle queries", reads, len(got))
	}
	if !reflect.DeepEqual(normalizeMembers(got), normalizeMembers(referenceActiveReaders(t))) {
		t.Error("sparse ranking")
	}
}

func mustActiveReaders(t *testing.T) []readerCircleMember {
	t.Helper()
	members, err := activeReaders()
	if err != nil {
		t.Fatal(err)
	}
	return members
}

// normalizeMembers and normalizeActivity compare times as instants.
func normalizeMembers(members []readerCircleMember) []readerCircleMember {
	out := make([]readerCircleMember, len(members))
	for i, member := range members {
		member.CreatedAt = member.CreatedAt.UTC()
		out[i] = member
	}
	return out
}

func normalizeActivity(activity []readerCircleActivity) []readerCircleActivity {
	out := make([]readerCircleActivity, len(activity))
	for i, event := range activity {
		event.HappenedAt = event.HappenedAt.UTC()
		out[i] = event
	}
	return out
}
