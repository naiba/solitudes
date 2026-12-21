package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/feeds"
	"github.com/naiba/solitudes/pkg/pagination"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/translator"
	"gorm.io/gorm"
)

const maxTagLength = 255

func validTagParam(tag string) bool {
	if tag == "" || utf8.RuneCountInString(tag) > maxTagLength {
		return false
	}
	for _, r := range tag {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func tagsCloud(writer http.ResponseWriter, httpRequest *http.Request) error {
	data, err := pagedTags(writer, httpRequest, readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest)))
	if err != nil {
		return err
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	data["title"], data["desc"] = tr.T("tags_cloud"), tr.T("tags_all_the_tags")
	return renderPage(writer, httpRequest, http.StatusOK, "site/tags", injectSiteData(writer, httpRequest, data))
}

// Article slugs live at the site root. Use the visible parent book, since a
// chapter's BookRefer can point to a book the reader cannot see.
func articleArchivePath(a model.Article) string {
	switch {
	case a.IsBook || a.Book != nil:
		return "/books/"
	case a.TemplateID == solitudes.PageTemplateID:
		return ""
	case a.IsShortPost():
		return "/notes/"
	default:
		return "/posts/"
	}
}

func posts(w http.ResponseWriter, r *http.Request) error { return postArchive(w, r, false) }
func notes(w http.ResponseWriter, r *http.Request) error { return postArchive(w, r, true) }
func postArchive(writer http.ResponseWriter, httpRequest *http.Request, short bool) error {
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	kind, title, description := "posts", tr.T("posts"), tr.T("posts_all_the_posts")
	if short {
		kind, title, description = "notes", tr.T("notes"), tr.T("notes_archive")
	}
	base := "/" + kind + "/"
	page, err := listPage(routeParam(httpRequest, "page"))
	if err != nil {
		return err
	}
	var articles []model.Article
	pg, err := pagination.Paging(&pagination.Param{
		DB:      readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest), accessNoticeFor(writer, httpRequest)).Preload("Author").Where("(object_type IN ('Note','Question'))=?", short),
		Page:    int(page),
		Limit:   20,
		OrderBy: []string{"created_at DESC, id DESC"},
	}, &articles)
	if err != nil {
		return err
	}
	// Out-of-range archives are missing pages, not successful empty pages (soft 404s).
	if page > pg.TotalPage {
		return page404(writer, httpRequest)
	}
	if err := model.AggregateBookCounts(readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest)), articles); err != nil {
		return err
	}
	if err := loadNoteInteractions(solitudes.System.DB, articles); err != nil {
		return err
	}
	return renderPage(writer, httpRequest, http.StatusOK, "site/posts", injectSiteData(writer, httpRequest, viewData{
		"title":        title,
		"desc":         description,
		"what":         kind,
		"navigation":   archiveNavigation(writer, httpRequest, base, pg),
		"archive_base": base,
		"articles":     listArticleByYear(articles),
		"page":         pg,
		"noindex":      page > 1,
	}))
}

func book(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(routeParam(httpRequest, "page"))
	if err != nil {
		return err
	}
	var articles []model.Article
	pg, err := pagination.Paging(&pagination.Param{
		DB:      bookArchive(readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest), accessNoticeFor(writer, httpRequest)).Preload("Author")),
		Page:    int(page),
		Limit:   20,
		OrderBy: []string{"created_at DESC, id DESC"},
	}, &articles)
	if err != nil {
		return err
	}
	// Out-of-range archives are missing pages, not successful empty pages (soft 404s).
	if page > pg.TotalPage {
		return page404(writer, httpRequest)
	}
	if err := model.AggregateBookCounts(readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest)), articles); err != nil {
		return err
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	return renderPage(writer, httpRequest, http.StatusOK, "site/posts", injectSiteData(writer, httpRequest, viewData{
		"title":        tr.T("books"),
		"desc":         tr.T("books_all_the_books"),
		"what":         "books",
		"navigation":   archiveNavigation(writer, httpRequest, "/books/", pg),
		"archive_base": "/books/",
		"articles":     listArticleByYear(articles),
		"page":         pg,
		"noindex":      page > 1,
	}))
}

func countFeedSubscribers() (int64, error) {
	var count int64
	oneDayAgo := time.Now().Add(-24 * time.Hour)
	err := solitudes.System.DB.Raw(`
		SELECT COUNT(*) FROM (
			SELECT ip FROM feed_visits
			WHERE created_at > ?
			GROUP BY ip
			HAVING COUNT(*) >= 3
		) t
	`, oneDayAgo).Scan(&count).Error
	return count, err
}

