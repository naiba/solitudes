package router

import (
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// enqueueDelivery queues an activity on its own, for tests of the queue;
// what the site sends is queued with its save (see saveAndSend).
func enqueueDelivery(accountID string, inboxes []string, activity map[string]any) error {
	prepared, err := prepareDelivery(accountID, inboxes, activity)
	if err != nil || prepared == nil {
		return err
	}
	if err := solitudes.System.DB.Transaction(prepared.storeIn); err != nil {
		return err
	}
	wakeDeliveryWorker()
	return nil
}

// federateComment queues the activity of a comment already saved, for
// tests that store comments directly. What members send is queued with
// its save (see saveAndSend).
func federateComment(commentID, kind string) error {
	delivery, err := commentActivity(commentID, kind)
	if err != nil {
		return err
	}
	prepared, err := delivery.prepare()
	if err != nil || prepared == nil {
		return err
	}
	if err := solitudes.System.DB.Transaction(prepared.storeIn); err != nil {
		return err
	}
	wakeDeliveryWorker()
	return nil
}

// announceArticleChange queues what a save of an article tells other
// sites, for tests that change articles directly; a save queues it in its
// own transaction (see articleChangeWork).
func announceArticleChange(before, after model.Article) error {
	work, err := articleChangeWork(before, &after, false)
	if err != nil {
		return err
	}
	return saveAndSend(work, func(*gorm.DB) error { return nil })
}

// resendReplyWebmentions queues again what a reply sent, as its deletion
// does (see deleteCommentAndWithdraw).
func resendReplyWebmentions(commentID string) error {
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error { return resendReplyWebmentionsIn(tx, commentID) }); err != nil {
		return err
	}
	wakeOutgoingWebmentionWorker()
	return nil
}

// sendReaction queues the activity of a reaction already saved, for tests
// that store reactions directly; a member's reaction is queued with its
// save (see reactToFollowedPost).
func sendReaction(reaction *model.RemoteReaction, post *model.RemotePost, undo bool) error {
	prepared, err := reactionDelivery(reaction, post, undo)
	if err != nil || prepared == nil {
		return err
	}
	if err := solitudes.System.DB.Transaction(prepared.storeIn); err != nil {
		return err
	}
	wakeDeliveryWorker()
	return nil
}
