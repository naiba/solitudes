package router

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func personalBlock(a *model.Account, id string) bool {
	return a != nil && slices.Contains(a.BlockedActors, id)
}

// Lock the local recipients before taking subscription or message locks.
// Otherwise a block could finish cleaning up while a grant is being saved.
func lockIncomingRecipients(tx *gorm.DB, ids []string, sender string) (map[string]bool, error) {
	var owners []model.Account
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
		Select("id,role,username,disabled_at").Where("id IN ? AND NOT coalesce(?=ANY(blocked_actors),false)", ids, sender).
		Order("id").Find(&owners).Error; err != nil {
		return nil, err
	}
	eligible := make(map[string]bool, len(owners))
	for i := range owners {
		if isFederated(&owners[i]) {
			eligible[owners[i].ID] = true
		}
	}
	return eligible, nil
}

// Public mentions are independent of follows. They must never become grants
// to a followers-only edit or appear in the private message inbox.
func storePublicMentions(note activitypub.Object, sender *model.RemoteActor) error {
	if !note.IsPublic() || activitypub.ID(note["attributedTo"]) != sender.ID {
		return nil
	}
	// An article reply must stay in the moderation path. A second
	// RemotePost would expose a held reply as a public notification.
	parent := activitypub.ID(note["inReplyTo"])
	if strings.HasPrefix(parent, articleObjectID("")) || strings.HasPrefix(parent, commentObjectID("")) {
		return nil
	}
	// A local discussion can also be addressed through a permalink or a
	// remote parent ID. Its comment row owns the moderation decision.
	if parent != "" {
		var exists bool
		if err := solitudes.System.DB.Raw(`SELECT EXISTS(SELECT 1 FROM comments WHERE remote_id=? AND remote_author_url=? AND article_id IS NOT NULL)`, note.String("id"), sender.ID).Row().Scan(&exists); err != nil || exists {
			return err
		}
	}
	post, ok := remotePostFromObject(note, sender)
	if !ok {
		return nil
	}
	var named []string
	for _, key := range []string{"to", "cc"} {
		for _, id := range activitypub.IDs(note[key]) {
			if len(id) == len(actorID(""))+36 && id[:len(actorID(""))] == actorID("") {
				named = append(named, id)
			}
		}
	}
	if len(named) == 0 {
		return nil
	}
	db := solitudes.System.DB
	var owners []model.Account
	if err := db.Where("(? || id::text) IN ?", actorID(""), named).Find(&owners).Error; err != nil {
		return err
	}
	var ids []string
	for i := range owners {
		if isFederated(&owners[i]) && !personalBlock(&owners[i], sender.ID) {
			ids = append(ids, owners[i].ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	id, err := saveOriginPost(post, note, sender)
	if err != nil || id == "" {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		eligible, err := lockIncomingRecipients(tx, ids, sender.ID)
		if err != nil || len(eligible) == 0 {
			return err
		}
		if err := excludeDismissedMessages(tx, sender.ID, post.ObjectID, eligible); err != nil {
			return err
		}
		var current model.RemotePost
		err = tx.Clauses(lockForUpdate).Take(&current, "id=? AND author_id=? AND deleted_at IS NULL", id, sender.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || current.IsPrivate() {
			return nil
		}
		if err != nil {
			return err
		}
		for owner := range eligible {
			row := model.RemotePostRecipient{PostID: id, AccountID: owner, PublicMention: true, ReceivedAt: time.Now()}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func changeActorSettings(r *http.Request, a *model.Account, action, target string) error {
	proposed := *a
	work := &outgoingWork{}
	switch action {
	case "approval":
		proposed.ApproveFollowers = formValue(r, "manual") == "1"
		proposed.PublicFollows = formValue(r, "public_follows") == "1"
		proposed.AllowFeaturing = formValue(r, "feature_approval") == "1"
		if err := configureRecommendations(r, &proposed); err != nil {
			return err
		}
	case "alias", "move":
		if target == "" && action == "alias" {
			proposed.Aliases = nil
			break
		}
		if !allowFollowLookup(a.ID, time.Now()) {
			return newHTTPError(429)
		}
		remote, err := messageRecipient(r.Context(), target)
		if err != nil || personalBlock(a, remote.ID) {
			return newHTTPError(400)
		}
		if action == "alias" {
			proposed.Aliases = pq.StringArray{remote.ID}
			break
		}
		if a.MovedTo != "" || formValue(r, "confirm") != "1" {
			return newHTTPError(409)
		}
		if _, err := verifiedMoveTarget(r.Context(), actorID(a.ID), remote.ID); err != nil {
			var invalid activityRejected
			if errors.As(err, &invalid) {
				return newHTTPError(400)
			}
			return newHTTPError(503)
		}
		proposed.MovedTo = remote.ID
		inboxes, err := followerInboxes(a.ID)
		if err != nil {
			return err
		}
		move, err := prepareFollowerDelivery(a.ID, inboxes, withContext(map[string]any{"id": newActivityID(a.ID), "type": "Move", "actor": actorID(a.ID), "object": actorID(a.ID), "target": remote.ID, "to": []string{actorID(a.ID) + "/followers"}}))
		if err != nil {
			return err
		}
		work.deliver(move)
	}
	update, err := profileUpdateDelivery(&proposed)
	if err != nil {
		return err
	}
	work.deliver(update)
	return saveAndSend(work, func(tx *gorm.DB) error {
		var current model.Account
		if err := tx.Clauses(lockForUpdate).Take(&current, "id=?", a.ID).Error; err != nil {
			return err
		}
		if profileMovedMeanwhile(a, &current) {
			return errChangedMeanwhile
		}
		return tx.Model(&current).Updates(map[string]any{
			"public_follows": proposed.PublicFollows, "allow_featuring": proposed.AllowFeaturing,
			"featured_tags": proposed.FeaturedTags, "featured_accounts": proposed.FeaturedAccounts,
			"approve_followers": proposed.ApproveFollowers, "aliases": proposed.Aliases, "moved_to": proposed.MovedTo,
		}).Error
	})
}

// A signed Move only proves control of the old identity. Resolve the new
// actor independently and require its reciprocal alsoKnownAs declaration.
func verifiedMoveTarget(ctx context.Context, old, target string) (*followCandidate, error) {
	if target == old || validateFetchURL(target) != nil || sameHost(target, publicBaseURL()) {
		return nil, rejectActivity("invalid move destination")
	}
	if blocked, err := lookupBlockedActor(target); err != nil {
		return nil, err
	} else if blocked {
		return nil, rejectActivity("blocked move destination")
	}
	doc, _, err := signedFetch(ctx, target)
	if err != nil {
		if retryDocumentFetch(err) {
			return nil, err
		}
		return nil, rejectActivity("unavailable move destination")
	}
	if doc.String("id") != target || !slices.Contains(activitypub.IDs(doc["alsoKnownAs"]), old) || activitypub.ID(doc["movedTo"]) != "" {
		return nil, rejectActivity("unconfirmed move destination")
	}
	return actorCandidateFrom(ctx, target, doc)
}

func receiveMove(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor) error {
	if activitypub.ID(activity["object"]) != sender.ID || !sameHost(sender.ID, activity.String("id")) {
		return rejectActivity("invalid move origin")
	}
	var sources []model.FollowedSource
	db := solitudes.System.DB
	if err := db.Where("kind='fediverse' AND state='active' AND target=?", sender.ID).Preload("Account").Find(&sources).Error; err != nil || len(sources) == 0 {
		return err
	}
	candidate, err := verifiedMoveTarget(ctx, sender.ID, activitypub.ID(activity["target"]))
	if err != nil {
		return err
	}
	for _, source := range sources {
		if !isFederated(source.Account) || personalBlock(source.Account, candidate.Target) {
			continue
		}
		if err := moveSubscription(&source, candidate); err != nil {
			return err
		}
	}
	return nil
}

// Move replaces one subscription, even at capacity. Lock the exact old
// Follow and commit its Undo, the replacement and its request together.
func moveSubscription(src *model.FollowedSource, target *followCandidate) error {
	actor, err := remoteActorFromCache(target.Target)
	if err != nil {
		return err
	}
	undo, err := unfollowDelivery(src)
	if err != nil {
		return err
	}
	next := model.FollowedSource{AccountID: src.AccountID, Kind: model.FollowKindFediverse, State: model.FollowStatePending, Target: target.Target, Name: target.Name, Emojis: target.Emojis, Handle: target.Handle, URL: target.URL, Icon: target.Icon, FollowActivityID: followActivityID(src.AccountID)}
	follow, err := followDelivery(&next, actor.Inbox)
	if err != nil {
		return err
	}
	work := &outgoingWork{}
	err = saveAndSend(work, func(tx *gorm.DB) error {
		if err := confirmFollow(tx, actor, follow); err != nil {
			return err
		}
		var current model.FollowedSource
		err := tx.Clauses(lockForUpdate).Take(&current, "id=? AND target=? AND follow_activity_id=? AND state='active'", src.ID, src.Target, src.FollowActivityID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errAlreadyDone
		}
		if err != nil {
			return err
		}
		next.GroupID = current.GroupID
		if err := tx.Delete(&current).Error; err != nil {
			return err
		}
		work.deliver(undo)
		q := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&next)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected == 0 {
			// Do not revive a locally cancelled or rejected request.
			var existing model.FollowedSource
			if err := tx.Take(&existing, "account_id=? AND target=? AND kind=?", next.AccountID, next.Target, next.Kind).Error; err != nil {
				return err
			}
			if existing.State != model.FollowStateActive && existing.State != model.FollowStatePending {
				return errAlreadyDone
			}
			return nil
		}
		if err := reserveOutgoing(tx, src.Account, 1); err != nil {
			return err
		}
		work.deliver(follow)
		return nil
	})
	if errors.Is(err, errAlreadyDone) {
		return nil
	}
	return err
}