var validFeedFormats = map[string]bool{
	"json": true,
	"rss":  true,
	"atom": true,
}

func recordFeedVisit(httpRequest *http.Request) {
	ip := requestIP(httpRequest)
	if ip == "" {
		return
	}
	// Different formats and workers can poll at once. Serialize the rolling
	// window per address, including the first visit when there is no row to lock.
	err := solitudes.System.DB.WithContext(httpRequest.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "feed-visit:"+ip).Error; err != nil {
			return err
		}
		threshold := time.Now().Add(-20 * time.Minute)
		var recent model.FeedVisit
		err := tx.Select("id").Take(&recent, "ip = ? AND created_at > ?", ip, threshold).Error
		// A failed lookup is not evidence of a new subscriber.
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return tx.Create(&model.FeedVisit{IP: ip}).Error
	})
	if err != nil {
		log.Printf("Failed to record feed visit: %v", err)
	}
}

func feedHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	format := routeParam(httpRequest, "format")

	if format == "" {
		result, err, _ := solitudes.System.SafeCache.Do("feed:subscribers", func() (interface{}, error) {
			return countFeedSubscribers()
		})
		var subscriberCount int64
		if err == nil {
			subscriberCount = result.(int64)
		}

		return writeJSON(writer, http.StatusOK, map[string]interface{}{
			"message":         "please spec a feed format",
			"supportedFormat": []string{"json", "rss", "atom"},
			"feedLink":        "https://" + solitudes.System.Config().Site.Domain + "/feed/:format",
			"subscribers":     subscriberCount,
		})
	}

	if !validFeedFormats[format] {
		_, err := writeResponseString(writer, http.StatusBadRequest, "Unknown feed type")
		return err
	}

	return readSubscription(writer, httpRequest, subscriptionFor(httpRequest))
}

type feedOutput struct {
	contentType string
	body        string
}

func generateFeed(format string) (interface{}, error) {
	return (subscription{Format: format}).generate()
}

func encodeSubscription(f subscription, feed *feeds.Feed, authors map[string]string) (interface{}, error) {
	format := f.Format
	switch format {
	case "atom":
		// Atom requires a feed author when there are no entries. The site is
		// the publisher; individual entries still name their actual authors.
		feed.Author = &feeds.Author{Name: solitudes.System.Config().Site.SpaceName}
		atomFeed := (&feeds.Atom{Feed: feed}).AtomFeed()
		atomFeed.Id = publicBaseURL() + f.address()
		for i, item := range feed.Items {
			if atomFeed.Entries[i].Author != nil {
				atomFeed.Entries[i].Author.Uri = authors[item.Id]
			}
		}
		body, err := feeds.ToXML(atomFeed)
		if err != nil {
			return nil, fmt.Errorf("failed to generate atom feed: %w", err)
		}
		return &feedOutput{contentType: "application/atom+xml; charset=utf-8", body: body}, nil
	case "rss":
		rssFeed := (&feeds.Rss{Feed: feed}).RssFeed()
		rssFeed.Generator = "Solitudes v" + solitudes.BuildVersion + " github.com/naiba/solitudes"
		body, err := feeds.ToXML(rssFeed)
		if err != nil {
			return nil, fmt.Errorf("failed to generate rss feed: %w", err)
		}
		return &feedOutput{contentType: "application/rss+xml; charset=utf-8", body: body}, nil
	case "json":
		jsonFeed := (&feeds.JSON{Feed: feed}).JSONFeed()
		jsonFeed.FeedUrl = publicBaseURL() + f.address()
		for i, item := range feed.Items {
			if len(jsonFeed.Items[i].Authors) > 0 {
				jsonFeed.Items[i].Authors[0].Url = authors[item.Id]
			}
		}
		// JSON Feed requires an items array even when the feed is empty.
		if jsonFeed.Items == nil {
			jsonFeed.Items = []*feeds.JSONItem{}
		}
		encoded, err := json.Marshal(struct {
			*feeds.JSONFeed
			Items []*feeds.JSONItem `json:"items"`
		}{jsonFeed, jsonFeed.Items})
		body := string(encoded)
		if err != nil {
			return nil, fmt.Errorf("failed to generate json feed: %w", err)
		}
		return &feedOutput{contentType: "application/feed+json; charset=utf-8", body: body}, nil
	default:
		return nil, fmt.Errorf("unknown feed type: %s", format)
	}
}

