//go:build postgres_test

package router

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// timelineEntry is what the reading page shows of a timeline row.
type timelineEntry struct {
	ID, BoostedBy, BoosterName, BoosterURL string
	ListedAt                               time.Time
}

// referenceTimeline is the reading page's query before the page was chosen
// first: the new one must list the same posts.
func referenceTimeline(t *testing.T, site *followingTestSite, accountID, sourceID string, page int) ([]timelineEntry, int64) {
	t.Helper()
	follows := "f.account_id = ? AND f.state <> ?"
	arguments := []any{accountID, model.FollowStateRefused}
	if sourceID != "" {
		follows += " AND f.id = ?"
		arguments = append(arguments, sourceID)
	}
	origins := `SELECT o.post_id, MAX(o.received_at) AS listed_at,
		(array_agg(o.boosted_by ORDER BY o.boosted_by <> '', o.received_at DESC))[1] AS boosted_by
		FROM remote_post_origins o JOIN followed_sources f ON f.target = o.source AND ` + follows + ` GROUP BY o.post_id`
	// Who may read a post, written out here: built from the condition the
	// page uses, the reference could not catch a mistake in it.
	visible := ` AND (p.visibility NOT IN ('` + model.AudienceFollowers + `', '` + model.AudienceDirect + `')
		OR EXISTS (SELECT 1 FROM remote_post_recipients r WHERE r.post_id = p.id AND r.account_id = ? AND NOT r.held_as_spam))`
	var total int64
	if err := site.db.Raw(`SELECT count(*) FROM (`+origins+`) x JOIN remote_posts p ON p.id = x.post_id WHERE p.deleted_at IS NULL`+visible,
		append(append([]any{}, arguments...), accountID)...).Scan(&total).Error; err != nil {
		t.Fatal(err)
	}
	var rows []timelineRow
	if err := site.db.Raw(`SELECT p.*, x.listed_at, x.boosted_by, COALESCE(NULLIF(a.name, ''), a.preferred_username, '') AS booster_name, COALESCE(a.url, '') AS booster_url
		FROM (`+origins+`) x JOIN remote_posts p ON p.id = x.post_id LEFT JOIN remote_actors a ON a.id = x.boosted_by
		WHERE p.deleted_at IS NULL`+visible+` ORDER BY x.listed_at DESC, p.id DESC LIMIT ? OFFSET ?`,
		append(append([]any{}, arguments...), accountID, followingPageSize, (page-1)*followingPageSize)...).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	entries := make([]timelineEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, timelineEntry{ID: row.ID, BoostedBy: row.BoostedBy, BoosterName: row.BoosterName, BoosterURL: row.BoosterURL, ListedAt: row.ListedAt.UTC()})
	}
	return entries, total
}

func TestPostgresReadingPageListsAsTheFullQueryDid(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	random := rand.New(rand.NewSource(1215))
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var actors []string
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("https://remote%d.example/users/u%d", i%4, i)
		name := fmt.Sprintf("Remote %d", i)
		if i%5 == 0 {
			name = ""
		}
		if err := site.db.Create(&model.RemoteActor{ID: id, PreferredUsername: fmt.Sprintf("u%d", i), Name: name, URL: id + "/page", FetchedAt: base}).Error; err != nil {
			t.Fatal(err)
		}
		actors = append(actors, id)
	}
	// The reader follows eight of them, one of them refused; the author
	// follows others.
	var sources []model.FollowedSource
	for i, actor := range actors {
		account := site.reader.ID
		if i >= 8 {
			account = site.author.ID
		}
		state := model.FollowStateActive
		if i == 3 {
			state = model.FollowStateRefused
		}
		source := model.FollowedSource{AccountID: account, Kind: model.FollowKindFediverse, Target: actor, Name: actor, State: state}
		if err := site.db.Create(&source).Error; err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	for i := 0; i < 90; i++ {
		author := actors[random.Intn(len(actors))]
		post := model.RemotePost{ObjectID: fmt.Sprintf("https://remote.example/notes/%d", i), Kind: model.FollowKindFediverse, AuthorID: author,
			URL: fmt.Sprintf("https://remote.example/@x/%d", i), Content: "<p>Post</p>", Visibility: model.AudiencePublic, PublishedAt: base}
		heldForReader := false
		switch random.Intn(10) {
		case 0:
			post.Visibility = model.AudienceFollowers
		case 1:
			post.Visibility = model.AudienceDirect
		case 2:
			// Held for the reader (who does not follow its author).
			post.Visibility, heldForReader = model.AudienceFollowers, true
		case 3:
			deleted := base
			post.DeletedAt = &deleted
		}
		if err := site.db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		if heldForReader || post.Visibility != model.AudiencePublic && random.Intn(2) == 0 {
			if err := site.db.Create(&model.RemotePostRecipient{PostID: post.ID, AccountID: site.reader.ID, ReceivedAt: base, HeldAsSpam: heldForReader}).Error; err != nil {
				t.Fatal(err)
			}
		}
		// The author's own arrival, and boosts; arrival times tie often.
		for _, source := range random.Perm(len(actors))[:1+random.Intn(3)] {
			boostedBy := ""
			if actors[source] != author {
				boostedBy = actors[source]
			}
			if err := addPostOrigin(post.ID, actors[source], boostedBy, "", base.Add(time.Duration(random.Intn(40))*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, sourceID := range []string{"", sources[0].ID, sources[3].ID} {
		for page := 1; page <= 5; page++ {
			want, wantTotal := referenceTimeline(t, site, site.reader.ID, sourceID, page)
			views, total, err := loadTimeline(site.db, site.reader.ID, sourceID, page)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]timelineEntry, 0, len(views))
			for _, view := range views {
				got = append(got, timelineEntry{ID: view.Post.ID, BoostedBy: view.BoostedBy, BoosterName: view.BoosterName, BoosterURL: view.BoosterURL, ListedAt: view.ListedAt.UTC()})
			}
			if total != wantTotal || fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("source %q page %d: total %d, want %d\n got %v\nwant %v", sourceID, page, total, wantTotal, got, want)
			}
			// And each listed post is one the reader may read.
			for _, view := range views {
				var post model.RemotePost
				if err := site.db.Take(&post, "id = ?", view.Post.ID).Error; err != nil {
					t.Fatal(err)
				}
				var addressed int64
				if err := site.db.Model(&model.RemotePostRecipient{}).Where("post_id = ? AND account_id = ? AND NOT held_as_spam", post.ID, site.reader.ID).Count(&addressed).Error; err != nil {
					t.Errorf("query: %v", err)
				}
				if post.DeletedAt != nil || post.IsPrivate() && addressed == 0 {
					t.Fatalf("listed a post the reader may not read: %+v", post)
				}
			}
		}
	}
}
