package router

import (
	"errors"
	"fmt"
	"github.com/google/uuid"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/88250/lute/ast"
	"github.com/88250/lute/parse"
	"golang.org/x/net/html"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/content"
	"github.com/naiba/solitudes/pkg/pagination"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/translator"
)

func manageArticle(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := requirePublishRole(writer, httpRequest); err != nil {
		return err
	}
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	var as []model.Article
	db := solitudes.System.DB
	var filterAuthor *model.Account
	// The same author can open both lists. Keep the title tied to the
	// query scope even when an administrator filters by a single author.
	account := currentAccount(writer, httpRequest)
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	title := tr.T("site_articles")
	if account != nil && (isPersonalPath(requestPath(httpRequest)) || !account.Role.IsAdmin()) {
		title = tr.T("my_articles")
		db = db.Where("author_id = ?", account.ID)
	} else if id := queryValue(httpRequest, "author"); id != "" {
		// Administrators can narrow the list to one author, to review a user.
		if _, err := uuid.Parse(id); err != nil {
			return newHTTPError(http.StatusBadRequest)
		}
		filterAuthor = &model.Account{}
		if err := solitudes.System.DB.Select("id, nickname").Take(filterAuthor, "id = ?", id).Error; err != nil {
			return newHTTPError(http.StatusNotFound)
		}
		db = db.Where("author_id = ?", id)
	}
	pg, err := pagination.Paging(&pagination.Param{
		DB:      db.Preload("Author"),
		Page:    int(page),
		Limit:   20,
		OrderBy: []string{"created_at DESC, id DESC"},
	}, &as)
	if err != nil {
		return err
	}
	if err := model.AggregateBookCounts(readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest)), as); err != nil {
		return err
	}
	return renderPage(writer, httpRequest, http.StatusOK, "admin/articles", injectSiteData(writer, httpRequest, viewData{
		"title":         title,
		"articles":      as,
		"page":          pg,
		"navigation":    paginatorNavigation(writer, httpRequest, "page", pg, ""),
		"filter_author": filterAuthor,
	}))
}

