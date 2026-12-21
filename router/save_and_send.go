package router

import (
	"errors"
	"net/http"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// outgoingWork is what a save sends to other sites: activities prepared
// before the transaction that saves the content (preparedDelivery) and
// Webmentions queued in it. Stored in that transaction, the content and
// what announces it are kept together or not at all. Queued after the
// save, with failures only logged, a member's reply, message or comment
// stayed on this site while the servers it was for never got it.
//
// Everything is read while preparing, before the transaction; storing
// writes through tx only. Prepared inside the transaction, a save read
// through solitudes.System.DB, which waited for a second connection while
// the save held one: with the pool in use, it waited forever.
type outgoingWork struct {
	withdrawnArticle string
	// Validate and advance the affected reply generations under the parent lock.
	checkAncestors   func(*gorm.DB) error
	moderatedReplies func(*gorm.DB) error
	promotedNotes    []func(*gorm.DB) error
	deliveries       []*preparedDelivery
	webmentions      []func(tx *gorm.DB) error
	// records are the audit records of the change (see moderationRecord).
	records []moderationRecord
	// states is what the work was prepared from, checked again first in
	// the transaction that stores it (confirm, see preparedState).
	states    []*preparedState
	confirmed bool
}

// deliver adds a prepared activity; nil adds nothing.
func (w *outgoingWork) deliver(prepared *preparedDelivery) {
	if prepared != nil {
		w.deliveries = append(w.deliveries, prepared)
	}
}

// notify adds Webmentions queued in the save's transaction.
func (w *outgoingWork) notify(queue func(tx *gorm.DB) error) {
	w.webmentions = append(w.webmentions, queue)
}

// record adds the audit record of the change, written in its
// transaction; nil adds nothing.
func (w *outgoingWork) record(record moderationRecord) {
	if record != nil {
		w.records = append(w.records, record)
	}
}

// storeIn queues everything in tx. Work prepared from a state must have
// confirmed it in tx first: stored unchecked, it could announce what is
// no longer so.
func (w *outgoingWork) storeIn(tx *gorm.DB) error {
	if len(w.states) > 0 && !w.confirmed {
		return errors.New("outgoing work stored without confirming what it was prepared from")
	}
	if w.moderatedReplies != nil {
		if err := w.moderatedReplies(tx); err != nil {
			return err
		}
	}
	for _, rewrite := range w.promotedNotes {
		if err := rewrite(tx); err != nil {
			return err
		}
	}
	if w.withdrawnArticle != "" {
		if err := tx.Model(&model.QuoteGrant{}).Where("quote=? AND state IN ('pending','approved')", w.withdrawnArticle).UpdateColumns(map[string]any{"state": "revoked", "excerpt": "", "public": false}).Error; err != nil {
			return err
		}
		if err := expireQuoteGrants(tx, w, "target=?", w.withdrawnArticle); err != nil {
			return err
		}
	}
	for _, delivery := range w.deliveries {
		if err := delivery.storeIn(tx); err != nil {
			return err
		}
	}
	for _, queue := range w.webmentions {
		if err := queue(tx); err != nil {
			return err
		}
	}
	for _, record := range w.records {
		if err := record.writeIn(tx); err != nil {
			return err
		}
	}
	return nil
}

// wake starts the workers once the save is committed.
func (w *outgoingWork) wake() {
	if len(w.deliveries) > 0 {
		wakeDeliveryWorker()
	}
	if len(w.webmentions) > 0 {
		wakeOutgoingWebmentionWorker()
	}
}

// saveAndSend confirms what work was prepared from, runs save and stores
// work in one transaction, then wakes the workers. An error from any
// leaves nothing saved and nothing queued.
func saveAndSend(work *outgoingWork, save func(tx *gorm.DB) error) error {
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := work.confirm(tx); err != nil {
			return err
		}
		if err := save(tx); err != nil {
			return err
		}
		return work.storeIn(tx)
	}); err != nil {
		return err
	}
	work.wake()
	return nil
}

// errNotSent answers a member whose comment could not be saved and sent
// together: nothing was kept, and the text stays in their form.
var errNotSent = newHTTPError(http.StatusServiceUnavailable, "your comment was not sent and not saved; try again in a moment")

// errNotSentNotice is errNotSent on the following pages, shown with the
// text kept (see showDraftAgain).
const errNotSentNotice = "following_error_not_sent"

// errAlreadyDone rolls back a save that found its work done by another
// request (a like or follow saved meanwhile), which sent what it had to:
// queued again, it was sent twice.
var errAlreadyDone = errors.New("already done by another request")

// errProfileChangedMeanwhile refuses a profile save another save overtook
// (see profileMovedMeanwhile): nothing was saved, and the form shows the
// draft again (see showProfileDraft).
var errProfileChangedMeanwhile = refuseProfile(http.StatusConflict, "profile_error_changed_meanwhile")
