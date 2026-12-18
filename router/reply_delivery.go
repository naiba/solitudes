package router

import (
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A visible branch keeps its Note IDs. Prepare the new parent, URL, and
// audience together, just as for an original submission.
func preparePromotedNote(work *outgoingWork, cm, root *model.Comment) error {
	article, err := eligibleCommentPublication(cm, nil, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if cm.RemotePostID != nil && cm.RemotePost == nil {
		var post model.RemotePost
		if err := solitudes.System.DB.Take(&post, "id=?", *cm.RemotePostID).Error; err != nil {
			return err
		}
		cm.RemotePost = &post
		work.dependsOn(&preparedState{replyPost: &post})
	}
	work.dependsOn(&preparedState{accountID: cm.Account.ID, account: accountFingerprint(cm.Account)})
	pending, err := commentActivityOf(cm, article, "Create")
	if err != nil {
		return err
	}
	note := pending.activity["object"].(map[string]any)
	if cm.RemotePostID != nil {
		member, err := conversationRootAfter(cm, root, nil)
		if err != nil {
			return err
		}
		note["url"] = publicBaseURL() + replyPagePathAt(cm, member)
	}
	delivery, err := pending.prepare()
	if err != nil {
		return err
	}
	work.promotedNotes = append(work.promotedNotes, func(tx *gorm.DB) error {
		// A refresh may already have moved a queued row since preparation.
		// Reconcile against the same locked routes as a new submission.
		routes, err := delivery.currentRows(tx)
		if err != nil {
			return err
		}
		valid := map[string]bool{}
		refreshed := *pending
		refreshed.namedInboxes = map[string]string{}
		for _, row := range routes {
			valid[row.Inbox] = true
			for _, id := range row.NamedRecipients {
				refreshed.namedInboxes[id] = row.Inbox
			}
		}
		var rows []model.FediverseDelivery
		if err := queuedNotes(tx, cm.Account.ID, note["id"].(string)).Clauses(lockForUpdate).Order("created_at,id").Find(&rows).Error; err != nil {
			return err
		}
		groups := map[string][]model.FediverseDelivery{}
		for _, row := range rows {
			var envelope struct{ ID string }
			if err := json.Unmarshal([]byte(row.Payload), &envelope); err != nil {
				return err
			}
			groups[envelope.ID] = append(groups[envelope.ID], row)
		}
		for _, group := range groups {
			if err := refreshed.reconcileNote(tx, group, valid); err != nil {
				return err
			}
		}
		return nil
	})
	return nil
}

func queuedNotes(tx *gorm.DB, account, object string) *gorm.DB {
	return tx.Model(&model.FediverseDelivery{}).Where("account_id=? AND object_id=? AND activity IN ('Create Note','Update Note')", account, object)
}

// Reconcile only outstanding copies of this activity. Never replay the
// original fanout: an absent follower copy may already have succeeded.
func (p *pendingDelivery) reconcileNote(tx *gorm.DB, rows []model.FediverseDelivery, valid map[string]bool) error {
	var activity activitypub.Object
	if err := json.Unmarshal([]byte(rows[0].Payload), &activity); err != nil {
		return err
	}
	old := deliveryAddressees(activity)
	note := activity.Embedded("object")
	if note == nil {
		return errors.New("queued Note has no object")
	}
	delete(note, "inReplyTo")
	delete(note, "tag")
	for k, v := range p.activity["object"].(map[string]any) {
		note[k] = v
	}
	activity["to"], activity["cc"] = note["to"], note["cc"]
	payload, err := json.Marshal(activity)
	if err != nil {
		return err
	}
	outstanding := map[string]bool{}
	present := map[string]bool{}
	var obsolete []model.FediverseDelivery
	for _, row := range rows {
		for _, actor := range row.NamedRecipients {
			outstanding[actor] = true
		}
		if !valid[row.Inbox] {
			obsolete = append(obsolete, row)
			continue
		}
		present[row.Inbox] = true
		// A stale response cannot remove the new version. In-flight public
		// copies already have their own withdrawal records.
		if err := tx.Model(&row).Updates(map[string]any{"payload": string(payload), "parent_object_id": note.String("inReplyTo"), "named_recipients": p.recipientsAt(row.Inbox)}).Error; err != nil {
			return err
		}
	}
	for actor, inbox := range p.namedInboxes {
		// A still-queued named copy follows its actor to a new inbox.
		// Missing copies may have succeeded, even if followers are still pending.
		if old[actor] && !outstanding[actor] || !valid[inbox] || present[inbox] {
			continue
		}
		present[inbox] = true
		// Keep the activity's position relative to later edits. Attempts and
		// errors belong to a specific inbox and cannot move to a new one.
		original := rows[0]
		row := model.FediverseDelivery{
			AccountID: original.AccountID, ObjectID: original.ObjectID, Activity: original.Activity,
			ParentObjectID: note.String("inReplyTo"), Inbox: inbox, NamedRecipients: p.recipientsAt(inbox), Payload: string(payload), CreatedAt: original.CreatedAt, NextAttemptAt: time.Now(),
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
	}
	for _, row := range obsolete {
		if err := tx.Delete(&row).Error; err != nil {
			return err
		}
	}
	// A promoted Note may have rebuilt a previously discarded destination.
	if err := replaceDiscardedCreate(tx, rows[0].ObjectID); err != nil {
		return err
	}
	return model.CheckDeliveryParents(tx, rows[0].ObjectID)
}

// Private follow-ups may also hang from a public reply. Capture their IDs
// before reparenting, while the parent is locked against new replies.
func privateDescendants(tx *gorm.DB, root *model.Comment) ([]string, error) {
	if root.ArticleID != nil {
		return nil, nil
	}
	var ids []string
	err := tx.Raw(`WITH RECURSIVE branch AS (
 SELECT id FROM comments WHERE reply_to=?
 UNION SELECT c.id FROM comments c JOIN branch b ON c.reply_to=b.id)
 SELECT id FROM comments WHERE id IN (SELECT id FROM branch) AND private AND account_id IS NOT NULL ORDER BY id FOR UPDATE`, root.ID).Scan(&ids).Error
	return ids, err
}

// Hiding an ancestor suspends the original queue rows. Resume only surviving
// rows, preserving the submitted audience and any narrower block decisions.
// filterPrivateAudience rechecks the saved grant and inbox before sending.
func refreshPrivateFollowUps(tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var replies []model.Comment
	if err := tx.Where("id IN ?", ids).Find(&replies).Error; err != nil {
		return err
	}
	for _, cm := range replies {
		visible, err := visibleCommentAncestors(tx, &cm)
		if err != nil {
			return err
		}
		changes := map[string]any{"held_for_parent": !visible}
		if visible {
			var target string
			if cm.ReplyTo != nil {
				var parent model.Comment
				if err := tx.Take(&parent, "id=?", *cm.ReplyTo).Error; err != nil {
					return err
				}
				target = firstNonEmpty(derefOrEmpty(parent.RemoteID), publishedCommentID(&parent, nil))
			} else if cm.RemotePostID != nil {
				var post model.RemotePost
				if err := tx.Take(&post, "id=?", *cm.RemotePostID).Error; err != nil {
					return err
				}
				target = post.ObjectID
				if post.Kind == model.FollowKindFeed {
					target = post.URL
				}
			}
			changes["parent_object_id"] = target
			if target == "" {
				changes["payload"] = gorm.Expr(`(payload::jsonb #- '{object,inReplyTo}')::text`)
			} else {
				changes["payload"] = gorm.Expr(`jsonb_set(payload::jsonb,'{object,inReplyTo}',to_jsonb(?::text))::text`, target)
			}
		}
		if err := queuedNotes(tx, *cm.AccountID, publishedCommentID(&cm, nil)).Updates(changes).Error; err != nil {
			return err
		}
		if visible {
			if err := model.CheckDeliveryParents(tx, publishedCommentID(&cm, nil)); err != nil {
				return err
			}
		}
	}
	return nil
}