// Quick posts share the article submission path and its permission checks.
// Loading the dashboard no longer needs to initialize an editor.
func quickNotePage(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := requirePublishRole(writer, httpRequest); err != nil {
		return err
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	return renderPage(writer, httpRequest, http.StatusOK, "admin/note", injectSiteData(writer, httpRequest, viewData{
		"title": tr.T("quick_note_publish"),
	}))
}

func publish(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := requirePublishRole(writer, httpRequest); err != nil {
		return err
	}
	id := queryValue(httpRequest, "id")
	var article model.Article
	if id != "" {
		if err := solitudes.System.DB.Take(&article, "id = ?", id).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("failed to fetch article for editing: %w", err)
		}
		if !mayEditArticle(currentAccount(writer, httpRequest), &article) {
			return newHTTPError(http.StatusNotFound)
		}
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	return renderPage(writer, httpRequest, http.StatusOK, "admin/publish", injectSiteData(writer, httpRequest, viewData{
		"title":     tr.T("publish_article"),
		"templates": solitudes.Templates,
		"article":   article,
	}))
}

func deleteArticle(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := requirePublishRole(writer, httpRequest); err != nil {
		return err
	}
	// Audit targets must be canonical even when PostgreSQL accepts braces.
	parsed, err := uuid.Parse(queryValue(httpRequest, "id"))
	if err != nil {
		return newHTTPError(http.StatusBadRequest)
	}
	id := parsed.String()
	requestValue(httpRequest, "audit_target", id)
	// The record is written in the deletion's transaction (see
	// moderationRecord): left to the audit middleware after the commit, a
	// failed record left the article deleted with nobody to answer for it.
	return deleteArticleByID(currentAccount(writer, httpRequest), id, auditModeration(writer, httpRequest, "article.delete", id, ""))
}

// deleteArticleByID deletes an article the account may edit, with its
// history, comments and redirects, and withdraws it from other sites.
// What it sends is prepared from the article and its comments as read,
// checked again, locked, in the deletion (see preparedState), and
// prepared again when they changed meanwhile.
//
// record, when not nil, is the audit record of a moderator's deletion,
// written with it (see moderationRecord).
func deleteArticleByID(account *model.Account, id string, record moderationRecord) error {
	return untilUnchanged(func() error { return deleteArticleOnce(account, id, record) })
}

func deleteArticleOnce(account *model.Account, id string, record moderationRecord) error {
	var withdrawn model.Article
	if err := solitudes.System.DB.Take(&withdrawn, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return fmt.Errorf("failed to find article for deletion: %w", err)
	}
	var a model.Article
	if err := solitudes.System.DB.Select("id", "author_id").Preload("ArticleHistories").Take(&a, "id = ?", id).Error; err != nil {
		return fmt.Errorf("failed to find article for deletion: %w", err)
	}
	if !mayEditArticle(account, &a) {
		return newHTTPError(http.StatusNotFound)
	}
	var indexIDs []string
	var commentPictures []string
	// The ownership projection lacks Version and would evict revision zero.
	indexIDs = append(indexIDs, withdrawn.GetIndexID())
	// Built while the comments exist (the transaction deletes them), and
	// queued in the deletion's transaction (see articleChangeWork). Not
	// prepared (a read failed), the deletion waits: the article and its
	// comments would stay on other servers once gone from here.
	state, err := articleState(&withdrawn, federatesAsArticle(&withdrawn))
	if err != nil {
		log.Printf("delete article %s: %v", withdrawn.ID, err)
		return errArticleNotAnnounced
	}
	work, err := articleChangeWork(withdrawn, &model.Article{}, true)
	if err != nil {
		log.Printf("delete article %s: %v", withdrawn.ID, err)
		return errArticleNotAnnounced
	}
	// The editor can differ from the author. Lock both in the common order.
	work.dependsOn(state, &preparedState{accountID: account.ID, account: accountFingerprint(account)})
	work.record(record)
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockRedirectRules(tx); err != nil {
			return err
		}
		if err := work.confirm(tx); err != nil {
			return err
		}
		if err := withdrawArticleShares(tx, work, &withdrawn); err != nil {
			return err
		}
		if err := tx.Where("article_id = ?", a.ID).Delete(&model.RedirectRule{}).Error; err != nil {
			return fmt.Errorf("delete article redirects: %w", err)
		}
		// Comments and history go before the article: both reference it
		// (fk_articles_comments, fk_articles_article_histories), and deleting
		// the article first failed for every article with comments or
		// revisions.
		var comments []model.Comment
		if err := tx.Select("id, content, markdown, remote_avatar").Where("article_id = ? AND (markdown = ? OR remote_avatar <> '')", a.ID, true).
			Find(&comments).Error; err != nil {
			return fmt.Errorf("failed to read article comments: %w", err)
		}
		for _, comment := range comments {
			// Their pictures leave the image cache once this is saved.
			commentPictures = append(commentPictures, commentImages(comment)...)
		}
		// So do the pictures of its responses' authors: the responses go
		// with the article (ON DELETE CASCADE), and their pictures stayed.
		var photos []string
		if err := tx.Model(&model.Webmention{}).Where("article_id = ? AND author_photo <> ''", a.ID).Distinct().Pluck("author_photo", &photos).Error; err != nil {
			return fmt.Errorf("failed to read article responses: %w", err)
		}
		commentPictures = append(commentPictures, photos...)
		// Queue withdrawals before deletion removes the comment IDs.
		if withdrawn.Public() {
			if err := syncWebmentionReplies(tx, "comments.article_id=?", a.ID, false); err != nil {
				return err
			}
		}
		if err := tx.Delete(&model.Comment{}, "article_id = ?", a.ID).Error; err != nil {
			return fmt.Errorf("failed to delete article comments: %w", err)
		}
		for _, history := range a.ArticleHistories {
			indexIDs = append(indexIDs, history.GetIndexID())
		}
		if err := tx.Delete(&model.ArticleHistory{}, "article_id = ?", a.ID).Error; err != nil {
			return fmt.Errorf("failed to delete article histories: %w", err)
		}
		if err := tx.Delete(&model.Article{}, "id = ?", a.ID).Error; err != nil {
			return fmt.Errorf("failed to delete article: %w", err)
		}
		return work.storeIn(tx)
	})

	if err != nil {
		return err
	}
	work.wake()
	forgetCachedImages(commentPictures)
	// delete full-text search data
	for _, indexID := range indexIDs {
		solitudes.System.Search.Delete(indexID)
	}
	return nil
}

// errArticleNotAnnounced answers a save or deletion whose announcement to
// other sites could not be prepared: nothing was changed, and the editor
// keeps the text.
var errArticleNotAnnounced = newHTTPError(http.StatusServiceUnavailable, "nothing was saved: what tells other sites about it could not be prepared; try again in a moment")

// errArticleChangedMeanwhile answers a save that another request overtook
// (see publishHandler): nothing was saved, and the editor keeps the text.
var errArticleChangedMeanwhile = newHTTPError(http.StatusConflict, "the article or its comments were changed meanwhile; nothing was saved, save again")

