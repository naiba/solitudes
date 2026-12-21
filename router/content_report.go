package router

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/translator"
)

func reportText(raw string) (string, error) {
	// Accept paragraph breaks from a textarea. Count characters after normalizing CRLF.
	text := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if model.ValidText(text) != text || utf8.RuneCountInString(text) > 1000 {
		return "", newHTTPError(400)
	}
	return text, nil
}

func submitContentReport(w http.ResponseWriter, r *http.Request) error {
	id, err := uuid.Parse(formValue(r, "id"))
	if err != nil || id == uuid.Nil {
		return newHTTPError(400)
	}
	reason, err := reportText(formValue(r, "reason"))
	if err != nil || reason == "" {
		return newHTTPError(400)
	}
	report := model.ContentReport{Kind: formValue(r, "kind"), TargetID: id.String(), ReporterID: currentAccount(w, r).ID, Reason: reason}
	status := http.StatusCreated
	err = solitudes.System.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := checkReportTarget(tx, &report, formValue(r, "generation")); err != nil {
			return err
		}
		// A double click must never overwrite the first reason. A new incident
		// after resolution gets its own record, even for the same reader.
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&report)
		if result.RowsAffected == 0 {
			status = http.StatusOK
		}
		return result.Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return newHTTPError(404)
	}
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	return nil
}

// A fetched reply only has a public page within a member's conversation.
// Use the same rule for submissions and for links after a parent is removed.
const reportCommentPage = `(comments.article_id IS NOT NULL OR
    (comments.remote_post_id IS NOT NULL AND (comments.account_id IS NOT NULL OR EXISTS (
        WITH RECURSIVE parents AS (
            SELECT reply_to, account_id FROM comments c
            WHERE c.id=comments.reply_to AND c.remote_post_id=comments.remote_post_id
            UNION
            SELECT c.reply_to, c.account_id FROM comments c JOIN parents p ON p.reply_to=c.id
            WHERE c.remote_post_id=comments.remote_post_id
        ) SELECT 1 FROM parents WHERE account_id IS NOT NULL
    ))))`

// Only visible targets have report actions. Never accept a title, link or
// author from the form. Closing a discussion does not hide its existing posts.
func checkReportTarget(tx *gorm.DB, report *model.ContentReport, rawGeneration string) error {
	id := report.TargetID
	var owner *string
	switch report.Kind {
	case "user":
		var profile model.Account
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id").Take(&profile, "id=? AND disabled_at IS NULL", id).Error; err != nil {
			return err
		}
		owner = &profile.ID
	case "article", "note":
		generation, err := strconv.Atoi(rawGeneration)
		if err != nil || generation < 0 {
			return newHTTPError(400)
		}
		a, err := readPreparedArticle(tx, id, true)
		if err != nil {
			return err
		}
		if a == nil || !federatesAsArticle(a) || a.FederationGeneration != generation || a.IsShortPost() != (report.Kind == "note") {
			return gorm.ErrRecordNotFound
		}
		owner = a.AuthorID
	case "comment":
		// Read the parent first to lock articles before comments, as moderation does.
		var ref model.Comment
		if err := tx.Select("article_id", "remote_post_id").Take(&ref, "id=?", id).Error; err != nil {
			return err
		}
		q := tx.Clauses(lockForUpdate).Where("NOT private AND NOT is_spam AND NOT held_while_closed")
		if ref.ArticleID != nil {
			a, err := readPreparedArticle(tx, *ref.ArticleID, true)
			if err != nil {
				return err
			}
			if a == nil || !a.Public() {
				return gorm.ErrRecordNotFound
			}
			q = q.Where("article_id=?", a.ID)
		} else if ref.RemotePostID != nil {
			q = q.Where("remote_post_id=? AND article_id IS NULL", *ref.RemotePostID)
		} else {
			return gorm.ErrRecordNotFound
		}
		var c model.Comment
		if err := q.Where(reportCommentPage).Take(&c, "id=?", id).Error; err != nil {
			return err
		}
		if visible, err := visibleCommentAncestors(tx, &c); err != nil {
			return err
		} else if !visible {
			return gorm.ErrRecordNotFound
		}
		owner = c.AccountID
	default:
		return newHTTPError(400)
	}
	if owner != nil && *owner == report.ReporterID {
		return newHTTPError(403)
	}
	return nil
}

type reportRecord struct {
	model.ContentReport
	Reporter, Moderator, Title, Slug, Nickname string
	Username                                   *string
	Remote, GeneratedNoteTitle                 bool
	PublishedAt                                *time.Time
}

