package router

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// FEP-044f distinguishes approval of a quote from acceptance of a Follow.
// Check the independently retrievable stamp before publishing anything.
func answerQuote(ctx context.Context, a activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	request := activitypub.ID(a["object"])
	id := strings.TrimSuffix(strings.TrimPrefix(request, statusObjectID("")), "/quote")
	if uuid.Validate(id) != nil || request != statusObjectID(id)+"/quote" {
		return nil
	}
	var p model.FederatedStatus
	err := solitudes.System.DB.Take(&p, "id=? AND quote_author=?", id, sender.ID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if recipient != nil && recipient.ID != p.AccountID || !p.AwaitingApproval() {
		return nil
	}
	if req := a.Embedded("object"); req != nil && (req.Type() != "QuoteRequest" || activitypub.ID(req["actor"]) != actorID(p.AccountID) || activitypub.ID(req["object"]) != p.Quote) {
		return nil
	}
	approve := a.Type() == "Accept"
	if approve {
		result := activitypub.ID(a["result"])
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
		if stamp.String("id") != result || stamp.Type() != "QuoteAuthorization" || activitypub.ID(stamp["attributedTo"]) != sender.ID || activitypub.ID(stamp["interactingObject"]) != statusObjectID(id) || activitypub.ID(stamp["interactionTarget"]) != p.Quote {
			return rejectActivity("mismatched quote authorization")
		}
		p.QuoteAuthorization = result
	}
	work := &outgoingWork{}
	return saveAndSend(work, func(tx *gorm.DB) error {
		// A Delete for the authorization may arrive during the fetch.
		if approve {
			if err := lockRemoteObject(tx, sender.ID, p.QuoteAuthorization); err != nil {
				return err
			}
			if revoked, err := remoteCreateConflict(tx, sender.ID, p.QuoteAuthorization, false); err != nil || revoked {
				return err
			}
			var target model.RemotePost
			if err := tx.Clauses(lockForUpdate).Take(&target, "object_id=? AND author_id=?", p.Quote, p.QuoteAuthor).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil
				}
				return err
			}
			var author model.Account
			if err := tx.Take(&author, "id=?", p.AccountID).Error; err != nil {
				return err
			}
			if !quotable(&target) || !isFederated(&author) || personalBlock(&author, p.QuoteAuthor) {
				return nil
			}
		}
		q := tx.Model(&p).Where("quote_authorization='' AND NOT rejected").Updates(map[string]any{"quote_authorization": p.QuoteAuthorization, "rejected": !approve})
		if q.Error != nil || q.RowsAffected == 0 {
			return q.Error
		}
		if err := tx.Where("account_id=? AND object_id=? AND activity='QuoteRequest'", p.AccountID, statusObjectID(id)).Delete(&model.FediverseDelivery{}).Error; err != nil {
			return err
		}
		if !approve {
			return nil
		}
		return queueStatus(tx, work, &p, "Create")
	})
}

// A signed withdrawal may name the authorization, the original object or
// the whole remote account. All three retire outstanding requests as well.
func revokeQuotes(author, target string) error {
	work := &outgoingWork{}
	return saveAndSend(work, func(tx *gorm.DB) error {
		return retireQuotes(tx, work, "", author, target)
	})
}

// A personal block must retire only this member's quotes. Leaving the
// request queued would resend the private draft immediately after unblocking.
func retireQuotes(tx *gorm.DB, work *outgoingWork, account, author, target string) error {
	q := tx.Clauses(lockForUpdate).Where("quote_author=?", author)
	if account != "" {
		q = q.Where("account_id=?", account)
	}
	if target != "" {
		q = q.Where("quote=? OR quote_authorization=?", target, target)
	}
	var posts []model.FederatedStatus
	if err := q.Order("id").Find(&posts).Error; err != nil {
		return err
	}
	for i := range posts {
		if err := removeStatus(tx, work, &posts[i]); err != nil {
			return err
		}
	}
	return nil
}