// articleChangeWork prepares what a save of an article tells other sites,
// to be queued in the save's transaction (see outgoingWork): a newly
// public article is created (with the comments withdrawn when it left the
// public), an edited public one updated, and one that left the public, or
// is deleted (deleted), withdrawn with its comments. The sites it links
// to, or linked to, get Webmentions. Queued after the save, with failures
// logged, an article published here could be missing everywhere else.
func articleChangeWork(before model.Article, after *model.Article, deleted bool) (*outgoingWork, error) {
	work := &outgoingWork{}
	// Whether it is (was) on other servers (see federatesAsArticle): an
	// article that became a page is withdrawn like one made private.
	wasPublic := before.ID != "" && federatesAsArticle(&before)
	nowPublic := federatesAsArticle(after)
	var withdrawn *model.Article
	switch {
	case deleted:
		// A public page deleted is not withdrawn from other servers (it
		// was never sent), but its Webmentions are, below.
		if wasPublic {
			withdrawn = &before
		}
	case nowPublic && !wasPublic:
		created, err := articleDelivery(after, "Create")
		if err != nil {
			return nil, err
		}
		work.deliver(created)
		if before.ID != "" {
			comments, err := republishedComments(after)
			if err != nil {
				return nil, err
			}
			for _, comment := range comments {
				work.deliver(comment)
			}
		}
	case nowPublic:
		after.FederationMentions = before.FederationMentions
		updated, err := articleDelivery(after, "Update")
		if err != nil {
			return nil, err
		}
		work.deliver(updated)
	case wasPublic:
		// Withdrawn under the ids other servers know: those of the
		// generation it had (the save took the next one, see
		// publishHandler), as the article it was (a page is never sent).
		gone := *after
		gone.OutgoingQuote = before.OutgoingQuote
		gone.FederationGeneration, gone.TemplateID = before.FederationGeneration, before.TemplateID
		withdrawn = &gone
	}
	if withdrawn != nil {
		work.withdrawnArticle = articleObjectIDOf(withdrawn)
		comments, err := articleCommentWithdrawals(withdrawn)
		if err != nil {
			return nil, err
		}
		for _, comment := range comments {
			work.deliver(comment)
		}
		deletion, err := articleDelivery(withdrawn, "Delete")
		if err != nil {
			return nil, err
		}
		work.deliver(deletion)
	}
	var notifications func(tx *gorm.DB) error
	var err error
	// Webmentions go for pages too: they follow the visibility alone.
	wasVisible := before.ID != "" && before.Public()
	switch {
	case deleted:
		if wasVisible {
			notifications, err = prepareArticleWebmentions(&before, true)
		}
	case after.Public():
		notifications, err = prepareArticleWebmentions(after, false)
	case wasVisible:
		// A simultaneous rename must not disclose the new private address.
		notifications, err = prepareArticleWebmentions(&before, true)
	}
	if err != nil {
		return nil, err
	}
	if notifications != nil {
		work.notify(notifications)
	}
	if !deleted && before.ID != "" && wasVisible != after.Public() {
		work.notify(func(tx *gorm.DB) error {
			return syncWebmentionReplies(tx, "comments.article_id=?", before.ID, after.Public())
		})
	}
	return work, nil
}

type publishArticle struct {
	ContentWarning string                  `form:"cw"`
	Audience       string                  `form:"audience"`
	ObjectType     string                  `form:"object_type"`
	PollChoices    string                  `form:"poll_choices"`
	PollDuration   string                  `form:"poll_duration"`
	PollUnit       string                  `form:"poll_unit"`
	PollMultiple   bool                    `form:"poll_multiple"`
	ClosePoll      bool                    `form:"close_poll"`
	ID             string                  `form:"id"`
	Title          string                  `form:"title"`
	Slug           string                  `form:"slug"`
	Content        string                  `form:"content"`
	Template       byte                    `form:"template"`
	Tags           string                  `form:"tags"`
	IsBook         bool                    `form:"is_book"`
	Visibility     model.ArticleVisibility `form:"visibility"`
	DisableComment bool                    `form:"disable_comment"`
	BookRefer      string                  `form:"book_refer"`
	NewVersion     uint                    `form:"new_version"`
}

// Publishing is available to editors and administrators in their own workspace.
func requirePublishRole(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	if account == nil || !account.Role.CanPublish() {
		return newHTTPError(http.StatusForbidden)
	}
	return nil
}

func publishHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	if account == nil || !account.Role.CanPublish() {
		return newHTTPError(http.StatusForbidden)
	}
	var pa publishArticle
	if err := decodeRequestBody(httpRequest, &pa); err != nil {
		return fmt.Errorf("failed to parse publish form: %w", err)
	}
	return saveArticle(writer, httpRequest, account, pa, nil)
}

