//go:build postgres_test

package router

import (
	"bytes"
	"fmt"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

// Use the production analyzer and an on-disk index. Repeated paragraphs
// exercise both Chinese tokenization and highlights in long documents.
func BenchmarkPostgresDiscovery(b *testing.B) {
	db := newPostgresIdentityTestDB(b)
	migrateReadingSchema(b, db)
	mapping, err := solitudes.NewSearchIndexMapping()
	if err != nil {
		b.Fatal(err)
	}
	idx, err := bleve.New(filepath.Join(b.TempDir(), "publications"), mapping)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { idx.Close() })
	if err := db.Exec(`INSERT INTO accounts(id,email,nickname,email_verified_at,created_at)
		SELECT md5('reader'||n)::uuid,'reader'||n||'@example.test','Reader '||n,now(),now()-n*interval '1 minute'
		FROM generate_series(1,1500) n`).Error; err != nil {
		b.Fatal(err)
	}
	var author string
	if err := db.Raw("SELECT id FROM accounts ORDER BY id LIMIT 1").Scan(&author).Error; err != nil {
		b.Fatal(err)
	}
	batch := idx.NewBatch()
	body := strings.Repeat("A long walk along the bank. 城市花园的四季和日常记录。\n\n## Notes\n\nSome **observations** and [links](https://example.test).\n\n", 24)
	for i := range 200 {
		a := model.Article{AuthorID: &author, Slug: fmt.Sprintf("park-%d", i), Title: fmt.Sprintf("Garden %d", i),
			Content: "Along the river.\n\n" + body, TemplateID: solitudes.ArticleTemplateID, CreatedAt: time.Unix(1700000000+int64(i), 0)}
		if err := db.Create(&a).Error; err != nil {
			b.Fatal(err)
		}
		if err := batch.Index(a.GetIndexID(), solitudes.CurrentSearchDocument(&a)); err != nil {
			b.Fatal(err)
		}
	}
	if err := idx.Batch(batch); err != nil {
		b.Fatal(err)
	}
	// Four levels per thread. Some roots are moderated. Only one older
	// thread contains the rare term, so LIMIT cannot stop the scan early.
	for _, sql := range []string{
		`INSERT INTO comments(id,account_id,article_id,reply_to,created_at,content,markdown,is_spam)
		SELECT md5('comment'||n)::uuid,md5('reader'||(n%1500+1))::uuid,a.id,
			CASE WHEN n%4<>0 THEN md5('comment'||(n-1))::uuid END,now()-n*interval '1 second',
			'**Walking** through the park in spring. 沿着河边看花，记录生活的点点滴滴。 '||
			CASE WHEN n=29999 THEN 'waterlily' ELSE md5(n::text) END, n%3=0, n%400=0
		FROM generate_series(0,29999) n JOIN articles a ON a.slug='park-'||((n/4)%200)`,
		"ANALYZE accounts", "ANALYZE articles", "VACUUM ANALYZE comments",
	} {
		if err := db.Exec(sql).Error; err != nil {
			b.Fatal(err)
		}
	}
	b.Chdir("..")
	previous, engine, translations := solitudes.System, globalDynamicEngine.engine, translator.Trans
	b.Cleanup(func() {
		solitudes.System, globalDynamicEngine.engine, translator.Trans = previous, engine, translations
	})
	config := &model.Config{}
	config.Site.Theme, config.Admin.Theme, config.Site.Domain = "indie", "default", "localhost"
	tracker := &performanceSQL{Interface: logger.Default.LogMode(logger.Silent)}
	solitudes.System = (&solitudes.SysVariable{DB: db.Session(&gorm.Session{Logger: tracker}), Search: idx}).WithConfig(config)
	if err := LoadTemplates(); err != nil {
		b.Fatal(err)
	}
	app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
	app.Use(trans)
	app.Get("/search/", search)
	app.Get("/readers/", readerCircle)
	for _, route := range []struct {
		name, path, marker string
		count              int
	}{
		{"Publication", "/search/?w=river", "<mark>river</mark>", 10},
		{"PublicationPageFive", "/search/?w=river&page=5", "<mark>river</mark>", 10},
		{"CommentCommon", "/search/?type=comment&w=walking", "#comment-", 10},
		{"CommentRare", "/search/?type=comment&w=waterlily", "<mark>waterlily</mark>", 1},
		{"Missing", "/search/?w=moonbeam", "search-no-result", 1},
		{"ShortChinese", "/search/?type=comment&w=河边", "#comment-", 10},
		{"MissingShortChinese", "/search/?type=comment&w=松鼠", "search-no-result", 1},
		{"Readers", "/readers/", "circle-feed-item", 12},
	} {
		b.Run(route.name, func(b *testing.B) {
			request := func() {
				response, err := testRequest(app, httptest.NewRequest("GET", route.path, nil))
				if err != nil {
					b.Fatal(err)
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != 200 || bytes.Count(body, []byte(route.marker)) != route.count {
					b.Fatalf("%s: status %d, %q appeared %d times, err=%v", route.path, response.StatusCode, route.marker, bytes.Count(body, []byte(route.marker)), err)
				}
			}
			request()
			tracker.count.Store(0)
			tracker.nanos.Store(0)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				request()
			}
			b.StopTimer()
			b.ReportMetric(float64(tracker.count.Load())/float64(b.N), "sql/op")
			b.ReportMetric(float64(tracker.nanos.Load())/float64(b.N)/1e6, "sql-ms/op")
		})
	}
}
