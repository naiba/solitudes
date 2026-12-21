package router

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// The request identifies exactly one published object, including its
// generation. Never let a late Accept transfer to a republication.
type quotePublication struct {
	*model.OutgoingQuote
	owner, ref string
	article    *model.Article
	status     *model.FederatedStatus
}

func articleQuote(a *model.Article) quotePublication {
	return quotePublication{&a.OutgoingQuote, *a.AuthorID, articleObjectIDOf(a), a, nil}
}
func statusQuote(p *model.FederatedStatus) quotePublication {
	return quotePublication{&p.OutgoingQuote, p.AccountID, statusObjectID(p.ID), nil, p}
}

func loadQuote(db *gorm.DB, ref string, lock bool) (quotePublication, error) {
	if lock {
		db = db.Clauses(lockForUpdate)
	}
	if id, ok := strings.CutPrefix(ref, statusObjectID("")); ok && uuid.Validate(id) == nil {
		var p model.FederatedStatus
		if err := db.Take(&p, "id=?", id).Error; err != nil {
			return quotePublication{}, err
		}
		return statusQuote(&p), nil
	}
	a, err := quotedArticle(db, ref, false)
	if err != nil {
		return quotePublication{}, err
	}
	return articleQuote(a), nil
}

func (r *deliveryRefusals) refuseQuoteRequest(d *model.FediverseDelivery, activity activitypub.Object) (bool, error) {
	if len(d.NamedRecipients) != 1 || r.blocks.actor(d.NamedRecipients[0]) {
		return true, nil
	}
	db := solitudes.System.DB
	q, err := loadQuote(db, d.ObjectID, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !q.AwaitingApproval() || q.owner != d.AccountID || q.QuoteAuthor != d.NamedRecipients[0] || q.Quote != activitypub.ID(activity["object"]) || q.ref != activitypub.ID(activity["instrument"]) {
		return true, nil
	}
	var count int64
	err = db.Table("remote_posts p").Joins("JOIN remote_actors b ON b.id=p.author_id JOIN accounts u ON u.id=?", q.owner).Where("b.inbox=? AND b.id=? AND NOT coalesce(b.id=ANY(u.blocked_actors),false) AND p.object_id=? AND p.visibility IN ('public','unlisted') AND p.deleted_at IS NULL", d.Inbox, q.QuoteAuthor, q.Quote).Count(&count).Error
	if err != nil || count == 0 {
		return true, err
	}
	// A retry must not send text subsequently edited or hidden by its author.
	if q.article != nil {
		activity["instrument"] = articleObject(q.article)
		payload, err := json.Marshal(activity)
		if err != nil {
			return false, err
		}
		d.Payload = string(payload)
	}
	return false, nil
}

func answerQuote(ctx context.Context, a activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	request := activitypub.ID(a["object"])
	ref, ok := strings.CutSuffix(request, "/quote")
	if !ok {
		return nil
	}
	p, err := loadQuote(solitudes.System.DB, ref, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.ref != ref || p.QuoteAuthor != sender.ID || recipient != nil && recipient.ID != p.owner || !p.AwaitingApproval() {
		return nil
	}
	if req := a.Embedded("object"); req != nil && (req.Type() != "QuoteRequest" || activitypub.ID(req["actor"]) != actorID(p.owner) || activitypub.ID(req["object"]) != p.Quote || req["instrument"] != nil && activitypub.ID(req["instrument"]) != ref) {
		return nil
	}
	var result string
	if a.Type() == "Accept" {
		result = activitypub.ID(a["result"])
		if validateFetchURL(result) != nil || !sameHost(sender.ID, result) {
			return rejectActivity("invalid quote authorization URL")
		}
		stamp, _, err := signedFetch(ctx, result)
		if err != nil {
			if retryDocumentFetch(err) {
				return err
			}
			return rejectActivity("unavailable quote authorization")
		}
		if stamp.String("id") != result || stamp.Type() != "QuoteAuthorization" || activitypub.ID(stamp["attributedTo"]) != sender.ID || activitypub.ID(stamp["interactingObject"]) != ref || activitypub.ID(stamp["interactionTarget"]) != p.Quote {
			return rejectActivity("mismatched quote authorization")
		}
	}
	work := &outgoingWork{}
	return saveAndSend(work, func(tx *gorm.DB) error {
		// A withdrawal or block may commit during discovery. Serialize with
		// both the stamp's Delete and removal of the original.
		if result != "" {
			if err := lockRemoteObject(tx, sender.ID, result); err != nil {
				return err
			}
			if revoked, err := remoteCreateConflict(tx, sender.ID, result, false); err != nil || revoked {
				return err
			}
			var target model.RemotePost
			err := tx.Clauses(lockForUpdate).Take(&target, "object_id=? AND author_id=?", p.Quote, p.QuoteAuthor).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			var author model.Account
			if err := tx.Take(&author, "id=?", p.owner).Error; err != nil {
				return err
			}
			if !quotable(&target) || !isFederated(&author) || personalBlock(&author, p.QuoteAuthor) {
				return nil
			}
		}
		latest, err := loadQuote(tx, ref, true)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if latest.owner != p.owner || *latest.OutgoingQuote != *p.OutgoingQuote {
			return nil
		}
		return latest.decide(tx, work, result)
	})
}

// Rejection, revocation and loss of the original all remove only the
// quoted material. The author's own content retains its selected audience.
func (q quotePublication) decide(tx *gorm.DB, work *outgoingWork, stamp string) error {
	if err := tx.Where("account_id=? AND object_id=? AND activity='QuoteRequest'", q.owner, q.ref).Delete(&model.FediverseDelivery{}).Error; err != nil {
		return err
	}
	published := q.article != nil || q.status.QuotePublished || q.QuoteAuthorization != ""
	q.Rejected, q.QuoteAuthorization = stamp == "", stamp
	now := time.Now().UTC().Truncate(time.Microsecond)
	var obj map[string]any
	if a := q.article; a != nil {
		if !now.After(a.UpdatedAt.Truncate(time.Millisecond).Add(time.Millisecond)) {
			now = a.UpdatedAt.Truncate(time.Millisecond).Add(time.Millisecond)
		}
		a.UpdatedAt = now
		if err := tx.Model(a).UpdateColumns(map[string]any{"outgoing_rejected": q.Rejected, "outgoing_quote_authorization": stamp, "updated_at": now}).Error; err != nil {
			return err
		}
		if err := queueNoteUpdate(tx, work, a, false); err != nil {
			return err
		}
		obj = articleObject(a)
	} else {
		p := q.status
		p.QuotePublished = published || stamp != ""
		p.UpdatedAt = now
		if err := tx.Model(p).Select("Rejected", "QuoteAuthorization", "QuotePublished", "UpdatedAt").UpdateColumns(p).Error; err != nil {
			return err
		}
		if !published {
			if stamp == "" {
				return nil
			}
			return queueStatus(tx, work, p, "Create")
		}
		if err := queueStatus(tx, work, p, "Update"); err != nil {
			return err
		}
		obj = statusDocument(p)
	}
	if stamp != "" {
		return nil
	}
	// Replace stale copies in place, preserving ordering, retry budgets and
	// the individual audience on each route, including failed deliveries.
	payload, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return tx.Model(&model.FediverseDelivery{}).Where("account_id=? AND object_id=? AND activity IN ('Create Note','Update Note')", q.owner, q.ref).Update("payload", gorm.Expr("jsonb_set(payload::jsonb,'{object}',?::jsonb)::text", string(payload))).Error
}

func revokeQuotes(author, target string) error {
	work := &outgoingWork{}
	return saveAndSend(work, func(tx *gorm.DB) error { return retireQuotes(tx, work, "", author, target) })
}

func retireQuotes(tx *gorm.DB, work *outgoingWork, account, author, target string) error {
	query := func(prefix, owner string) *gorm.DB {
		db := tx.Clauses(lockForUpdate).Order("id").Where(prefix+"quote_author=? AND NOT "+prefix+"rejected", author)
		if account != "" {
			db = db.Where(owner+"=?", account)
		}
		if target != "" {
			db = db.Where(prefix+"quote=? OR "+prefix+"quote_authorization=?", target, target)
		}
		return db
	}
	var posts []model.FederatedStatus
	if err := query("", "account_id").Find(&posts).Error; err != nil {
		return err
	}
	for i := range posts {
		if err := statusQuote(&posts[i]).decide(tx, work, ""); err != nil {
			return err
		}
	}
	var articles []model.Article
	if err := query("outgoing_", "author_id").Preload("Author").Where("author_id IS NOT NULL").Find(&articles).Error; err != nil {
		return err
	}
	for i := range articles {
		if err := articleQuote(&articles[i]).decide(tx, work, ""); err != nil {
			return err
		}
	}
	return nil
}

// Read the current public copy only after approval. A tombstone or
// narrowed audience cannot leave a stale excerpt on a public page.
func (q *TemplateQueries) QuotedPost(quote model.OutgoingQuote) (*remotePostView, error) {
	if quote.QuoteAuthorization == "" || quote.Rejected {
		return nil, nil
	}
	if strings.HasPrefix(quote.Quote, articleObjectID("")) {
		return localQuotedPost(q.db, quote)
	}
	var p model.RemotePost
	err := q.db.Where("object_id=? AND author_id=? AND deleted_at IS NULL AND visibility IN ('public','unlisted')", quote.Quote, quote.QuoteAuthor).Take(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !quotable(&p) {
		return nil, nil
	}
	p.AuthorURL = actorProfileURL(p.AuthorID, p.AuthorURL)
	return &remotePostView{Post: p, Text: activitypub.HTMLToText(p.Content, 500)}, nil
}
