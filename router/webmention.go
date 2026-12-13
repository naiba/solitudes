package router

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/webmention"
)

// webmentionPath is the receiving endpoint advertised by article pages.
const webmentionPath = "/webmention"

// Each source fetch is retried with a growing delay; a source that stays
// unreachable is then dropped (pending) or left as last verified.
const maxWebmentionAttempts = 5

// maxQueuedWebmentions bounds unverified work, so a flood of notifications
// cannot make this site fetch an unbounded number of documents.
const maxQueuedWebmentions = 500

func webmentionEndpointURL() string { return publicBaseURL() + webmentionPath }

// receiveWebmention implements the receiver of W3C Webmention §3.2: validate
// the request synchronously, verify the source asynchronously and answer 202.
// It is mounted outside the browser session group: other sites post here,
// so there is no session and no same-origin header to check.
func receiveWebmention(writer http.ResponseWriter, httpRequest *http.Request) error {
	source := strings.TrimSpace(formValue(httpRequest, "source"))
	target := strings.TrimSpace(formValue(httpRequest, "target"))
	if validateFetchURL(source) != nil || validateFetchURL(target) != nil {
		return writeText(writer, http.StatusBadRequest, "source and target must be http(s) URLs")
	}
	if webmention.SameDocument(source, target) {
		return writeText(writer, http.StatusBadRequest, "source and target must differ")
	}
	article, ok := webmentionTargetArticle(target)
	if !ok {
		return writeText(writer, http.StatusBadRequest, "target is not an article on this site that accepts responses")
	}
	var queued int64
	if err := solitudes.System.DB.Model(&model.Webmention{}).Where("needs_check = ?", true).Count(&queued).Error; err != nil {
		return err
	}
	if queued >= maxQueuedWebmentions {
		writer.Header().Set("Retry-After", "3600")
		return writeText(writer, http.StatusTooManyRequests, "too many webmentions are waiting for verification")
	}
	mention := model.Webmention{ArticleID: article.ID, Source: source, Target: target,
		Status: model.WebmentionPending, NeedsCheck: true, NextCheckAt: time.Now()}
	// A repeated notification means the source changed: check it again but keep
	// showing the verified version (and keep a moderator's hiding) meanwhile.
	if err := solitudes.System.DB.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "source"}, {Name: "target"}},
		DoUpdates: clause.Assignments(map[string]any{
			"needs_check": true, "attempts": 0, "next_check_at": time.Now(), "updated_at": time.Now(),
		}),
	}).Create(&mention).Error; err != nil {
		return err
	}
	wakeWebmentionWorker()
	return writeText(writer, http.StatusAccepted, "Accepted: the source will be verified shortly.")
}

// webmentionTargetArticle accepts only the canonical address of a public
// article that takes comments; hidden articles never reveal their existence.
func webmentionTargetArticle(target string) (*model.Article, bool) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, false
	}
	home, err := url.Parse(publicBaseURL())
	if err != nil || !strings.EqualFold(u.Host, home.Host) {
		return nil, false
	}
	slug, err := siteurl.DecodeArticleSlug(strings.TrimPrefix(u.EscapedPath(), "/"))
	if err != nil || siteurl.IsSystemPath(u.EscapedPath()) {
		return nil, false
	}
	var article model.Article
	if err := solitudes.System.DB.Take(&article, "slug = ?", slug).Error; err != nil {
		return nil, false
	}
	if !article.Public() || article.DisableComment {
		return nil, false
	}
	return &article, true
}

var webmentionWake = make(chan struct{}, 1)

func wakeWebmentionWorker() {
	select {
	case webmentionWake <- struct{}{}:
	default:
	}
}

// runWebmentionWorker verifies queued mentions one at a time. The queue lives
// in the database, so notifications accepted before a restart are not lost.
func runWebmentionWorker() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		verifyDueWebmentions(publicFetchClient())
		select {
		case <-webmentionWake:
		case <-ticker.C:
		}
	}
}

func verifyDueWebmentions(client *http.Client) {
	defer client.CloseIdleConnections()
	for {
		var due []model.Webmention
		if err := solitudes.System.DB.Where("needs_check = ? AND next_check_at <= ?", true, time.Now()).
			Order("next_check_at").Limit(10).Find(&due).Error; err != nil {
			log.Printf("webmention queue: %v", err)
			return
		}
		if len(due) == 0 {
			return
		}
		for i := range due {
			if err := verifyWebmention(client, &due[i]); err != nil {
				log.Printf("webmention %s: %v", due[i].ID, err)
			}
		}
	}
}

