package router

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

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
	// Verified responses held while comments are closed are still awaiting publication.
	filters := map[string]condition{
		webmentionFilterVisible: {"status = ? AND NOT held_while_closed AND is_spam = ?", []any{model.WebmentionVerified, false}},
		webmentionFilterHidden:  {"is_spam = ?", []any{true}},
		webmentionFilterPending: {"(status = ? OR held_while_closed) AND is_spam = ?", []any{model.WebmentionPending, false}},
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
		"navigation":    paginatorNavigation(writer, httpRequest, "page", pg, ""),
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
	action := routeParam(httpRequest, "action")
	var record moderationRecord
	if action != "recheck" {
		record = auditModeration(writer, httpRequest, "webmention."+action, routeParam(httpRequest, "id"), "")
	}
	if err := moderateWebmentionByID(routeParam(httpRequest, "id"), action, record); err != nil && !errors.Is(err, errBatchUnchanged) {
		return err
	}
	finishModeration(httpRequest)
	return writeStatus(writer, http.StatusNoContent)
}

// moderateWebmentionByID hides, shows or re-verifies one response; record
// is the audit record of hiding or showing it, written with the change
// (see moderationRecord). errBatchUnchanged when it already was so.
func moderateWebmentionByID(rawID, action string, record moderationRecord) error {
	// A like or boost from the fediverse is stored with the Webmentions
	// but has no page to fetch: its source is an activity id. Checked as
	// a page, it was always dropped, by a click on "recheck" or by anyone
	// posting a Webmention with its source and target.
	switch action {
	case "recheck":
		return updateByUUID(&model.Webmention{}, rawID, webmentionRecheck(), wakeWebmentionWorker, "remote_actor_id = ''")
	case "hide", "show":
	default:
		return newHTTPError(http.StatusNotFound)
	}
	id, err := uuid.Parse(rawID)
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	hidden := action == "hide"
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// Changed only from the other state: hiding a hidden response
		// was recorded as a change that never was.
		if err := lockWebmentionArticle(tx, id.String()); err != nil {
			return err
		}
		var mention model.Webmention
		result := tx.Model(&mention).Clauses(clause.Returning{}).Where("id = ? AND is_spam = ?", id.String(), !hidden).Update("is_spam", hidden)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			var count int64
			if err := tx.Model(&model.Webmention{}).Where("id = ?", id.String()).Count(&count).Error; err != nil {
				return err
			}
			if count == 0 {
				return newHTTPError(http.StatusNotFound)
			}
			return errBatchUnchanged
		}
		if err := syncModeratedWebmention(tx, &mention, !hidden); err != nil {
			return err
		}
		return record.writeIn(tx)
	})
}

func deleteWebmention(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := deleteWebmentionByID(routeParam(httpRequest, "id"), auditModeration(writer, httpRequest, "webmention.delete", routeParam(httpRequest, "id"), "")); err != nil {
		return err
	}
	return writeStatus(writer, http.StatusNoContent)
}

// deleteWebmentionByID deletes a response, and its author's picture from
// the image cache unless something else shows it: deleted through
// deleteByUUID, the picture stayed cached. record is its audit record,
// written with it (see moderationRecord).
func deleteWebmentionByID(rawID string, record moderationRecord) error {
	id, err := uuid.Parse(rawID)
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	var mention model.Webmention
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockWebmentionArticle(tx, id.String()); err != nil {
			return err
		}
		if err := tx.Raw("DELETE FROM webmentions WHERE id = ? RETURNING id, article_id, type, author_photo", id.String()).Scan(&mention).Error; err != nil {
			return err
		}
		if mention.ID == "" {
			return newHTTPError(http.StatusNotFound)
		}
		if err := syncModeratedWebmention(tx, &mention, false); err != nil {
			return err
		}
		return record.writeIn(tx)
	}); err != nil {
		return err
	}
	forgetCachedImages([]string{mention.AuthorPhoto})
	return nil
}

// Take the same lock order as verification and replies: article, then response.
func lockWebmentionArticle(tx *gorm.DB, id string) error {
	return tx.Exec("SELECT id FROM articles WHERE id=(SELECT article_id FROM webmentions WHERE id=?) FOR UPDATE", id).Error
}