func saveArticle(writer http.ResponseWriter, httpRequest *http.Request, account *model.Account, pa publishArticle, quote *model.OutgoingQuote) error {
	if pa.Visibility == "" {
		pa.Visibility = model.VisibilityPublic
	}
	if !pa.Visibility.Valid() {
		return newHTTPError(http.StatusBadRequest, "invalid article visibility")
	}
	if err := content.Validate(pa.Content); err != nil {
		return newHTTPError(http.StatusBadRequest, err.Error())
	}
	if err := validator.StructCtx(httpRequest.Context(), &pa); err != nil {
		return fmt.Errorf("validation failed: %w", err)
	}
	var bookRefer *string
	if pa.BookRefer != "" {
		bookRefer = &pa.BookRefer
	}
	if pa.ObjectType == "" {
		pa.ObjectType = model.ObjectArticle
	}
	// The public publisher cannot honor a follower snapshot or an unlisted URL.
	pa.ContentWarning = strings.TrimSpace(pa.ContentWarning)
	if (pa.Audience != "" && pa.Audience != model.AudiencePublic) || !validLibraryText(pa.ContentWarning, 300) {
		return newHTTPError(400, "invalid audience or content warning")
	}
	switch pa.ObjectType {
	case model.ObjectArticle:
		if pa.ContentWarning != "" {
			return newHTTPError(400, "content warnings require a short post")
		}
	case model.ObjectNote, model.ObjectQuestion:
		if err := content.ValidateSpoilers(pa.Content); err != nil {
			return newHTTPError(400, err.Error())
		}
		if pa.Template != solitudes.ArticleTemplateID || pa.IsBook || bookRefer != nil {
			return newHTTPError(400, "short posts cannot be pages, books or chapters")
		}
	default:
		return newHTTPError(400, "invalid publication type")
	}
	// edit article
	newArticle := &model.Article{
		AuthorID:       &account.ID,
		UpdatedByID:    &account.ID,
		ID:             pa.ID,
		Title:          strings.TrimSpace(pa.Title),
		Slug:           strings.TrimSpace(pa.Slug),
		Content:        clearNonUTF8Chars(pa.Content),
		ContentWarning: pa.ContentWarning,
		NewVersion:     pa.NewVersion,
		TemplateID:     pa.Template,
		IsBook:         pa.IsBook,
		Visibility:     pa.Visibility,
		DisableComment: pa.DisableComment,
		RawTags:        pa.Tags, ObjectType: pa.ObjectType,
		BookRefer: bookRefer,
		Version:   1,
	}

	// Reject tags that cannot be stored or opened through the tag archive
	// before preparing any delivery or saving a revision.
	newArticle.ParseTags()
	for _, tag := range newArticle.Tags {
		if !validTagParam(tag) {
			return newHTTPError(http.StatusBadRequest, "invalid tag name")
		}
	}
	if newArticle.IsShortPost() {
		if len(newArticle.Slug) == 0 {
			newArticle.Slug = time.Now().Format("20060102150405")
			newArticle.GeneratedNoteTitle = newArticle.TemplateID == solitudes.ArticleTemplateID && newArticle.Title == ""
		}
		if len(newArticle.Title) == 0 {
			newArticle.Title = newArticle.Slug
		}
	}

	// A valid URL segment is required before any lookup or write: otherwise a
	// reserved slug can publish an article hidden behind a system endpoint.
	if err := siteurl.ValidateArticleSlug(newArticle.Slug); err != nil {
		return newHTTPError(http.StatusBadRequest, err.Error())
	}

	if newArticle.ID == "" {
		var existed model.Article
		if err := solitudes.System.DB.Select("id, author_id").Order("created_at DESC").Take(&existed, "slug = ?", newArticle.Slug).Error; err == nil {
			// A new article must not take over an existing one. This used to
			// continue as an edit of the article that owns the slug: its text
			// was replaced, without a history entry, by someone who never
			// opened it. Editing goes through the article's ID.
			requestValue(httpRequest, "audit_reason", "article_slug_taken")
			return newHTTPError(http.StatusConflict, "an article with this slug already exists; open that article to edit it or choose another slug")
		}
	}

	originalArticle, err := fetchOriginArticle(newArticle)
	if err != nil {
		return fmt.Errorf("failed to fetch original article: %w", err)
	}
	if originalArticle.ID != "" {
		requestValue(httpRequest, "audit_target", originalArticle.ID)
		if !mayEditArticle(account, &originalArticle) {
			requestValue(httpRequest, "audit_reason", "article_owner_required")
			return newHTTPError(http.StatusForbidden)
		}
		newArticle.AuthorID = originalArticle.AuthorID
		newArticle.Pinned = originalArticle.Pinned && federatesAsArticle(newArticle)
	}
	if !account.Role.IsAdmin() && !editorContentAllowed(originalArticle.Content, newArticle.Content) {
		requestValue(httpRequest, "audit_reason", "privileged_markdown_rejected")
		return newHTTPError(http.StatusForbidden, "only administrators may add or change executable Markdown content or raw HTML")
	}

	// What the save tells other sites is prepared before its transaction
	// and queued in it (see articleChangeWork), from the article as it
	// will be saved and the one it replaces. Prepared inside, its reads
	// waited for a second connection while the save held one, and with
	// the pool in use they waited forever. A new article takes its id and
	// time now, as the activities name them; leaving the public, the
	// article takes the next generation (see below).
	if newArticle.ID == "" {
		// Base JSON poll deadlines on the same microsecond that PostgreSQL
		// will store in created_at, including for a five-minute poll.
		now := time.Now().Truncate(time.Microsecond)
		newArticle.ID, newArticle.CreatedAt, newArticle.UpdatedAt = uuid.NewString(), now, now
	}
	// Prepare and persist one revision at PostgreSQL precision. GORM's
	// later automatic timestamp could make a GET newer than the Update.
	newArticle.UpdatedAt = newArticle.UpdatedAt.Truncate(time.Microsecond)
	// A quote authorization belongs to one publication. Do not carry it
	// across a private edit and a subsequent republication.
	if quote != nil {
		newArticle.OutgoingQuote = *quote
	} else if originalArticle.Quote != "" && federatesAsArticle(newArticle) {
		if newArticle.ObjectType != model.ObjectNote {
			return newHTTPError(400, "a quote must remain a Note")
		}
		newArticle.OutgoingQuote = originalArticle.OutgoingQuote
	}
	// Vote names are the protocol identifiers. Editing or reordering the
	// choices would reassign votes and late replies to different answers.
	newArticle.NotePoll = originalArticle.NotePoll
	if newArticle.NotePoll != nil && newArticle.ObjectType != model.ObjectQuestion {
		return newHTTPError(400, "a poll must remain a Question")
	}
	if choices := strings.TrimSpace(pa.PollChoices); choices != "" || pa.PollMultiple || pa.PollDuration != "" || pa.PollUnit != "" {
		if originalArticle.ID != "" || newArticle.ObjectType != model.ObjectQuestion || !federatesAsArticle(newArticle) {
			return newHTTPError(400, "polls can only be added to new public short posts")
		}
		newArticle.NotePoll, err = newPoll(choices, pa.PollDuration, pa.PollUnit, pa.PollMultiple, newArticle.CreatedAt)
		if err != nil {
			return err
		}
	}
	if newArticle.ObjectType == model.ObjectQuestion && newArticle.NotePoll == nil {
		return newHTTPError(400, "a Question requires a poll")
	}
	if pa.ClosePoll {
		if originalArticle.NotePoll == nil || originalArticle.NotePoll.EndsAt != nil {
			return newHTTPError(400, "only an existing open-ended poll can be closed")
		}
		// Leave the previous revision unchanged while preparing its Update.
		closed := *originalArticle.NotePoll
		closed.EndsAt = &newArticle.UpdatedAt
		newArticle.NotePoll = &closed
	}
	planned := *newArticle
	// Prepared as saving prepares it: without its tags, parsed only when
	// the article was saved, a Create went out without hashtags and an
	// Update cleared those a server had.
	planned.ParseTags()
	if originalArticle.ID != "" && federatesAsArticle(&originalArticle) && !federatesAsArticle(newArticle) {
		planned.FederationGeneration = originalArticle.FederationGeneration + 1
	}
	// What it was prepared from is checked again, locked, in the save
	// (see preparedState): the article as read, and its published
	// comments when they are withdrawn or sent again with it.
	var state *preparedState
	if originalArticle.ID != "" {
		if state, err = articleState(&originalArticle, federatesAsArticle(&originalArticle) != federatesAsArticle(&planned)); err != nil {
			log.Printf("save article %s: %v", newArticle.ID, err)
			return errArticleNotAnnounced
		}
	}
	work, err := articleChangeWork(originalArticle, &planned, false)
	if err != nil {
		log.Printf("save article %s: %v", newArticle.ID, err)
		return errArticleNotAnnounced
	}
	localQuote := quote != nil && localQuoteReference(quote.Quote)
	if quote != nil && !localQuote {
		req, err := prepareQuoteRequest(httpRequest, account, *quote, articleObject(&planned))
		if err != nil {
			return err
		}
		work.deliver(req)
	}
	// The editor can differ from the author. Lock both in the common order.
	work.dependsOn(state, &preparedState{accountID: account.ID, account: accountFingerprint(account)})
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockRedirectRules(tx); err != nil {
			return err
		}
		// Another save in between changed what was prepared from (the
		// audience, the ids other servers know, the comments withdrawn or
		// sent again): sent as prepared, it would tell them the wrong
		// thing. The editor keeps the text and saves again.
		if err := work.confirm(tx); err != nil {
			if errors.Is(err, errChangedMeanwhile) {
				return errArticleChangedMeanwhile
			}
			return err
		}
		if quote != nil {
			if err := reserveOutgoing(tx, account, 1); err != nil {
				return err
			}
			if localQuote {
				if err := createLocalGrant(tx, account, newArticle); err != nil {
					return err
				}
			} else if _, err := checkQuote(tx, account, formValue(httpRequest, "quote"), quote); err != nil {
				return err
			}
		}
		if originalArticle.ID != "" {
			// Re-read under the same lock used by redirect management: concurrent
			// renames must register the actual previous slug, not a stale snapshot.
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&originalArticle, "id = ?", newArticle.ID).Error; err != nil {
				return err
			}
			if !mayEditArticle(account, &originalArticle) {
				return newHTTPError(http.StatusForbidden)
			}
			// A ballot may commit while an edit is preparing deliveries.
			// Keep the locked tally even when the body is saved as a new revision.
			if pa.ClosePoll {
				// Votes do not advance the article's updated_at. Never send a
				// final tally prepared before a concurrent ballot committed.
				if originalArticle.NotePoll == nil || !originalArticle.NotePoll.LastVote.Equal(newArticle.NotePoll.LastVote) {
					return errArticleChangedMeanwhile
				}
			} else {
				newArticle.NotePoll = originalArticle.NotePoll
			}
			// The editor sends the stored timestamp back with ordinary edits.
			// Changing the URL alone does not replace the title.
			if originalArticle.GeneratedNoteTitle && newArticle.Title == originalArticle.Title &&
				newArticle.TemplateID == solitudes.ArticleTemplateID && newArticle.IsShortPost() {
				newArticle.GeneratedNoteTitle = true
			}
			newArticle.Version = originalArticle.Version
			if pa.NewVersion == 1 {
				newArticle.Version++
			}
			newArticle.ReadNum, newArticle.CommentNum = originalArticle.ReadNum, originalArticle.CommentNum
			// Saved whole, the article kept generation 0 at its next edit:
			// published again, it took back the ids deleted elsewhere.
			newArticle.FederationGeneration = originalArticle.FederationGeneration
			// Leaving the public, it takes the next generation in this
			// save: deleted elsewhere under the ids of this one, the article
			// and its comments take new ones when published again (see
			// articleObjectIDOf). Counted up after the save, on its own, a
			// failed count left the old generation, and a save in between
			// published the article again under the ids just deleted.
			if federatesAsArticle(&originalArticle) && !federatesAsArticle(newArticle) {
				if err := withdrawArticleShares(tx, work, &originalArticle); err != nil {
					return err
				}
				newArticle.FederationGeneration++
			}
		}
		// Remember when comments closed: fediverse replies and Webmentions
		// that arrive later are held until comments open again.
		switch {
		case newArticle.DisableComment && originalArticle.DisableComment && originalArticle.CommentsClosedAt != nil:
			newArticle.CommentsClosedAt = originalArticle.CommentsClosedAt
		case newArticle.DisableComment:
			closedAt := time.Now()
			newArticle.CommentsClosedAt = &closedAt
		default:
			newArticle.CommentsClosedAt = nil
		}
		if pa.NewVersion == 1 && originalArticle.ID != "" {
			history := model.ArticleHistory{
				EditorID:           &account.ID,
				UpdatedByID:        originalArticle.UpdatedByID,
				UpdatedAt:          originalArticle.UpdatedAt,
				Title:              originalArticle.Title,
				GeneratedNoteTitle: originalArticle.GeneratedNoteTitle,
				Content:            originalArticle.Content,
				ContentWarning:     originalArticle.ContentWarning,
				Version:            originalArticle.Version,
				ArticleID:          originalArticle.ID,
				CreatedAt:          originalArticle.CreatedAt,
			}
			if err := tx.Create(&history).Error; err != nil {
				return fmt.Errorf("failed to create article history: %w", err)
			}
		}

		newArticle.FederationMentions = planned.FederationMentions
		newArticle.MentionRetries, newArticle.MentionNextAttemptAt, newArticle.MentionFailures = planned.MentionRetries, planned.MentionNextAttemptAt, planned.MentionFailures
		if err := tx.Session(&gorm.Session{NowFunc: func() time.Time { return planned.UpdatedAt }}).Save(&newArticle).Error; err != nil {
			return fmt.Errorf("failed to save article: %w", err)
		}
		if originalArticle.ID != "" && originalArticle.DisableComment && !newArticle.DisableComment {
			if err := reopenArticleComments(tx, newArticle.ID); err != nil {
				return fmt.Errorf("failed to reopen comments: %w", err)
			}
		}

		if err := syncArticleRedirects(tx, &originalArticle, newArticle); err != nil {
			return err
		}
		return work.storeIn(tx)
	})

	if err != nil {
		return err
	}
	// Index the committed tags and publication fields after the transaction.
	requestValue(httpRequest, "audit_target", newArticle.ID)
	numBefore, _ := solitudes.System.Search.DocCount()
	errIndex := solitudes.IndexArticle(newArticle)
	numAfter, _ := solitudes.System.Search.DocCount()
	log.Printf("Doc %s indexed %d --> %d %+v\n", newArticle.GetIndexID(), numBefore, numAfter, errIndex)
	work.wake()

	if quote != nil {
		return redirectResponse(writer, httpRequest, articlePathOf(newArticle), http.StatusSeeOther)
	}
	return writeJSON(writer, http.StatusOK, newArticle)
}

