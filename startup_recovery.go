package solitudes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// A container restart can precede PostgreSQL's listener or crash recovery.
// Never retry credentials, configuration errors or a partially run migration.
func waitForPostgres(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for delay := 250 * time.Millisecond; ; delay = min(2*delay, 2*time.Second) {
		err := db.PingContext(ctx)
		var pg *pgconn.PgError
		if !errors.Is(err, syscall.ECONNREFUSED) && !(errors.As(err, &pg) && pg.Code == "57P03") {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("PostgreSQL startup timeout: %w", err)
		case <-time.After(delay):
		}
	}
}

// Normal startup must not wait for or block unrelated comment writes.
// If any count has drifted, recompute under lock before applying changes.
func reconcileArticleComments(db *gorm.DB) error {
	const differences = `WITH RECURSIVE discussion_articles AS (
		SELECT id, visibility FROM articles
	), ` + model.ArticleDiscussionCTE + `, totals AS (
		SELECT a.id, count(d.id) AS n FROM articles a
		LEFT JOIN discussion d ON d.article_id=a.id
		GROUP BY a.id
		HAVING a.comment_num IS DISTINCT FROM count(d.id)
	)`
	var changed bool
	if err := db.Raw(differences + " SELECT EXISTS (SELECT 1 FROM totals)").Row().Scan(&changed); err != nil || !changed {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
			return err
		}
		if err := tx.Exec("LOCK TABLE articles, comments, webmentions IN SHARE ROW EXCLUSIVE MODE").Error; err != nil {
			return err
		}
		return tx.Exec(differences + " UPDATE articles a SET comment_num=t.n FROM totals t WHERE t.id=a.id").Error
	})
}

// The database commits before Bleve. A crash or import can therefore leave
// documents missing. Reuse the anonymous indexer without deleting the index.
func recoverSearchDocuments() error {
	if System.Search == nil {
		return nil
	}
	have, err := System.Search.DocCount()
	if err != nil {
		return err
	}
	var expected uint64
	if err := System.DB.Raw("SELECT (SELECT count(*) FROM articles)+(SELECT count(*) FROM article_histories)").Row().Scan(&expected); err != nil {
		return err
	}
	// A complete document count does not guarantee the current fields:
	// older indexes have no tags, publication types or dates.
	marker, err := System.Search.GetInternal([]byte(searchSchema))
	if err != nil {
		return err
	}
	if have >= expected && len(marker) > 0 {
		return nil
	}
	if err := indexAllArticles(System.Search, System.DB); err != nil {
		return err
	}
	have, err = System.Search.DocCount()
	if err == nil && have < expected {
		return fmt.Errorf("only %d of %d documents indexed", have, expected)
	}
	return err
}
