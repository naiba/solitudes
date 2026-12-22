package router

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/feeds"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

type subscription struct {
	Scope, Author, Target, Format string
}

func splitFeedExtension(part string) (string, string) {
	for format := range validFeedFormats {
		if value, ok := strings.CutSuffix(part, "."+format); ok && value != "" {
			return value, format
		}
	}
	return part, ""
}

func subscriptionFor(r *http.Request) subscription {
	f := subscription{Scope: routeParam(r, "scope"), Format: routeParam(r, "format"), Target: routeParam(r, "target")}
	if name := routeParam(r, "username"); name != "" {
		f.Scope = "author"
		f.Author, f.Format = splitFeedExtension(name)
		if f.Format != "" && (routeParam(r, "tag") != "" || routeParam(r, "filter") != "") {
			f.Scope = "invalid"
		} else if f.Format == "" {
			if tag := routeParam(r, "tag"); tag != "" {
				f.Target, f.Format = splitFeedExtension(tag)
				f.Scope = "tagged"
			} else {
				f.Scope, f.Format = splitFeedExtension(routeParam(r, "filter"))
				if f.Scope != "media" && f.Scope != "with_replies" {
					f.Scope = "invalid"
				}
			}
		}
		f.Author = strings.ToLower(f.Author)
	} else if tag := routeParam(r, "tag"); tag != "" {
		f.Scope = "tags"
		f.Target, f.Format = splitFeedExtension(tag)
	}
	if f.Target != "" {
		target, err := url.PathUnescape(f.Target)
		if err != nil || !validTagParam(target) || strings.ContainsRune(target, 0) {
			f.Scope = "invalid"
		}
		f.Target = target
	}
	return f
}

func (f subscription) address() string {
	switch f.Scope {
	case "author":
		return "/@" + f.Author + "." + f.Format
	case "tagged":
		return "/@" + f.Author + "/tagged/" + url.PathEscape(f.Target) + "." + f.Format
	case "tags":
		return "/tags/" + url.PathEscape(f.Target) + "." + f.Format
	case "media", "with_replies":
		return "/@" + f.Author + "/" + f.Scope + "." + f.Format
	case "":
		return "/feed/" + f.Format
	}
	prefix := "/feed/" + f.Scope
	if f.Target != "" {
		prefix += "/" + url.PathEscape(f.Target)
	}
	return prefix + "/" + f.Format
}

// A timestamp computed from the newest remaining article goes backwards
// on withdrawal. Only reuse an observed date for the exact representation.
// An eviction, restart or same-second edit forces a full response.
type feedObservation struct {
	etag      string
	changed   time.Time
	ambiguous bool
}

var feedObservations = struct {
	sync.Mutex
	byPath map[string]feedObservation
}{byPath: make(map[string]feedObservation)}

func serveFeed(w http.ResponseWriter, r *http.Request, path string, result *feedOutput) error {
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(result.body)))
	now := time.Now().UTC().Truncate(time.Second)
	feedObservations.Lock()
	old, ok := feedObservations.byPath[path]
	repeat := ok && old.etag == etag
	if !repeat {
		if len(feedObservations.byPath) >= 4096 {
			clear(feedObservations.byPath)
		}
		old = feedObservation{etag, now, !now.After(old.changed)}
		feedObservations.byPath[path] = old
	}
	feedObservations.Unlock()
	h := w.Header()
	h.Set("Content-Type", result.contentType)
	h.Set("Cache-Control", "private, no-cache, must-revalidate")
	h.Set("ETag", etag)
	h.Set("Last-Modified", old.changed.Format(http.TimeFormat))
	if validators := r.Header.Get("If-None-Match"); validators != "" {
		for _, tag := range strings.Split(validators, ",") {
			if candidate := strings.TrimPrefix(strings.TrimSpace(tag), "W/"); candidate == etag || candidate == "*" {
				return writeStatus(w, http.StatusNotModified)
			}
		}
	} else if repeat && !old.ambiguous && old.changed.Before(now) && r.Header.Get("If-Modified-Since") == h.Get("Last-Modified") {
		return writeStatus(w, http.StatusNotModified)
	}
	_, err := writeResponseString(w, http.StatusOK, result.body)
	return err
}