// reopenArticleComments shows what arrived while comments were closed: the
// held fediverse replies and Webmentions. Held replies were not counted, so
// the article's comment count is recounted the way comments count toward it
// (root comments that are not spam).
func reopenArticleComments(db *gorm.DB, articleID string) error {
	if err := db.Exec("UPDATE comment_reactions SET held_while_closed=false WHERE held_while_closed AND comment_id IN (SELECT id FROM comments WHERE article_id=?)", articleID).Error; err != nil {
		return err
	}
	if err := db.Model(&model.Comment{}).Where("article_id = ? AND held_while_closed = ?", articleID, true).
		Update("held_while_closed", false).Error; err != nil {
		return err
	}
	if err := db.Model(&model.Webmention{}).Where("article_id = ? AND held_while_closed = ?", articleID, true).
		Update("held_while_closed", false).Error; err != nil {
		return err
	}
	return db.Exec("UPDATE articles SET comment_num = (SELECT count(*) FROM comments WHERE article_id = ? AND reply_to IS NULL AND is_spam = false AND held_while_closed = false) WHERE id = ?",
		articleID, articleID).Error
}

// Editors may update ordinary Markdown, but cannot introduce raw HTML (including
// scripts, event handlers, SVG and embeds) or executable URL schemes. Keep the
// raw HTML of existing articles byte-for-byte so an editor can still edit prose
// around administrator-authored embeds without acquiring script privileges.
func editorContentAllowed(original, proposed string) bool {
	// Restricted content is executable Markdown for readers who can access it,
	// not inert code. Inspect its expanded AST with the same editor policy.
	allowAll := func(string) bool { return true }
	var err error
	original, err = content.Filter(original, allowAll, nil)
	if err != nil {
		return false
	}
	proposed, err = content.Filter(proposed, allowAll, nil)
	if err != nil {
		return false
	}
	oldRaw, oldUnsafe := markdownPrivilegedContent(original)
	newRaw, newUnsafe := markdownPrivilegedContent(proposed)
	return equalMarkdownTokens(oldRaw, newRaw) && equalMarkdownTokens(oldUnsafe, newUnsafe) &&
		equalMarkdownTokens(renderedExecutableElements(original), renderedExecutableElements(proposed)) &&
		equalMarkdownTokens(browserRenderedElements(original), browserRenderedElements(proposed))
}

