package router

import (
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/pagination"
	"github.com/naiba/solitudes/pkg/translator"
)

const (
	webmentionFilterAll     = "all"
	webmentionFilterVisible = "visible"
	webmentionFilterHidden  = "hidden"
	webmentionFilterPending = "pending"
)

// webmentionsPage lists received Webmentions for moderation. Hiding keeps the
// row, so a source that notifies again cannot bring a hidden response back.
func webmentionsPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	type condition struct {
		query string
		args  []any
	}
	filters := map[string]condition{
		webmentionFilterVisible: {"status = ? AND is_spam = ?", []any{model.WebmentionVerified, false}},
		webmentionFilterHidden:  {"is_spam = ?", []any{true}},
		webmentionFilterPending: {"status = ? AND is_spam = ?", []any{model.WebmentionPending, false}},
	}
	filter := queryValue(httpRequest, "status")
	if _, ok := filters[filter]; !ok {
		filter = webmentionFilterAll
	}
	counts := map[string]int64{}
	for name, where := range filters {
		var count int64
		if err := solitudes.System.DB.Model(&model.Webmention{}).Where(where.query, where.args...).Count(&count).Error; err != nil {
			return fmt.Errorf("count webmentions: %w", err)
		}
		counts[name] = count
	}
	db := solitudes.System.DB.Preload("Article")
	if where, ok := filters[filter]; ok {
		db = db.Where(where.query, where.args...)
	}
	var mentions []model.Webmention
	pg, err := pagination.Paging(&pagination.Param{DB: db, Page: int(page), Limit: 20, OrderBy: []string{"created_at DESC, id DESC"}}, &mentions)
	if err != nil {
		return err
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	return renderPage(writer, httpRequest, http.StatusOK, "admin/webmentions", injectSiteData(writer, httpRequest, viewData{
		"title":         tr.T("manage_webmentions"),
		"webmentions":   mentions,
		"page":          pg,
		"status":        filter,
		"visible_count": counts[webmentionFilterVisible],
		"hidden_count":  counts[webmentionFilterHidden],
		"pending_count": counts[webmentionFilterPending],
		"total_count":   counts[webmentionFilterVisible] + counts[webmentionFilterHidden] + counts[webmentionFilterPending],
	}))
}

// moderateWebmention hides, shows or re-verifies one mention. Deleting is
// separate: a deleted mention returns if its source notifies again.
func moderateWebmention(writer http.ResponseWriter, httpRequest *http.Request) error {
	updates := map[string]map[string]any{
		"hide":    {"is_spam": true},
		"show":    {"is_spam": false},
		"recheck": {"needs_check": true, "attempts": 0, "next_check_at": time.Now()},
	}[routeParam(httpRequest, "action")]
	if updates == nil {
		return newHTTPError(http.StatusNotFound)
	}
	id, err := uuid.Parse(routeParam(httpRequest, "id"))
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	result := solitudes.System.DB.Model(&model.Webmention{}).Where("id = ?", id.String()).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return newHTTPError(http.StatusNotFound)
	}
	if routeParam(httpRequest, "action") == "recheck" {
		wakeWebmentionWorker()
	}
	return writeStatus(writer, http.StatusNoContent)
}

func deleteWebmention(writer http.ResponseWriter, httpRequest *http.Request) error {
	id, err := uuid.Parse(routeParam(httpRequest, "id"))
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	result := solitudes.System.DB.Where("id = ?", id.String()).Delete(&model.Webmention{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return newHTTPError(http.StatusNotFound)
	}
	return writeStatus(writer, http.StatusNoContent)
}