func publicFeedItems(articles []model.Article) []*feeds.Item {
	loadListMentionProfiles(solitudes.System.DB, articles, false)
	items := make([]*feeds.Item, 0, len(articles))
	for i := range articles {
		// The feed has a shared singleflight key: never let an admin request
		// publish private content to a concurrent anonymous subscriber.
		articles[i].Content = articles[i].PublicPreview()
		maskPrivateArticleContent(&articles[i], false)
		authorName := articles[i].Author.Nickname
		if authorName == "" {
			authorName = solitudes.System.Config().Site.SpaceName
		}
		var body, description string
		if articles[i].Public() && articles[i].ContentWarning != "" {
			// Feed readers can render either field as HTML.
			body = html.EscapeString(articles[i].Content)
			description = body
		} else {
			body = mdRender(articles[i].GetIndexID(), articles[i].Content)
			body = mentionLinks(articles[i].MentionProfiles, body)
			description = mdExcerpt(articles[i].Content, 200)
		}
		// Never derive feed identity from mutable slugs or edit timestamps.
		items = append(items, &feeds.Item{
			Id: "urn:uuid:" + articles[i].ID, IsPermaLink: "false",
			Title:       articles[i].Title,
			Link:        &feeds.Link{Href: "https://" + solitudes.System.Config().Site.Domain + siteurl.ArticlePath(articles[i].Slug)},
			Author:      &feeds.Author{Name: authorName},
			Description: description,
			Content:     model.ResolveHTMLLinks(body, articleReference(&articles[i]), "", ""),
			Created:     articles[i].CreatedAt,
			Updated:     articles[i].UpdatedAt,
		})
	}

	return items
}

func tags(writer http.ResponseWriter, httpRequest *http.Request) error {
	if f := subscriptionFor(httpRequest); f.Format != "" && !strings.HasSuffix(requestPath(httpRequest), "/") && routeParam(httpRequest, "page") == "" {
		return readSubscription(writer, httpRequest, f)
	}
	tag, err := url.PathUnescape(routeParam(httpRequest, "tag"))
	if err != nil || !validTagParam(tag) {
		return page404(writer, httpRequest)
	}
	page, err := listPage(routeParam(httpRequest, "page"))
	if err != nil {
		return err
	}
	var articles []model.Article
	pg, err := pagination.Paging(&pagination.Param{
		DB:      readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest), accessNoticeFor(writer, httpRequest)).Preload("Author").Where("tags @> ARRAY[?]::varchar[]", tag),
		Page:    int(page),
		Limit:   20,
		OrderBy: []string{"created_at DESC, id DESC"},
	}, &articles)
	if err != nil {
		return err
	}
	if pg.TotalRecord == 0 || pg.Page > pg.TotalPage {
		return page404(writer, httpRequest)
	}
	if err := model.AggregateBookCounts(readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest)), articles); err != nil {
		return err
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	if err := loadNoteInteractions(solitudes.System.DB, articles); err != nil {
		return err
	}
	return renderPage(writer, httpRequest, http.StatusOK, "site/posts", injectSiteData(writer, httpRequest, viewData{
		"title":        tr.T("articles_in", tag),
		"desc":         tr.T("posts_with_tag", tag),
		"what":         "tags",
		"navigation":   archiveNavigation(writer, httpRequest, "/tags/"+url.PathEscape(tag)+"/", pg),
		"archive_base": "/tags/" + url.PathEscape(tag) + "/",
		"tag":          tag,
		"articles":     listArticleByYear(articles),
		"page":         pg,
		"noindex":      page > 1,
	}))
}

func listArticleByYear(as []model.Article) [][]model.Article {
	loadListMentionProfiles(solitudes.System.DB, as, true)
	var listed [][]model.Article
	var lastYear int
	var listItem []model.Article
	for _, article := range as {
		currentYear := article.CreatedAt.Year()
		if currentYear != lastYear {
			if len(listItem) > 0 {
				listed = append(listed, listItem)
				listItem = make([]model.Article, 0)
			}
			lastYear = currentYear
		}
		listItem = append(listItem, article)
	}
	if len(listItem) > 0 {
		listed = append(listed, listItem)
	}
	return listed
}

// bookArchive narrows articles to books: the starting points of a series,
// not their parts (a part is a book inside a book).
func bookArchive(db *gorm.DB) *gorm.DB {
	// A part is stored as is_book=true with book_refer pointing at its parent
	// book. Filtering on is_book alone listed every part as a separate book.
	return db.Where("is_book is true AND book_refer IS NULL")
}