// browserRenderedLanguages 是前台页脚里 Vditor 会在浏览器端重新渲染的代码块语言
// （图表、脑图、公式等）。这些块在服务端输出里只是转义过的文本，但浏览器端的
// 渲染器会把文本重新变成 DOM：公式报错信息直接写进 innerHTML，图表的 tooltip
// 接受 HTML，mermaid 和 graphviz 的节点可以带 javascript: 链接。服务端的转义
// 管不到这一层，所以它们和原始 HTML 一样属于特权内容：编辑者不能新增或改动，
// 管理员写的原样保留。
var browserRenderedLanguages = map[string]bool{
	"language-mermaid": true, "language-mindmap": true, "language-echarts": true,
	"language-graphviz": true, "language-plantuml": true, "language-flowchart": true,
	"language-abc": true, "language-markmap": true, "language-smiles": true,
	"language-math": true,
}

func browserRenderedElement(token html.Token) bool {
	for _, attribute := range token.Attr {
		if attribute.Key != "class" {
			continue
		}
		for _, class := range strings.Fields(strings.ToLower(attribute.Val)) {
			if browserRenderedLanguages[class] {
				return true
			}
		}
	}
	return false
}

// browserRenderedElements 返回渲染结果里每个会被浏览器端渲染器处理的元素（含内容）。
func browserRenderedElements(content string) (elements []string) {
	tokenizer := html.NewTokenizer(strings.NewReader(mdRender("editor-permissions", content)))
	var current strings.Builder
	capturedTag := ""
	depth := 0
	for {
		typeOfToken := tokenizer.Next()
		if typeOfToken == html.ErrorToken {
			break
		}
		token := tokenizer.Token()
		if depth == 0 {
			if typeOfToken == html.StartTagToken && browserRenderedElement(token) {
				current.Reset()
				current.Write(tokenizer.Raw())
				capturedTag = token.Data
				depth = 1
			}
			continue
		}
		current.Write(tokenizer.Raw())
		if token.Data != capturedTag {
			continue
		}
		if typeOfToken == html.StartTagToken {
			depth++
		}
		if typeOfToken == html.EndTagToken {
			depth--
			if depth == 0 {
				elements = append(elements, current.String())
			}
		}
	}
	if depth > 0 {
		elements = append(elements, current.String())
	}
	return elements
}