func (item reportRecord) Link() string {
	if item.Kind == "user" && item.Nickname != "" {
		return profilePath(&model.Account{ID: item.TargetID, Username: item.Username})
	}
	if item.Remote {
		return "/replies/" + item.TargetID
	}
	if item.Slug == "" {
		return ""
	}
	link := siteurl.ArticlePath(item.Slug)
	if item.Kind == "comment" {
		link += "?thread=" + item.TargetID + "#comment-" + item.TargetID
	}
	return link
}

func contentReports(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	page, err := listPage(queryValue(r, "page"))
	if err != nil {
		return err
	}
	status := queryValue(r, "status")
	if status == "" {
		status = "pending"
	}
	if status != "pending" && status != "resolved" {
		return newHTTPError(400)
	}
	db := solitudes.System.DB.WithContext(r.Context())
	var counts struct{ Pending, Resolved int64 }
	if err := db.Model(&model.ContentReport{}).Select("count(*) FILTER(WHERE resolved_at IS NULL) AS pending,count(resolved_at) AS resolved").Scan(&counts).Error; err != nil {
		return err
	}
	const size = 20
	query := db.Table("content_reports AS reports")
	total := counts.Pending
	order := "reports.created_at, reports.id"
	if status == "resolved" {
		query = query.Where("resolved_at IS NOT NULL")
		total = counts.Resolved
		order = "reports.resolved_at DESC, reports.id"
	} else {
		query = query.Where("resolved_at IS NULL")
	}
	last := max(1, int((total+size-1)/size))
	page = min(page, last)
	// Page before joining. Deleted targets and hidden threads keep their
	// original reports, but no title, excerpt or stale link is returned.
	var items []reportRecord
	err = db.Table("(?) AS reports", query.Order(order).Offset((page-1)*size).Limit(size)).
		Select(`reports.*, reporter.nickname AS reporter, moderator.nickname AS moderator,
    profile.nickname,profile.username, a.slug,a.title,a.generated_note_title,a.created_at AS published_at,
    comments.remote_post_id IS NOT NULL AS remote`).
		Joins("LEFT JOIN accounts reporter ON reporter.id=reports.reporter_id").
		Joins("LEFT JOIN accounts moderator ON moderator.id=reports.resolved_by").
		Joins("LEFT JOIN accounts profile ON reports.kind='user' AND profile.id=reports.target_id AND profile.disabled_at IS NULL").
		Joins("LEFT JOIN comments ON reports.kind='comment' AND comments.id=reports.target_id AND " + publicCommentCondition + " AND " + reportCommentPage + " AND NOT " + hiddenPostBranch("comments.remote_post_id")).
		Joins(`LEFT JOIN articles a ON a.visibility='public' AND a.id=CASE WHEN reports.kind IN ('article','note') THEN reports.target_id ELSE comments.article_id END`).
		Order(order).Scan(&items).Error
	if err != nil {
		return err
	}
	tr := requestValue(r, solitudes.CtxTranslator).(*translator.Translator)
	for i := range items {
		item := &items[i]
		if item.PublishedAt != nil && (item.Title == "" || item.GeneratedNoteTitle) {
			item.Title = item.PublishedAt.Format("2006-01-02 15:04")
		}
	}
	return renderPage(w, r, 200, "admin/reports", injectSiteData(w, r, viewData{
		"title": tr.T("article_reports"), "reports": items, "status": status, "pending_reports": counts.Pending, "resolved": counts.Resolved,
		"navigation": countedNavigation(w, r, "page", page, total, size, ""),
	}))
}

func resolveContentReport(w http.ResponseWriter, r *http.Request) error {
	id, result := formValue(r, "id"), formValue(r, "result")
	note, err := reportText(formValue(r, "note"))
	if uuid.Validate(id) != nil || err != nil || result != "handled" && result != "dismissed" {
		return newHTTPError(400)
	}
	page, err := listPage(formValue(r, "page"))
	if err != nil {
		return err
	}
	admin := currentAccount(w, r)
	err = solitudes.System.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if _, err := batchOperator(tx, admin.ID, false, true); err != nil {
			return err
		}
		// Two moderators may open the same item. Only the first decision wins.
		change := tx.Model(&model.ContentReport{}).Where("id=? AND resolved_at IS NULL", id).Updates(map[string]any{
			"resolved_at": time.Now(), "resolved_by": admin.ID, "result": result, "note": note,
		})
		if change.Error != nil {
			return change.Error
		}
		if change.RowsAffected != 1 {
			return newHTTPError(409)
		}
		return auditModeration(w, r, "report.resolve", id, result).writeIn(tx)
	})
	if err != nil {
		return err
	}
	path := "/admin/reports"
	if page > 1 {
		path += "?page=" + strconv.Itoa(page)
	}
	return redirectResponse(w, r, path, 303)
}
