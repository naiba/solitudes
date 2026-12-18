package router

import (
	"errors"
	"fmt"
	"log"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// syncFederationState follows an author's fediverse account through a
// change of role or status. An author who loses the right to publish (made
// a reader, or disabled) is paused, the way Mastodon suspends an account:
// followers' servers are told it is suspended and hide it, queued
// withdrawals, followers, follows and messages are kept.
// When the author may publish again it is resumed: the full profile is sent
// again, which lifts the suspension on those servers. Deleting the account
// instead could not be undone there and would lose its followers.
//
// The change is saved with what tells followers' servers, or not at all:
// changed first and told after, a failure to queue the Update (only
// logged) left those servers with the old state for good, as the account
// was never found out of step again. Unchanged, the next sync (a change
// of role, the start, the hourly maintenance: see syncFederationStates)
// tries again.
//
// What is sent is prepared from the account as read; the save locks the
// account, checks it is as read (profileMovedMeanwhile) and that the
// pause is still to be made, and decides again when it changed meanwhile.
// Unchecked, an author given the right back meanwhile was paused anyway,
// and a resume prepared before a profile save replaced (see
// profileUpdateDelivery) that save's Update with the old profile.
func syncFederationState(accountID string) {
	if err := reconcileFederationState(accountID); err != nil {
		log.Printf("fediverse account %s: %v", accountID, err)
	}
}

// Queue workers must distinguish a failed transition from loss of eligibility.
func reconcileFederationState(accountID string) error {
	err := untilUnchanged(func() error { return syncFederationStateOnce(accountID) })
	if errors.Is(err, errAlreadyDone) {
		return nil
	}
	return err
}

// pausedOrResumed saves a pause (paused set) or a resume with work, if the
// account is still as read.
func pausedOrResumed(read *model.Account, paused *time.Time, work *outgoingWork, alsoSave func(tx *gorm.DB) error) error {
	return saveAndSend(work, func(tx *gorm.DB) error {
		var locked model.Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&locked, "id = ?", read.ID).Error; err != nil {
			return err
		}
		if profileMovedMeanwhile(read, &locked) {
			return errChangedMeanwhile
		}
		state := "federation_paused_at IS NOT NULL"
		if paused != nil {
			state = "federation_paused_at IS NULL"
		}
		result := tx.Model(&model.Account{}).Where("id = ? AND "+state, read.ID).Update("federation_paused_at", paused)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errAlreadyDone
		}
		if alsoSave != nil {
			return alsoSave(tx)
		}
		return nil
	})
}

func syncFederationStateOnce(accountID string) error {
	if !activityPubEnabled() {
		return nil
	}
	db := solitudes.System.DB
	var account model.Account
	if err := db.Take(&account, "id = ?", accountID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	switch {
	case isFederated(&account) && account.FederationPausedAt != nil:
		resumed := account
		resumed.FederationPausedAt = nil
		update, err := profileUpdateDelivery(&resumed)
		if err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		work := &outgoingWork{}
		work.deliver(update)
		return pausedOrResumed(&account, nil, work, nil)
	case !isFederated(&account) && account.FederationPausedAt == nil && account.Username != nil && *account.Username != "":
		// Only an account that was an actor has anything to pause: its key
		// is made when the actor is first served or signs.
		var keys int64
		if err := db.Model(&model.ActorKey{}).Where("account_id = ?", account.ID).Count(&keys).Error; err != nil || keys == 0 {
			return err
		}
		now := time.Now()
		inboxes, err := followerInboxes(account.ID)
		if err != nil {
			return fmt.Errorf("pause: %w", err)
		}
		paused := account
		paused.FederationPausedAt = &now
		work := &outgoingWork{}
		if len(inboxes) > 0 {
			key, err := actorKey(account.ID)
			if err != nil {
				return fmt.Errorf("pause: %w", err)
			}
			document := suspendedActorDocument(&paused, key)
			context := document["@context"]
			delete(document, "@context")
			activity := map[string]any{"@context": context, "id": newActivityID(account.ID), "type": "Update", "actor": actorID(account.ID),
				"to": []string{activitypub.PublicAudience}, "object": document}
			notice, err := prepareFollowerDelivery(account.ID, inboxes, activity)
			if err != nil {
				return fmt.Errorf("pause: %w", err)
			}
			work.deliver(notice)
		}
		return pausedOrResumed(&account, &now, work, func(tx *gorm.DB) error {
			// What was queued under its name is not sent any more (the
			// notice of the pause is queued after this).
			// Withdrawals stay: Mastodon takes them from a suspended
			// account (see senderState.maySend). Dropped with the rest, an
			// article deleted just before the pause stayed on other servers.
			return tx.Where("account_id = ? AND split_part(activity, ' ', 1) NOT IN ?", account.ID, []string{"Delete", "Undo", "Reject"}).
				Delete(&model.FediverseDelivery{}).Error
		})
	}
	return nil
}

// syncFederationStates brings, at start and every hour, every actor in
// step with its right to publish: one that may not publish but was never
// paused is paused, one paused that may publish again is resumed. An
// earlier version let readers opt in to federate; without this their
// actors would simply vanish (404) for their followers' servers instead
// of being suspended. A resume whose Update could not be queued is made
// here too: made again at start only for pauses, it was never retried.
func syncFederationStates() {
	// Without a database (the settings tests) there is nobody to pause.
	if !activityPubEnabled() || solitudes.System.DB == nil {
		return
	}
	var ids []string
	if err := solitudes.System.DB.Model(&model.Account{}).
		Where("federation_paused_at IS NOT NULL OR EXISTS (SELECT 1 FROM actor_keys k WHERE k.account_id = accounts.id::text)").
		Pluck("id", &ids).Error; err != nil {
		log.Printf("find actors to pause or resume: %v", err)
		return
	}
	// syncFederationState leaves alone the actors in step.
	for _, id := range ids {
		syncFederationState(id)
	}
}

// federationSettingsChanged follows a change of the ActivityPub switch.
// While it was off nobody was paused (nothing can be sent): turned back
// on, the authors who lost the right meanwhile are paused at once, not at
// the next restart, and their actors stop answering 404.
func federationSettingsChanged(previous, current *model.Config) {
	if previous.Federation.ActivityPubDisabled && !current.Federation.ActivityPubDisabled {
		syncFederationStates()
		wakeDeliveryWorker()
	}
}