func equalMarkdownTokens(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func markdownPrivilegedContent(content string) (rawHTML, unsafeURLs []string) {
	tree := parse.Parse("editor-permissions", []byte(content), luteEngine.ParseOptions)
	ast.Walk(tree.Root, func(n *ast.Node, entering bool) ast.WalkStatus {
		if !entering {
			return ast.WalkContinue
		}
		switch n.Type {
		case ast.NodeHTMLBlock, ast.NodeInlineHTML:
			rawHTML = append(rawHTML, string(n.Tokens))
		case ast.NodeLinkDest:
			if !safeEditorMarkdownURL(string(n.Tokens)) {
				unsafeURLs = append(unsafeURLs, string(n.Tokens))
			}
		}
		return ast.WalkContinue
	})
	return rawHTML, unsafeURLs
}

// Lute's AST stores an inline <script> and </script> as two HTML nodes, while
// their JavaScript body is a separate text node. Comparing only HTML node
// tokens therefore misses edits to the executable body. Inspect the HTML Lute
// actually emits and preserve each active element including its full body.
// AST checks above still prevent editors from introducing new HTML tags or
// dangerous Markdown URL schemes.
func renderedExecutableElements(content string) (elements []string) {
	tokenizer := html.NewTokenizer(strings.NewReader(mdRender("editor-permissions", content)))
	var current strings.Builder
	depth := 0
	for {
		typeOfToken := tokenizer.Next()
		if typeOfToken == html.ErrorToken {
			break
		}
		token := tokenizer.Token()
		if typeOfToken == html.StartTagToken && executableHTMLElement(token.Data) {
			if depth == 0 {
				current.Reset()
			}
			depth++
		}
		if depth > 0 {
			current.Write(tokenizer.Raw())
		}
		if typeOfToken == html.EndTagToken && executableHTMLElement(token.Data) && depth > 0 {
			depth--
			if depth == 0 {
				elements = append(elements, current.String())
			}
		}
	}
	if depth > 0 {
		elements = append(elements, current.String())
	}
	return elements
}

func executableHTMLElement(tag string) bool {
	switch tag {
	case "script", "style", "template":
		return true
	default:
		return false
	}
}

func safeEditorMarkdownURL(raw string) bool {
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\\\r\n\t") {
		return false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "", "http", "https", "mailto", "tel":
		return true
	default:
		return false
	}
}