func (f subscription) articles(db *gorm.DB, feed *feeds.Feed) ([]model.Article, []model.Comment, error) {
	q := db.Model(&model.Article{}).Where("visibility = 'public'")
	var comments []model.Comment
	if f.Author != "" {
		if !usernamePattern.MatchString(f.Author) {
			return nil, nil, gorm.ErrRecordNotFound
		}
		var a model.Account
		if err := db.Select("id,nickname,username").Take(&a, "username=? AND disabled_at IS NULL AND role IN ('admin','editor')", f.Author).Error; err != nil {
			return nil, nil, err
		}
		feed.Title += " · " + a.Nickname
		feed.Link.Href += profilePath(&a)
		q = q.Where("author_id=? AND template_id=?", a.ID, solitudes.ArticleTemplateID)
		if f.Scope == "with_replies" {
			if err := publicProfileComments(db, a.ID).Preload("Account").Preload("Article").Order("comments.created_at DESC,comments.id DESC").Limit(20).Find(&comments).Error; err != nil {
				return nil, nil, err
			}
		}
	}
	switch f.Scope {
	case "":
		if f.Target != "" {
			return nil, nil, gorm.ErrRecordNotFound
		}
	case "author", "media", "with_replies":
		if f.Author == "" {
			return nil, nil, gorm.ErrRecordNotFound
		}
	case "tags", "tagged":
		if f.Target == "" || f.Scope == "tagged" && f.Author == "" {
			return nil, nil, gorm.ErrRecordNotFound
		}
		q = q.Where("tags @> ARRAY[?]::varchar[]", f.Target)
		feed.Title += " · #" + f.Target
		if f.Author == "" {
			feed.Link.Href += "/tags/" + url.PathEscape(f.Target) + "/"
		}
	case "posts", "notes":
		if f.Target != "" {
			return nil, nil, gorm.ErrRecordNotFound
		}
		q = q.Where("template_id=?", solitudes.ArticleTemplateID).Where("(object_type IN ('Note','Question'))=?", f.Scope == "notes")
		feed.Title += " · " + f.Scope
		if f.Scope == "posts" {
			feed.Link.Href += "/posts/"
		} else {
			feed.Link.Href += "/notes/"
		}
	case "books", "comments":
		if _, err := uuid.Parse(f.Target); err != nil {
			return nil, nil, gorm.ErrRecordNotFound
		}
		var article model.Article
		if err := db.Take(&article, "id=? AND visibility='public'", f.Target).Error; err != nil {
			return nil, nil, err
		}
		feed.Title += " · " + article.Title
		feed.Link.Href += articlePathOf(&article)
		if f.Scope == "comments" {
			feed.Title += " · Comments"
			err := publicCommentRows(db).Where("comments.article_id=?", article.ID).Preload("Article").Preload("Account").Order("comments.created_at DESC, comments.id DESC").Limit(20).Find(&comments).Error
			return nil, comments, err
		}
		if !article.IsBook {
			return nil, nil, gorm.ErrRecordNotFound
		}
		// Stop at private chapters and use UNION to terminate even on a cycle.
		q = q.Where(`id IN (WITH RECURSIVE chapters(id) AS (
 SELECT id FROM articles WHERE book_refer=? AND visibility='public'
 UNION SELECT a.id FROM articles a JOIN chapters c ON c.id=a.book_refer WHERE a.visibility='public'
 ) SELECT id FROM chapters)`, article.ID)
	default:
		return nil, nil, gorm.ErrRecordNotFound
	}
	if f.Scope == "media" {
		articles, err := publicMediaArticles(q, 0, 20)
		return articles, comments, err
	}
	var articles []model.Article
	err := q.Preload("Author").Order("created_at DESC,id DESC").Limit(20).Find(&articles).Error
	if err == nil && (f.Scope == "tags" || f.Scope == "tagged") && len(articles) == 0 {
		err = gorm.ErrRecordNotFound
	}
	return articles, comments, err
}