func syncModeratedWebmention(tx *gorm.DB, mention *model.Webmention, publish bool) error {
	if mention.Type == "reply" {
		if err := recountArticleComments(tx, mention.ArticleID); err != nil {
			return err
		}
	}
	return syncWebmentionReplies(tx, "comments.webmention_id=?", mention.ID, publish)
}

// updateByUUID updates one row named by a UUID; a missing row, or one
// outside the conditions, is 404.
func updateByUUID(row any, rawID string, updates map[string]any, after func(), conditions ...string) error {
	id, err := uuid.Parse(rawID)
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	query := solitudes.System.DB.Model(row).Where("id = ?", id.String())
	for _, condition := range conditions {
		query = query.Where(condition)
	}
	result := query.Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return newHTTPError(http.StatusNotFound)
	}
	if after != nil {
		after()
	}
	return nil
}

// deleteByUUID deletes one row named by a UUID; a missing row is 404.
func deleteByUUID(row any, rawID string) error {
	id, err := uuid.Parse(rawID)
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	result := solitudes.System.DB.Where("id = ?", id.String()).Delete(row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return newHTTPError(http.StatusNotFound)
	}
	return nil
}

// outgoingWebmentionsPage lists the notifications this site sent to the
// sites its articles link to, with what each answered.
func outgoingWebmentionsPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	statuses := []string{model.OutgoingWebmentionPending, model.OutgoingWebmentionSent, model.OutgoingWebmentionNoEndpoint, model.OutgoingWebmentionFailed}
	filter := queryValue(httpRequest, "status")
	counts := map[string]int64{}
	var total int64
	for _, status := range statuses {
		var count int64
		if err := solitudes.System.DB.Model(&model.OutgoingWebmention{}).Where("status = ?", status).Count(&count).Error; err != nil {
			return fmt.Errorf("count outgoing webmentions: %w", err)
		}
		counts[status] = count
		total += count
	}
	db := solitudes.System.DB.Table("outgoing_webmentions AS o").Joins("LEFT JOIN articles AS a ON a.id = o.article_id")
	listed := total
	if _, ok := counts[filter]; ok {
		db = db.Where("o.status = ?", filter)
		listed = counts[filter]
	} else {
		filter = webmentionFilterAll
	}
	type outgoingView struct {
		model.OutgoingWebmention
		ArticleTitle string
		ArticleSlug  string
	}
	var rows []outgoingView
	if err := db.Select("o.*, COALESCE(a.title, '') AS article_title, COALESCE(a.slug, '') AS article_slug").
		Order("o.updated_at DESC, o.id").Limit(20).Offset((page - 1) * 20).Scan(&rows).Error; err != nil {
		return err
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	writer.Header().Set("Cache-Control", "private, no-store")
	return renderPage(writer, httpRequest, http.StatusOK, "admin/webmentions_outgoing", injectSiteData(writer, httpRequest, viewData{
		"title":      tr.T("outgoing_webmentions"),
		"rows":       rows,
		"status":     filter,
		"counts":     counts,
		"total":      total,
		"enabled":    webmentionEnabled(),
		"navigation": countedNavigation(writer, httpRequest, "page", page, listed, 20, ""),
	}))
}

// resendOutgoingWebmention queues one notification again from the first
// attempt, whatever its last result was. Queue upkeep is not audited.
func resendOutgoingWebmention(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := resendOutgoingWebmentionByID(routeParam(httpRequest, "id")); err != nil {
		return err
	}
	auditRoutine(httpRequest)
	return writeStatus(writer, http.StatusNoContent)
}

func resendOutgoingWebmentionByID(rawID string) error {
	return updateByUUID(&model.OutgoingWebmention{}, rawID, outgoingWebmentionRestart(), wakeOutgoingWebmentionWorker)
}

func deleteOutgoingWebmention(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := deleteByUUID(&model.OutgoingWebmention{}, routeParam(httpRequest, "id")); err != nil {
		return err
	}
	auditRoutine(httpRequest)
	return writeStatus(writer, http.StatusNoContent)
}