func fetchOriginArticle(af *model.Article) (model.Article, error) {
	if af.ID == "" {
		return model.Article{}, nil
	}
	var originArticle model.Article
	if err := solitudes.System.DB.Take(&originArticle, "id = ?", af.ID).Error; err != nil {
		return model.Article{}, err
	}

	// PostgreSQL accepts alternate UUID spellings, remote object IDs do not.
	af.ID = originArticle.ID
	af.CreatedAt = originArticle.CreatedAt
	af.CommentNum = originArticle.CommentNum
	af.ReadNum = originArticle.ReadNum
	af.FederationGeneration = originArticle.FederationGeneration

	if af.NewVersion == 1 {
		af.UpdatedAt = time.Now()
		af.Version = originArticle.Version + 1
	} else {
		af.UpdatedAt = time.Now()
		af.Version = originArticle.Version
	}

	return originArticle, nil
}

func mayEditArticle(account *model.Account, article *model.Article) bool {
	if account == nil || !account.Role.CanPublish() || article == nil || article.ID == "" {
		return false
	}
	return account.Role.IsAdmin() || article.AuthorID != nil && *article.AuthorID == account.ID
}

func clearNonUTF8Chars(s string) string {
	v := make([]rune, 0, len(s))
	for i, r := range s {
		// 清理非 UTF-8 字符
		if r == utf8.RuneError {
			_, size := utf8.DecodeRuneInString(s[i:])
			if size == 1 {
				continue
			}
		}
		// 清理 backspace
		if r == '\b' {
			continue
		}
		v = append(v, r)
	}
	return string(v)
}