var errWebmentionSourceUnavailable = errors.New("source temporarily unavailable")

// verifyWebmention fetches the source and stores what it says. Per the
// specification a source that is gone or no longer links to the target
// removes the mention, which is how other sites delete their responses.
func verifyWebmention(client *http.Client, mention *model.Webmention) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	found, err := inspectWebmentionSource(ctx, client, mention)
	db := solitudes.System.DB
	if errors.Is(err, errWebmentionSourceUnavailable) {
		mention.Attempts++
		if mention.Attempts >= maxWebmentionAttempts {
			if mention.Status != model.WebmentionVerified {
				return db.Delete(mention).Error
			}
			return db.Model(mention).Updates(map[string]any{"needs_check": false, "attempts": 0}).Error
		}
		delay := time.Duration(mention.Attempts*mention.Attempts) * time.Minute
		return db.Model(mention).Updates(map[string]any{"attempts": mention.Attempts, "next_check_at": time.Now().Add(delay)}).Error
	}
	if err != nil {
		return err
	}
	if _, accepted := webmentionTargetArticle(mention.Target); found == nil || !accepted {
		return db.Delete(mention).Error
	}
	return db.Model(mention).Select("status", "needs_check", "attempts", "type", "author_name", "author_url",
		"author_photo", "url", "content", "published_at").Updates(&model.Webmention{
		Status: model.WebmentionVerified, NeedsCheck: false, Attempts: 0, Type: found.Type,
		AuthorName: found.AuthorName, AuthorURL: found.AuthorURL, AuthorPhoto: found.AuthorPhoto,
		URL: found.URL, Content: found.Content, PublishedAt: found.Published,
	}).Error
}

// inspectWebmentionSource returns nil without an error when the source does
// not (or no longer) link to the target.
func inspectWebmentionSource(ctx context.Context, client *http.Client, mention *model.Webmention) (*webmention.Mention, error) {
	response, body, err := webmention.Fetch(ctx, client, http.MethodGet, mention.Source)
	if err != nil {
		if errors.Is(err, errUnsafeFetchURL) {
			return nil, nil
		}
		return nil, errWebmentionSourceUnavailable
	}
	switch {
	case response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500:
		return nil, errWebmentionSourceUnavailable
	case response.StatusCode < 200 || response.StatusCode > 299:
		return nil, nil
	}
	if webmention.IsHTML(response) {
		return webmention.Inspect(body, response.Request.URL, mention.Target), nil
	}
	// Plain text and other documents can only mention the target.
	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/") && strings.Contains(string(body), mention.Target) {
		source := response.Request.URL
		return &webmention.Mention{Type: webmention.TypeMention, URL: source.String(),
			AuthorName: source.Hostname(), AuthorURL: source.Scheme + "://" + source.Host + "/"}, nil
	}
	return nil, nil
}

// articleWebmentions is what the article templates show: responses with text
// in date order, and reactions (likes, reposts, bookmarks) as groups of faces.
type articleWebmentions struct {
	Responses []model.Webmention
	Likes     []model.Webmention
	Reposts   []model.Webmention
	Bookmarks []model.Webmention
}

func (m articleWebmentions) Count() int {
	return len(m.Responses) + len(m.Likes) + len(m.Reposts) + len(m.Bookmarks)
}

func loadArticleWebmentions(db *gorm.DB, articleID string) (articleWebmentions, error) {
	var rows []model.Webmention
	var grouped articleWebmentions
	if err := db.Where("article_id = ? AND status = ? AND is_spam = ?", articleID, model.WebmentionVerified, false).
		Order("COALESCE(published_at, created_at), id").Limit(500).Find(&rows).Error; err != nil {
		return grouped, err
	}
	for _, row := range rows {
		switch row.Type {
		case webmention.TypeLike:
			grouped.Likes = append(grouped.Likes, row)
		case webmention.TypeRepost:
			grouped.Reposts = append(grouped.Reposts, row)
		case webmention.TypeBookmark:
			grouped.Bookmarks = append(grouped.Bookmarks, row)
		default:
			grouped.Responses = append(grouped.Responses, row)
		}
	}
	return grouped, nil
}
