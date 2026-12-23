package router

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/content"
	"github.com/naiba/solitudes/pkg/siteurl"
)

func loadArticleRevision(db *gorm.DB, latest model.Article, version uint) (model.Article, error) {
	if version == latest.Version {
		return latest, nil
	}
	var history model.ArticleHistory
	if err := db.Where("article_id = ? AND version = ?", latest.ID, version).Take(&history).Error; err != nil {
		return model.Article{}, err
	}
	latest.NewVersion = latest.Version
	latest.GeneratedNoteTitle = history.GeneratedNoteTitle
	latest.ContentWarning = history.ContentWarning
	latest.Version, latest.Title, latest.Content = history.Version, history.Title, history.Content
	latest.CreatedAt, latest.UpdatedAt = history.CreatedAt, history.UpdatedAt
	latest.UpdatedByID, latest.UpdatedBy = history.UpdatedByID, model.Account{}
	if latest.UpdatedByID != nil {
		if err := db.Take(&latest.UpdatedBy, "id = ?", *latest.UpdatedByID).Error; err != nil {
			return model.Article{}, err
		}
	}
	return latest, nil
}

func comparisonBody(a model.Article) (string, bool) {
	if !a.IsShortPost() {
		return mdRender(a.GetIndexID(), a.Content), false
	}
	// A diff may split one spoiler across several rows. Fold the comparison
	// as a whole if either authorized revision contains hidden text.
	body, spoiler := renderNote(a.GetIndexID(), a.Content, "")
	return body, spoiler || a.ContentWarning != ""
}

func articleCompare(writer http.ResponseWriter, httpRequest *http.Request) error {
	// Personalized fragments must never be shared through caches or indexed.
	writer.Header().Set("Cache-Control", "private, no-store")
	writer.Header().Set("X-Robots-Tag", "noindex, follow")
	slug, err := siteurl.DecodeArticleSlug(routeParam(httpRequest, "slug"))
	if err != nil {
		return page404(writer, httpRequest)
	}
	var latest model.Article
	if err := solitudes.System.DB.Preload("Author").Preload("UpdatedBy").Where("slug = ?", slug).Take(&latest).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return page404(writer, httpRequest)
		}
		return err
	}
	if !canReadArticle(currentAccount(writer, httpRequest), &latest) {
		return page404(writer, httpRequest)
	}
	if !latest.Public() {
		writer.Header().Set("X-Robots-Tag", "noindex, nofollow")
	}
	if routeParam(httpRequest, "versions") == "" {
		from, to := queryValue(httpRequest, "from"), queryValue(httpRequest, "to")
		if from == "" && to == "" {
			if latest.Version < 2 {
				return page404(writer, httpRequest)
			}
			from, to = strconv.FormatUint(uint64(latest.Version-1), 10), strconv.FormatUint(uint64(latest.Version), 10)
		}
		if _, ok := parseArticleVersion("v"+from, latest.Version); !ok {
			return page404(writer, httpRequest)
		}
		if _, ok := parseArticleVersion("v"+to, latest.Version); !ok {
			return page404(writer, httpRequest)
		}
		return redirectResponse(writer, httpRequest, siteurl.ArticlePath(latest.Slug)+"/compare/v"+from+"...v"+to, http.StatusSeeOther)
	}
	pair := strings.Split(routeParam(httpRequest, "versions"), "...")
	if len(pair) != 2 {
		return page404(writer, httpRequest)
	}
	from, ok := parseArticleVersion(pair[0], latest.Version)
	if !ok {
		return page404(writer, httpRequest)
	}
	to, ok := parseArticleVersion(pair[1], latest.Version)
	if !ok {
		return page404(writer, httpRequest)
	}
	db := solitudes.System.DB.WithContext(httpRequest.Context())
	before, err := loadArticleRevision(db, latest, from)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return page404(writer, httpRequest)
	}
	if err != nil {
		return err
	}
	after, err := loadArticleRevision(db, latest, to)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return page404(writer, httpRequest)
	}
	if err != nil {
		return err
	}
	// Apply each revision's own fragment policy BEFORE rendering or comparison.
	if len(before.Content) > content.MaxDiffBytes || len(after.Content) > content.MaxDiffBytes {
		return newHTTPError(http.StatusRequestEntityTooLarge)
	}
	before.Content = before.ContentFor(currentAccount(writer, httpRequest), accessNoticeFor(writer, httpRequest))
	after.Content = after.ContentFor(currentAccount(writer, httpRequest), accessNoticeFor(writer, httpRequest))
	beforeHTML, foldBefore := comparisonBody(before)
	afterHTML, foldAfter := comparisonBody(after)
	rows, err := content.CompareHTML(beforeHTML, afterHTML)
	if errors.Is(err, content.ErrDiffTooLarge) {
		return newHTTPError(http.StatusRequestEntityTooLarge)
	}
	if err != nil {
		return err
	}
	changed := before.Title != after.Title || before.ContentWarning != after.ContentWarning || foldBefore != foldAfter
	for _, row := range rows {
		changed = changed || row.Kind != "same"
	}
	// Templates get revision metadata and sanitized changes, never another
	// path to raw source or the latest article's unfiltered fragments.
	latest.Content, before.Content, after.Content = "", "", ""
	// The chapter's section, like its breadcrumb, depends on whether the
	// reader can see the book. Do not infer that from BookRefer alone.
	relatedBook(&latest, currentAccount(writer, httpRequest))
	data := viewData{
		"title": fmt.Sprintf("%s · v%d ↔ v%d", latest.Title, from, to), "noindex": true,
		"article": latest, "before": before, "after": after, "changes": rows, "changed": changed,
		"comparison": true, "foldChanges": foldBefore || foldAfter,
	}
	if latest.Public() {
		data["canonical_path"] = siteurl.ArticlePath(latest.Slug)
	}
	return renderPage(writer, httpRequest, http.StatusOK, "site/article_compare", injectSiteData(writer, httpRequest, data))
}