// Test rendered anonymous media. A Markdown image in a hidden fragment
// must not even make the article appear in the media tab.
func publicMediaArticles(q *gorm.DB, offset, limit int) ([]model.Article, error) {
	var result []model.Article
	base := q.Session(&gorm.Session{})
	for {
		var batch []model.Article
		if err := q.Session(&gorm.Session{}).Preload("Author").Where("content LIKE '%!%' OR content ILIKE '%<img%'").Order("created_at DESC,id DESC").Limit(64).Find(&batch).Error; err != nil {
			return nil, err
		}
		for i := range batch {
			a := &batch[i]
			// Do not advertise hidden media or treat the warning as Markdown.
			a.Content = a.PublicPreview()
			if a.ContentWarning != "" || mdFirstImage(a.Content) == "" {
				continue
			}
			if offset > 0 {
				offset--
				continue
			}
			result = append(result, *a)
			if len(result) == limit {
				return result, nil
			}
		}
		if len(batch) < 64 {
			return result, nil
		}
		last := batch[len(batch)-1]
		q = base.Where("(created_at,id)<(?,?)", last.CreatedAt, last.ID)
	}
}

func commentSubscriptionItem(c *model.Comment) *feeds.Item {
	var path string
	if c.Article != nil {
		path = publishedArticleCommentPath(c.Article, c.ID)
	} else {
		path = replyPagePath(c)
	}
	return &feeds.Item{Id: "urn:uuid:" + c.ID, IsPermaLink: "false", Link: &feeds.Link{Href: publicBaseURL() + path}, Title: truncateRunes(commentSummaryText(c.Content, c.Markdown, c.MentionProfiles), 100),
		Content: fediverseCommentContent(c), Author: &feeds.Author{Name: c.PublicName()}, Created: c.CreatedAt, Updated: c.CreatedAt}
}

func (f subscription) generate() (interface{}, error) {
	feed := &feeds.Feed{Title: solitudes.System.Config().Site.SpaceName, Link: &feeds.Link{Href: "https://" + solitudes.System.Config().Site.Domain}, Description: solitudes.System.Config().Site.SpaceDesc, Updated: time.Unix(0, 0).UTC()}
	articles, comments, err := f.articles(solitudes.System.DB, feed)
	if err != nil {
		return nil, err
	}
	feed.Items = publicFeedItems(articles)
	if err := loadCommentListMentions(solitudes.System.DB, comments); err != nil {
		return nil, err
	}
	authors := map[string]string{}
	for _, a := range articles {
		if a.Author.ID != "" {
			authors["urn:uuid:"+a.ID] = "https://" + solitudes.System.Config().Site.Domain + profilePath(&a.Author)
		}
	}
	for i := range comments {
		c := &comments[i]
		if c.ArticleID != nil && (c.Article == nil || !c.Article.Public()) {
			continue
		}
		item := commentSubscriptionItem(c)
		feed.Add(item)
		if c.Account != nil {
			authors[item.Id] = "https://" + solitudes.System.Config().Site.Domain + profilePath(c.Account)
		}
	}
	sort.SliceStable(feed.Items, func(i, j int) bool { return feed.Items[i].Created.After(feed.Items[j].Created) })
	feed.Items = feed.Items[:min(20, len(feed.Items))]
	for _, item := range feed.Items {
		if item.Updated.After(feed.Updated) {
			feed.Updated = item.Updated
		}
		if item.Created.After(feed.Updated) {
			feed.Updated = item.Created
		}
	}
	return encodeSubscription(f, feed, authors)
}

func readSubscription(w http.ResponseWriter, r *http.Request, f subscription) error {
	if !validFeedFormats[f.Format] {
		return writeStatus(w, http.StatusNotFound)
	}
	// Coalesce identical feeds only. Shared format-only keys crossed authors.
	path := f.address()
	result, err, _ := solitudes.System.SafeCache.Do(fmt.Sprintf("feed:%q", f), f.generate)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return writeStatus(w, http.StatusNotFound)
	}
	if err != nil {
		return err
	}
	recordFeedVisit(r)
	return serveFeed(w, r, path, result.(*feedOutput))
}

func authorSubscription(w http.ResponseWriter, r *http.Request) error {
	if routeParam(r, "filter") == "media" {
		return profileByUsername(w, r)
	}
	return readSubscription(w, r, subscriptionFor(r))
}
