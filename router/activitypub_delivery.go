package router

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

// A delivery is retried with a growing delay (5 minutes times the square
// of the attempts made) for about twelve hours, then marked failed: a
// server that is gone that long has usually gone for good. Failed
// deliveries stay for administrator retry or discard for 30 days.
// A missing row after cleanup cannot establish successful delivery.
const maxDeliveryAttempts = 8

// preparedDelivery is an activity checked and ready to queue: read outside
// the transaction that stores it (storeIn), so what a member sends is
// saved and queued together (see saveAndSend). Saved first and queued
// after, a queueing that failed left on this site what other servers
// never got, with a log line to show for it.
type preparedDelivery struct {
	accountID, kind, objectID string
	activity                  map[string]any
	withdrawn                 []string
	rows                      []model.FediverseDelivery
	resolveFollowers          bool
	pollTally                 bool
	// Non-nil on edits that must reconcile named destinations. An empty
	// map means this edit adds the first mentions.
	previousMentions map[string]string
	quoteAuthor      string
	// replaces names the account's activities this one replaces, queued
	// or failed (see profileUpdateDelivery), with or without rows.
	replaces string
}

// Only rebuild destinations that came from a follower lookup. A public cc
// also occurs on deliveries to an explicit inbox and does not grant fanout.
func prepareFollowerDelivery(accountID string, inboxes []string, activity map[string]any) (*preparedDelivery, error) {
	delivery, err := prepareDelivery(accountID, inboxes, activity)
	if delivery != nil {
		delivery.resolveFollowers = true
	}
	return delivery, err
}

// prepareDelivery prepares one signed POST per distinct inbox (the worker
// signs at send time, so a queued activity survives key rotation); nil
// when there is nothing to store.
func prepareDelivery(accountID string, inboxes []string, activity map[string]any) (*preparedDelivery, error) {
	return prepareDeliveryWithBlocks(accountID, inboxes, activity, blockedHostsAmong)
}

func prepareDeliveryWithBlocks(accountID string, inboxes []string, activity map[string]any, lookup blockedHostLookup) (*preparedDelivery, error) {
	payload, err := json.Marshal(activity)
	if err != nil {
		return nil, err
	}
	name, objectID := activitypub.DeliveryKey(activity)
	// withdrawn lists the kinds of queued activities of the same account
	// about the same object this one takes back.
	var withdrawn []string
	kind, _ := activity["type"].(string)
	switch kind {
	case "Delete":
		// Sent after the Delete, a Create waiting for a retry brought
		// the deleted content back.
		withdrawn = []string{"Create", "Update", "Add", "Remove", "QuoteRequest"}
	case "Undo":
		// An Undo is keyed by what the activity it withdraws is about (see
		// DeliveryKey). Keyed by the withdrawn activity's own id, it went
		// first while a Like or Follow waited for a retry: the server
		// ignored it, and the like or follow arrived after it and stayed.
		if undone := activitypub.Object(activity).Embedded("object"); undone != nil {
			if undoneKind, _ := undone["type"].(string); undoneKind != "" {
				withdrawn = []string{undoneKind}
			}
		}
	}
	seen := map[string]bool{}
	var distinct, hosts []string
	for _, inbox := range inboxes {
		if inbox == "" || seen[inbox] || validateFetchURL(inbox) != nil {
			continue
		}
		seen[inbox] = true
		distinct = append(distinct, inbox)
		hosts = append(hosts, inboxHost(inbox))
	}
	// One lookup for every inbox: one per inbox made each article and
	// comment of an author followed on 200 servers wait for 200 queries.
	blocked, err := lookup(hosts)
	if err != nil {
		return nil, err
	}
	var parent string
	if name == "Create Note" {
		parent = activitypub.Object(activity).Embedded("object").String("inReplyTo")
	}
	var rows []model.FediverseDelivery
	for i, inbox := range distinct {
		if blocked[hosts[i]] {
			continue
		}
		rows = append(rows, model.FediverseDelivery{AccountID: accountID, Inbox: inbox, Payload: string(payload), Activity: name, ObjectID: objectID, ParentObjectID: parent, NextAttemptAt: time.Now()})
	}
	// Follow and its responses name the counterparty inside the activity,
	// outside the usual Note audience. Retain it for inbox changes too.
	if len(rows) == 1 {
		a := activitypub.Object(activity)
		var recipient string
		switch kind {
		case "Follow":
			recipient = activitypub.ID(a["object"])
		case "Undo":
			if follow := a.Embedded("object"); follow.Type() == "Follow" {
				recipient = activitypub.ID(follow["object"])
			}
		case "Reject", "Accept":
			recipient = activitypub.ID(a.Embedded("object")["actor"])
		}
		if recipient != "" && sameHost(recipient, rows[0].Inbox) {
			rows[0].NamedRecipients = []string{recipient}
		}
	}
	if len(rows) == 0 && len(withdrawn) == 0 {
		return nil, nil
	}
	return &preparedDelivery{accountID: accountID, kind: kind, objectID: objectID, activity: activity, withdrawn: withdrawn, rows: rows}, nil
}

// storeIn queues the delivery in tx, through tx only (see outgoingWork); a
// nil delivery stores nothing. The caller wakes the worker once tx is
// committed (wakeDeliveryWorker).
func (p *preparedDelivery) storeIn(tx *gorm.DB) error {
	if p == nil {
		return nil
	}
	rows, err := p.currentRows(tx)
	if err != nil {
		return err
	}
	if p.pollTally {
		return p.storePollTally(tx, rows)
	}
	accountID, kind, objectID, withdrawn, activity := p.accountID, p.kind, p.objectID, p.withdrawn, p.activity
	if p.replaces != "" {
		if err := tx.Where("account_id = ? AND activity = ?", accountID, p.replaces).Delete(&model.FediverseDelivery{}).Error; err != nil {
			return err
		}
	}
	// What it withdraws goes even when nobody is left to send it to
	// (the followers left meanwhile): queued, waiting for a retry or
	// kept as failed, it went out once its server came back.
	if len(withdrawn) > 0 && objectID != "" {
		if err := tx.Where("account_id = ? AND object_id = ? AND split_part(activity, ' ', 1) IN ?", accountID, objectID, withdrawn).
			Delete(&model.FediverseDelivery{}).Error; err != nil {
			return err
		}
	}
	if kind == "Delete" && objectID != "" {
		// A normal withdrawal ends this generation, including abandoned routes.
		if err := tx.Where("object_digest=sha256(convert_to(?,'UTF8'))", objectID).Delete(&model.DiscardedCreate{}).Error; err != nil {
			return err
		}
	}
	if kind == "Delete" && (strings.HasPrefix(objectID, commentObjectID("")) || strings.HasPrefix(objectID, articleObjectID(""))) && activitypub.Object(activity).IsPublic() {
		rows, err = p.withdrawDeliveredNotes(tx, rows)
		if err != nil {
			return err
		}
	}
	// What failed about the object holds older content, and an
	// administrator retrying it sent it after this Update: the server
	// showed the old content again. A failed Update goes (this one
	// carries the whole object); a failed Create takes the new content.
	// Deliveries still waiting are left: they go before this one.
	if kind == "Update" && objectID != "" {
		if p.previousMentions != nil {
			if err := p.reconcileArticleMentions(tx, rows); err != nil {
				return err
			}
		}
		if err := tx.Where("account_id = ? AND object_id = ? AND failed AND split_part(activity, ' ', 1) = 'Update'", accountID, objectID).
			Delete(&model.FediverseDelivery{}).Error; err != nil {
			return err
		}
		var creates []model.FediverseDelivery
		if err := tx.Where("account_id = ? AND object_id = ? AND failed AND split_part(activity, ' ', 1) = 'Create'", accountID, objectID).
			Find(&creates).Error; err != nil {
			return err
		}
		for i := range creates {
			var queued map[string]any
			if err := json.Unmarshal([]byte(creates[i].Payload), &queued); err != nil {
				continue
			}
			queued["object"] = activity["object"]
			if strings.HasPrefix(objectID, articleObjectID("")) {
				queued["cc"] = activity["cc"]
			}
			rewritten, err := json.Marshal(queued)
			if err != nil {
				return err
			}
			// An administrator can retry this Create. Its dependency must
			// follow the replacement Note just as it does during promotion.
			changes := map[string]any{"payload": string(rewritten)}
			if creates[i].Activity == "Create Note" {
				changes["parent_object_id"] = activitypub.Object(activity).Embedded("object").String("inReplyTo")
			}
			if err := tx.Model(&creates[i]).Updates(changes).Error; err != nil {
				return err
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}
	// Bound PostgreSQL bind parameters without splitting the save transaction.
	if err := tx.CreateInBatches(&rows, 500).Error; err != nil {
		return err
	}
	if (kind == "Create" || p.previousMentions != nil) && objectID != "" {
		if err := replaceDiscardedCreate(tx, objectID); err != nil {
			return err
		}
		if rows[0].ParentObjectID != "" {
			return model.CheckDeliveryParents(tx, objectID)
		}
	}
	return nil
}

// A fresh Create owns ordering only for its actual destinations. This
// also applies when promotion or an inbox change reconstructs a copy.
func replaceDiscardedCreate(tx *gorm.DB, objectID string) error {
	return tx.Exec(`DELETE FROM discarded_creates c WHERE c.object_digest=sha256(convert_to(?,'UTF8'))
 AND EXISTS (SELECT 1 FROM fediverse_deliveries d WHERE d.object_id=? AND d.activity LIKE 'Create %'
 AND c.inbox_digest=sha256(convert_to(d.inbox,'UTF8')))`, objectID, objectID).Error
}

// followerInboxes lists where an actor's followers receive posts, one
// shared inbox per server instead of one request per follower. Each inbox
// is listed once: every follower was read and listed, 5000 rows for 200
// servers on each article and comment of a popular author.
func followerInboxes(accountID string) ([]string, error) {
	return readFollowerInboxes(solitudes.System.DB, accountID, false)
}

func readFollowerInboxes(db *gorm.DB, accountID string, lock bool) ([]string, error) {
	var inboxes []string
	// A follower whose account is blocked is left out: its follow is
	// removed when it is blocked (applyFediverseBlock), and until that
	// cleanup ran (it can fail, see cleanUpAfterBlocks) it still got the
	// author's public posts. A blocked server is left out when
	// the delivery is queued (prepareDelivery).
	// Keep delivery on the actor’s origin. Prefer a same-host shared
	// inbox and fall back to the personal one, keeping fanout grouped in SQL.
	origin := func(column string) string {
		// Match sameHost: strip only the default port for this scheme.
		scheme := "lower(split_part(" + column + ",':',1))"
		return scheme + " || ':' || regexp_replace(" + queueHostSQL(column) + ",CASE WHEN " + scheme + "='https' THEN ':443$' ELSE ':80$' END,'')"
	}
	actorHost := origin("actor_id")
	locking := ""
	if lock {
		locking = " ORDER BY actor_id FOR SHARE"
	}
	if err := db.Raw(`SELECT destination FROM (SELECT CASE WHEN `+origin("shared_inbox")+` = `+actorHost+` THEN shared_inbox ELSE inbox END AS destination,created_at FROM fediverse_followers
        WHERE account_id = ? AND NOT pending AND `+origin("inbox")+` = `+actorHost+` AND NOT EXISTS (SELECT 1 FROM fediverse_blocks b WHERE b.kind = ? AND b.target = fediverse_followers.actor_id)
		`+locking+`) destinations GROUP BY 1 ORDER BY min(created_at)`, accountID, model.FediverseBlockActor).Scan(&inboxes).Error; err != nil {
		return nil, err
	}
	return inboxes, nil
}

// inboxHost is the server of an inbox address, as blocks name it.
func inboxHost(inbox string) string {
	parsed, err := url.Parse(inbox)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

func newActivityID(accountID string) string {
	return actorID(accountID) + "#activities/" + uuid.NewString()
}

// federateArticle tells followers and mentioned accounts that an article was
// published ("Create"), edited ("Update") or withdrawn ("Delete"). Pages,
// restricted articles and authors without a fediverse identity are skipped.
//
// It returns why the activity could not be queued, nil when there was
// nothing to queue. A save queues it in its own transaction instead (see
// articleDelivery and articleChangeWork).
func federateArticle(article *model.Article, kind string) error {
	hadMentions := len(article.FederationMentions) > 0 || article.MentionNextAttemptAt != nil || article.MentionFailures != 0
	prepared, err := articleDelivery(article, kind)
	if err != nil {
		return err
	}
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if hadMentions || len(article.FederationMentions) > 0 || article.MentionNextAttemptAt != nil {
			if err := tx.Model(article).Select("FederationMentions", "MentionRetries", "MentionNextAttemptAt", "MentionFailures").UpdateColumns(article).Error; err != nil {
				return err
			}
		}
		return prepared.storeIn(tx)
	}); err != nil {
		return err
	}
	wakeDeliveryWorker()
	return nil
}

// Mastodon delivers the post and its edits to the quoted author independently
// of the consent request. This is a silent recipient, not a visible @mention.
func quotedRecipient(a *model.Article) string {
	if localQuoteReference(a.Quote) || a.Quote == "" || a.Rejected || personalBlock(&a.Author, a.QuoteAuthor) {
		return ""
	}
	return a.QuoteAuthor
}

// articleDelivery prepares an article's activity (see federateArticle), nil
// when there is nothing to send.
func articleDelivery(article *model.Article, kind string) (*preparedDelivery, error) {
	article.MentionRetries, article.MentionNextAttemptAt, article.MentionFailures = nil, nil, 0
	return prepareArticleDelivery(article, kind, true)
}

func prepareArticleDelivery(article *model.Article, kind string, discover bool) (*preparedDelivery, error) {
	if article.AuthorID == nil || article.TemplateID != solitudes.ArticleTemplateID {
		return nil, nil
	}
	var author model.Account
	if err := solitudes.System.DB.Take(&author, "id = ?", *article.AuthorID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	// A paused author's articles are still withdrawn (see
	// federatedCommentArticle): deleted while the author was paused, an
	// article stayed on other servers for good. So are they while
	// ActivityPub is switched off (see mayWithdraw).
	if !isFederated(&author) && !(kind == "Delete" && mayWithdraw(&author)) {
		return nil, nil
	}
	article.Author = author
	inboxes, err := followerInboxes(author.ID)
	if err != nil {
		return nil, err
	}
	// A mention can be the only route. Deletes also cancel outstanding
	// deliveries and consume receipts after the last follower has left.
	previous := article.FederationMentions
	quoteAuthor := quotedRecipient(article)
	var named map[string]string
	var activity map[string]any
	if kind != "Create" {
		activity = withContext(map[string]any{
			"id": newActivityID(author.ID), "type": kind, "actor": actorID(author.ID),
			"to": []string{activitypub.PublicAudience}, "cc": []string{actorID(author.ID) + "/followers"},
		})
	}
	if kind == "Delete" {
		activity["object"] = map[string]any{"id": articleObjectIDOf(article), "type": "Tombstone"}
	} else {
		if !article.Public() {
			return nil, nil
		}
		if len(inboxes) == 0 && quoteAuthor == "" && len(previous) == 0 && (!discover || strings.Count(article.Content, "@") < 2) {
			return nil, nil
		}
		obj := articleBodyObject(article)
		if err := addInteractionTotals(solitudes.System.DB, map[string]map[string]any{article.ID: obj}); err != nil {
			return nil, err
		}
		named, err = prepareArticleMentions(article, obj, discover)
		if err != nil {
			return nil, err
		}
		if quoteAuthor != "" && named[quoteAuthor] == "" {
			inbox, err := addresseeInbox(quoteAuthor)
			if err != nil {
				return nil, err
			}
			if inbox != "" {
				if named == nil {
					named = map[string]string{}
				}
				named[quoteAuthor] = inbox
			}
		}
		for _, inbox := range named {
			inboxes = append(inboxes, inbox)
		}
		if kind == "Create" {
			activity = articleCreateActivity(obj)
		} else {
			activity["object"], activity["cc"] = completeArticleObject(article, obj, kind), obj["cc"]
		}
		withQuoteContext(activity)
	}
	pending := pendingDelivery{accountID: author.ID, inboxes: inboxes, namedInboxes: named, activity: activity}
	delivery, err := pending.prepare()
	if err != nil {
		return nil, err
	}
	if kind == "Update" && (len(previous) > 0 || len(named) > 0) {
		// Removing the last mention must still cancel its outstanding copies.
		if delivery == nil {
			delivery = &preparedDelivery{accountID: author.ID, objectID: articleObjectIDOf(article), kind: kind, activity: activity}
		}
		delivery.quoteAuthor = quoteAuthor
		delivery.previousMentions = previous
		if previous == nil {
			delivery.previousMentions = map[string]string{}
		}
	}
	return delivery, nil
}

// A complete Update must clear fields absent after a format change.
// Omission means keep the old value to a partial Update receiver.
func deliveryArticleObject(article *model.Article, kind string) map[string]any {
	return completeArticleObject(article, articleObject(article), kind)
}

func completeArticleObject(article *model.Article, obj map[string]any, kind string) map[string]any {
	if kind == "Update" {
		// Mastodon also needs an explicit edit time within the first minute.
		obj["updated"] = articleActivityTime(article).UTC().Format(activityEditTime)
		for key, empty := range map[string]any{"name": "", "summary": "", "attachment": []any{}, "image": []any{}, "tag": []any{}} {
			if _, ok := obj[key]; !ok {
				obj[key] = empty
			}
		}
	}
	return obj
}

// activityEditTime is the format of an Update's edit time: to the
// millisecond, so two edits in the same second are told apart.
const activityEditTime = "2006-01-02T15:04:05.000Z07:00"

// pendingDelivery is an activity ready to queue for its inboxes.
type pendingDelivery struct {
	namedInboxes map[string]string
	accountID    string
	inboxes      []string
	activity     map[string]any
}

// articleCommentWithdrawals prepares the Deletes of the comments members
// published under an article that leaves the fediverse (deleted, or no
// longer public), queued in the transaction that saves that (see
// articleChangeWork). Servers keep replies when the post they answer
// goes: the comments stayed there, pointing at an address that answers
// 404. They are prepared while the comments still exist.
//
// The comments are withdrawn under the ids other servers know: those of
// the article's generation as given. Read back from the database, it was
// the next one already when the save that withdrew the article took it.
//
// A read that fails is an error, and the save or deletion waits: taken
// for "nobody", a failed read left a comment's followers, or the person
// it answered, with the comment.
func articleCommentWithdrawals(article *model.Article) ([]*preparedDelivery, error) {
	db := solitudes.System.DB
	articleID := article.ID
	var comments []model.Comment
	if err := db.Preload("Account").Where("article_id = ? AND source = '' AND is_spam = false AND account_id IS NOT NULL", articleID).Find(&comments).Error; err != nil {
		return nil, err
	}
	var withdrawals []*preparedDelivery
	for i := range comments {
		comment := &comments[i]
		if comment.LocalOnly || !mayWithdraw(comment.Account) {
			continue
		}
		audience := commentAudience(comment, article)
		inboxes, err := followerInboxes(audience)
		if err != nil {
			return nil, err
		}
		named := map[string]string{}
		if comment.ReplyTo != nil {
			parent, err := parentComment(db.Select("remote_author_url"), *comment.ReplyTo)
			if err != nil {
				return nil, err
			}
			if parent != nil && parent.RemoteAuthorURL != "" {
				inbox, err := addresseeInbox(parent.RemoteAuthorURL)
				if err != nil {
					return nil, err
				}
				if inbox != "" {
					inboxes = append(inboxes, inbox)
					named[parent.RemoteAuthorURL] = inbox
				}
			}
		}
		// Queued with nobody to send to as well: the Delete takes back
		// what is still queued about the comment (see preparedDelivery.storeIn).
		author := actorID(comment.Account.ID)
		activity := map[string]any{"@context": "https://www.w3.org/ns/activitystreams", "id": newActivityID(comment.Account.ID), "type": "Delete",
			"actor": author, "to": []string{activitypub.PublicAudience}, "cc": []string{actorID(audience) + "/followers"},
			"object": map[string]any{"id": publishedCommentID(comment, article), "type": "Tombstone"}}
		prepared, err := (&pendingDelivery{accountID: comment.Account.ID, inboxes: inboxes, namedInboxes: named, activity: activity}).prepare()
		if err != nil {
			return nil, err
		}
		if prepared != nil {
			withdrawals = append(withdrawals, prepared)
		}
	}
	return withdrawals, nil
}

// republishedComments prepares again, oldest first (answers after what
// they answer), the Creates of the comments members published under an
// article that is public again, queued in the save that publishes it
// (see articleChangeWork): withdrawn when it left the public, they stayed
// gone from other servers when only the article came back. article is
// the article as saved: read back, it was not public yet.
func republishedComments(article *model.Article) ([]*preparedDelivery, error) {
	if !activityPubEnabled() {
		return nil, nil
	}
	var comments []model.Comment
	if err := solitudes.System.DB.Preload("Account").Where("article_id = ? AND source = '' AND is_spam = false AND account_id IS NOT NULL", article.ID).
		Order("created_at, id").Find(&comments).Error; err != nil {
		return nil, err
	}
	var creates []*preparedDelivery
	for i := range comments {
		prepared, err := commentDelivery(&comments[i], article, "Create")
		if err != nil {
			return nil, err
		}
		if prepared != nil {
			creates = append(creates, prepared)
		}
	}
	return creates, nil
}

// commentActivity prepares a comment's activity for its readers on other
// servers (see federateComment), nil when the comment is not published
// there. A withdrawal is prepared while the comment can still be read and
// queued once its removal is saved (see deleteCommentAndWithdraw).
//
// A read that fails is an error: taken for "not published" or "nobody to
// tell", a reply went out answering the wrong thing or to the wrong
// people, and a removal was not withdrawn where the comment had gone.
func commentActivity(commentID, kind string) (*pendingDelivery, error) {
	comment, article, err := federatedComment(commentID, kind == "Delete")
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return commentActivityOf(comment, article, kind)
}

// commentDelivery prepares the activity of a comment as it is being saved
// (see saveAndSend), nil when the comment is not a fediverse post.
// article is the comment's article as saved, nil to read it.
func commentDelivery(comment *model.Comment, article *model.Article, kind string) (*preparedDelivery, error) {
	return prepareCommentPublication(comment, article, kind, federatedCommentArticle)
}

func prepareCommentPublication(comment *model.Comment, article *model.Article, kind string, publication func(*model.Comment, *model.Article, bool) (*model.Article, error)) (*preparedDelivery, error) {
	article, err := publication(comment, article, kind == "Delete")
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A private reply is sent to the people worked out now, kept with it
	// (see model.Comment.PrivateTo) for every later use.
	if kind == "Create" {
		// Only the submission handler may derive a new audience. Restoring
		// an old private reply without a snapshot cannot authorize a delivery.
		// An explicitly cleared audience is stored as whitespace. Approval
		// is local only and must never derive those recipients again.
		if comment.Private && strings.TrimSpace(comment.DirectTo) == "" && strings.TrimSpace(comment.PrivateTo) == "" {
			return nil, nil
		}
		if err := fixPrivateReplyRecipients(comment); err != nil {
			return nil, err
		}
	}
	pending, err := commentActivityOf(comment, article, kind)
	if err != nil {
		return nil, err
	}
	return pending.prepare()
}

// commentActivityOf is commentActivity for a comment already read.
func commentActivityOf(comment *model.Comment, article *model.Article, kind string) (*pendingDelivery, error) {
	object, err := commentObject(comment, article)
	if err != nil {
		return nil, err
	}
	var inboxes []string
	// A private reply goes to its named recipients, never to all followers.
	if !comment.Private {
		if inboxes, err = followerInboxes(commentAudience(comment, article)); err != nil {
			return nil, err
		}
	}
	named := map[string]string{}
	var resolved bool
	for _, addressee := range append(append([]string{}, object["to"].([]string)...), object["cc"].([]string)...) {
		inbox, err := addresseeInbox(addressee)
		// A group member may never have contacted this server before. Do not
		// commit a private reply until every named recipient has an inbox.
		if comment.Private && inbox == "" && err == nil {
			if blocked, e := lookupBlockedActor(addressee); e != nil {
				return nil, e
			} else if blocked {
				return nil, errChangedMeanwhile
			}
			ctx, cancel := context.WithTimeout(context.Background(), deliveryTimeout)
			actor, e := remoteActor(ctx, addressee, false)
			cancel()
			if e != nil {
				return nil, e
			}
			resolved = true
			inbox = actor.Inbox
			if inbox == "" || validateFetchURL(inbox) != nil {
				return nil, errors.New("missing private inbox")
			}
		}
		if err != nil {
			return nil, err
		}
		if inbox != "" {
			inboxes = append(inboxes, inbox)
			named[addressee] = inbox
		}
	}
	// An uncached participant had no handle when the Note was rendered.
	// Resolve the mentions before serializing it, or Mastodon misses the notification.
	if resolved && kind != "Delete" {
		object, err = commentObject(comment, article)
		if err != nil {
			return nil, err
		}
	}
	if kind != "Delete" {
		if err := addCommentCollections(solitudes.System.DB, comment, article, object); err != nil {
			return nil, err
		}
	}
	activity := map[string]any{"@context": "https://www.w3.org/ns/activitystreams", "id": newActivityID(comment.Account.ID),
		"type": kind, "actor": actorID(comment.Account.ID), "to": object["to"], "cc": object["cc"], "object": object}
	if (object["tag"] != nil || object["interactionPolicy"] != nil) && kind != "Delete" {
		withQuoteContext(activity)
	}
	if kind == "Delete" {
		activity["object"] = map[string]any{"id": publishedCommentID(comment, article), "type": "Tombstone"}
	}
	return &pendingDelivery{namedInboxes: named, accountID: comment.Account.ID, inboxes: inboxes, activity: activity}, nil
}

// prepare readies a pending delivery for the transaction that saves what
// it announces; nil prepares nothing.
func (p *pendingDelivery) prepare() (*preparedDelivery, error) {
	return p.prepareWithBlocks(blockedHostsAmong)
}

func (p *pendingDelivery) prepareWithBlocks(lookup blockedHostLookup) (*preparedDelivery, error) {
	if p == nil {
		return nil, nil
	}
	delivery, err := prepareDeliveryWithBlocks(p.accountID, p.inboxes, p.activity, lookup)
	if delivery != nil {
		delivery.resolveFollowers = isFollowerActivity(p.activity, broadcastOwner(p.activity, p.accountID))
		for i := range delivery.rows {
			row := &delivery.rows[i]
			row.NamedRecipients = p.recipientsAt(row.Inbox)
		}
	}
	return delivery, err
}

func (p *pendingDelivery) recipientsAt(inbox string) pq.StringArray {
	var actors pq.StringArray
	for actor, dest := range p.namedInboxes {
		if dest == inbox {
			actors = append(actors, actor)
		}
	}
	return actors
}

var deliveryWake = make(chan struct{}, 1)

func wakeDeliveryWorker() {
	select {
	case deliveryWake <- struct{}{}:
	default:
	}
}

func deliverDueActivities() {
	// Switched off, the queue waits; it is sent once federation is back on.
	if !activityPubEnabled() {
		return
	}
	client := newFediverseClient()
	defer client.CloseIdleConnections()
	// Each delivery is tried once per pass. One whose result could not be
	// written (a lock timeout) was still due and was posted again at once,
	// over and over; it waits for the next pass instead.
	var handled []string
	// What each account may send, and whether each object is still
	// published (see passChecks).
	checks := newPassChecks()
	// A server that could not be reached gets nothing more in this pass
	// (see putOffServer). Each delivery tried in turn waited for its own
	// timeout (20 seconds), and a silent server held the batch for minutes.
	var unreachableMu sync.Mutex
	unreachable := map[string]bool{}
	// Each server's share of the pass (see queuePass).
	pass := newQueuePass()
	for !draining.Load() {
		// Checked again as each delivery goes out: a block's cleanup that
		// has not run (it can fail, see cleanUpAfterBlocks), or a delivery
		// queued before the block, sent to the blocked server or account
		// anyway. Read for each batch: read once a pass, a block saved
		// during a long pass waited for the next one. A lookup that fails
		// leaves the pass for later: nothing goes out on a guess.
		blocks, err := loadFediverseBlockList()
		var refused *deliveryRefusals
		if err == nil {
			refused, err = blocks.deliveryRefusals()
		}
		if err != nil {
			log.Printf("fediverse delivery queue: %v", err)
			return
		}
		// A new batch may contain posts queued after resumption. Never use
		// a negative decision from an earlier batch to discard them.
		clear(checks.senders)
		clear(checks.published)
		var due []model.FediverseDelivery
		// An activity waits while an earlier one about the same object to
		// the same inbox is still queued: a Create retried later was
		// overtaken by its Update (ignored by a server that had no post
		// yet) and by the deliveries a pass leaves for later (see below).
		query := solitudes.System.DB.Table("fediverse_deliveries AS d").Select("d.*").Where("NOT d.failed AND NOT d.held_for_parent AND d.next_attempt_at <= ?", time.Now()).
			// A peer can accept and discard a reply whose parent has not arrived.
			// A delayed, held or failed parent still owns its place until success
			// or withdrawal. Other inboxes and remote parents are independent.
			Where(`NOT EXISTS (SELECT 1 FROM fediverse_deliveries parent WHERE d.parent_object_id <> ''
    AND parent.object_id=d.parent_object_id AND parent.inbox=d.inbox AND parent.activity LIKE 'Create %')`).
			// Per account: one member's like waiting for a retry held back
			// every other member's like of the same post.
			// A QuoteRequest carries its own instrument. Its retry must
			// neither block nor be blocked by the post's Create or Update.
			Where(`NOT EXISTS (SELECT 1 FROM fediverse_deliveries e WHERE e.inbox = d.inbox AND e.object_id = d.object_id
                AND (e.activity='QuoteRequest')=(d.activity='QuoteRequest')
                AND e.account_id = d.account_id AND d.object_id <> '' AND NOT e.failed AND (e.created_at, e.id) < (d.created_at, d.id))`)
		if len(handled) > 0 {
			query = query.Where("d.id NOT IN ?", handled)
		}
		query = leaveOutTiredSites(query, pass, "d.inbox")
		if err := query.Order("d.next_attempt_at, d.created_at, d.id").Limit(queueBatchSize).Find(&due).Error; err != nil {
			log.Printf("fediverse delivery queue: %v", err)
			return
		}
		if len(due) == 0 {
			return
		}
		// The deliveries of each server, in the order they are due; the
		// servers are sent to at once (see deliverToServers).
		var byServer queueGroups[*model.FediverseDelivery]
		full := false
		for i := range due {
			if len(handled) >= maxQueueRowsPerPass {
				full = true
				break
			}
			handled = append(handled, due[i].ID)
			keep, err := checks.maySend(&due[i])
			if err != nil {
				// Left for the next pass: any failed lookup was taken for
				// an author gone, and the delivery deleted unseen.
				log.Printf("fediverse delivery %s: %v", due[i].ID, err)
				continue
			}
			if !activityPubEnabled() {
				return
			}
			if !keep {
				// Passed over when the deletion fails: the next pass
				// checks it again.
				if err := solitudes.System.DB.Where("updated_at=?", due[i].UpdatedAt).Delete(&due[i]).Error; err != nil {
					log.Printf("fediverse delivery queue: dropping delivery %s: %v", due[i].ID, err)
				}
				continue
			}
			byServer.add(queueHost(due[i].Inbox), &due[i])
		}
		skipped := deliverToServers(&byServer, pass, func(delivery *model.FediverseDelivery) {
			// Pausing an author (here, or an administrator meanwhile)
			// deletes its queued deliveries; the ones read before were
			// still sent from memory.
			if !refused.allowQueuedDelivery(delivery) {
				return
			}
			// HTTP and HTTPS share concurrency limits, not connection failures.
			host := queueHost(delivery.Inbox)
			origin := inboxScheme(delivery.Inbox) + "://" + host
			unreachableMu.Lock()
			skip := unreachable[origin]
			unreachableMu.Unlock()
			if skip || !activityPubEnabled() {
				return
			}
			started := time.Now()
			if reached, retryAt := deliverActivity(client, delivery); !reached {
				unreachableMu.Lock()
				unreachable[origin] = true
				unreachableMu.Unlock()
				putOffServer(host, delivery, started, retryAt)
			}
		})
		for _, delivery := range skipped {
			handled = withoutSkipped(handled, []string{delivery.ID})
		}
		if full {
			return
		}
	}
}

// Recheck the row just before the POST. A slow inbox gives an admin time
// to block a recipient even within one batch. Check for new block IDs in
// the same read as cancellation, so a pending or failed cleanup cannot
// let the next delivery through. Only reload the audience on a change.
func (r *deliveryRefusals) allowQueuedDelivery(d *model.FediverseDelivery) bool {
	db := solitudes.System.DB
	var changed bool
	row := db.Raw(`SELECT EXISTS (SELECT 1 FROM fediverse_blocks WHERE id <> ALL(?::uuid[]))
 FROM fediverse_deliveries WHERE id = ? AND updated_at=? AND NOT failed AND NOT held_for_parent`, pq.Array(r.blocks.ids), d.ID, d.UpdatedAt).Row()
	if err := row.Scan(&changed); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("fediverse delivery %s: %v", d.ID, err)
		}
		return false
	}
	if changed {
		blocks, err := loadFediverseBlockList()
		if err == nil {
			r, err = blocks.deliveryRefusals()
		}
		if err != nil {
			log.Printf("fediverse delivery %s: %v", d.ID, err)
			return false
		}
	}
	// A recipient grant can disappear while this delivery waits behind a
	// slow POST to the same server. Preflight alone cannot authorize a Like.
	switch strings.SplitN(d.Activity, " ", 2)[0] {
	case "Follow", "Like", "Announce":
		ok, err := interactionStillAllowed(d)
		if err != nil {
			log.Printf("recheck interaction %s: %v", d.ID, err)
			return false
		}
		if !ok {
			return false
		}
	}
	// Rebuild article content with current anonymous fragment permissions,
	// including on retries of an old Create.
	if rest, ok := strings.CutPrefix(d.ObjectID, publicBaseURL()+"/ap/articles/"); ok && (strings.HasPrefix(d.Activity, "Create ") || strings.HasPrefix(d.Activity, "Update ")) {
		id, _, _ := splitObjectGeneration(rest)
		article, err := publicFederatedArticle(id)
		if err != nil || articleObjectIDOf(article) != d.ObjectID || article.Author.ID != d.AccountID {
			return false
		}
		var a activitypub.Object
		if json.Unmarshal([]byte(d.Payload), &a) != nil {
			return false
		}
		obj := deliveryArticleObject(article, a.Type())
		if err := addInteractionTotals(db, map[string]map[string]any{article.ID: obj}); err != nil {
			log.Printf("read interaction totals: %v", err)
			return false
		}
		withQuoteContext(a)
		// An old envelope must not authorize a removed mention on a retry.
		a["object"], a["cc"] = obj, obj["cc"]
		// At a shared destination only the addresses still on this copy
		// may acquire withdrawal receipts, even if another user follows us.
		if len(d.NamedRecipients) > 0 {
			cc := activitypub.IDs(obj["cc"])
			quoted := quotedRecipient(article)
			d.NamedRecipients = slices.DeleteFunc(d.NamedRecipients, func(id string) bool { return id != quoted && !slices.Contains(cc, id) })
		}
		payload, err := json.Marshal(a)
		if err != nil {
			return false
		}
		d.Payload = string(payload)
	}
	if rest, ok := strings.CutPrefix(d.ObjectID, commentObjectID("")); ok && (strings.HasPrefix(d.Activity, "Create ") || strings.HasPrefix(d.Activity, "Update ")) {
		id, _, valid := splitObjectGeneration(rest)
		var envelope activitypub.Object
		if !valid || json.Unmarshal([]byte(d.Payload), &envelope) != nil {
			return false
		}
		if obj := envelope.Embedded("object"); obj.IsPublic() {
			c, a, err := federatedComment(id, false)
			if err != nil || c.Private || c.DirectTo != "" || c.Account.ID != d.AccountID || publishedCommentID(c, a) != d.ObjectID || obj.String("id") != d.ObjectID {
				return false
			}
			// Blocks can change while a mention is queued. Rebuild from the
			// saved identities, never the text or a fresh WebFinger lookup.
			if a != nil && len(c.MentionTargets) != 0 {
				obj, err = commentObject(c, a)
				if err != nil {
					return false
				}
				envelope["object"], envelope["cc"] = obj, obj["cc"]
				cc := activitypub.IDs(obj["cc"])
				d.NamedRecipients = slices.DeleteFunc(d.NamedRecipients, func(id string) bool { return !slices.Contains(cc, id) })
			}
			if err = addCommentCollections(db, c, a, obj); err != nil {
				return false
			}
			payload, err := json.Marshal(envelope)
			if err != nil {
				return false
			}
			d.Payload = string(payload)
		}
	}
	refuse, err := r.refuses(d)
	if errors.Is(err, errInboxMoved) {
		// Preserve the delivery for retry without POSTing to an unowned inbox.
		if err := db.Model(d).Where("updated_at=?", d.UpdatedAt).Updates(map[string]any{"failed": true, "last_error": err.Error(), "inbox": d.Inbox}).Error; err != nil {
			log.Printf("private delivery %s: %v", d.ID, err)
		}
		return false
	}
	if err != nil {
		log.Printf("fediverse delivery %s: %v", d.ID, err)
		return false
	}
	if refuse {
		if err := db.Where("updated_at=?", d.UpdatedAt).Delete(d).Error; err != nil {
			log.Printf("fediverse delivery queue: refused delivery %s: %v", d.ID, err)
		}
		return false
	}
	return true
}

func inboxScheme(inbox string) string {
	scheme, _, _ := strings.Cut(inbox, ":")
	return strings.ToLower(scheme)
}

// putOffServer defers the remaining deliveries to an unreachable host.
// Leaving them due can fill every pass and starve reachable hosts. When
// retries run out, ordinary deliveries fail together for manual retry.
// Delete, Undo and Reject keep their own retries to allow withdrawals.
func putOffServer(host string, tried *model.FediverseDelivery, started, retryAt time.Time) {
	origin := solitudes.System.DB.Where("NOT held_for_parent AND lower(split_part(inbox,':',1))=? AND "+queueHostSQL("inbox")+"=?", inboxScheme(tried.Inbox), host).Session(&gorm.Session{})
	query := origin.Model(&model.FediverseDelivery{}).Where("NOT failed AND id <> ?", tried.ID).
		// New work and manual retries after this request began have their own budget.
		Where("updated_at <= ?", started)
	var err error
	if retryAt.IsZero() {
		// Withdrawals may be the only way to remove content already sent.
		// Give each its own retry budget even if another delivery gave up.
		withdrawals := "split_part(activity, ' ', 1) IN ('Delete','Undo','Reject')"
		later := time.Now().Add(5 * time.Minute)
		err = query.Session(&gorm.Session{}).Where(withdrawals+" AND next_attempt_at < ?", later).Update("next_attempt_at", later).Error
		if err != nil {
			log.Printf("deferring withdrawals to %s: %v", host, err)
			return
		}
		err = query.Where("NOT (" + withdrawals + ")").Updates(map[string]any{"failed": true, "last_status": 0, "last_error": "gave up with the server: " + tried.LastError}).Error
		if err == nil {
			err = refreshFailedCreates(origin)
		}
	} else {
		err = query.Where("next_attempt_at < ?", retryAt).Update("next_attempt_at", retryAt).Error
	}
	if err != nil {
		log.Printf("fediverse deliveries to %s: %v", host, err)
	}
}

// refreshFailedCreates gives the failed Creates in scope the content of
// the newest Update queued after them for the same server and object.
// preparedDelivery.storeIn rewrites a Create that had already failed when the
// Update came; one that failed later (the Update waited behind it) kept
// its old content, and an administrator retrying it sent the old content
// after the Update had gone.
func refreshFailedCreates(scope *gorm.DB) error {
	// Both individual and server-wide failures must take the dependency
	// from the same revision that supplies the new body.
	const newer = ` FROM fediverse_deliveries u
		WHERE u.account_id = fediverse_deliveries.account_id AND u.inbox = fediverse_deliveries.inbox AND u.object_id = fediverse_deliveries.object_id
		AND split_part(u.activity, ' ', 1) = 'Update' AND (u.created_at, u.id) > (fediverse_deliveries.created_at, fediverse_deliveries.id)`
	const latest = `(SELECT u.payload::jsonb -> 'object'` + newer + ` ORDER BY u.created_at DESC, u.id DESC LIMIT 1)`
	return scope.Model(&model.FediverseDelivery{}).
		Where(`failed AND split_part(activity, ' ', 1) = 'Create' AND object_id <> '' AND EXISTS (SELECT 1` + newer + `)`).
		Updates(map[string]any{
			"payload":          gorm.Expr(`jsonb_set(payload::jsonb, '{object}', ` + latest + `)::text`),
			"parent_object_id": gorm.Expr(`CASE WHEN activity='Create Note' THEN coalesce(` + latest + ` ->> 'inReplyTo','') ELSE '' END`),
		}).Error
}

// deliverToServers sends to several servers at once, each server's
// deliveries one after the other in order: a Create still reaches a
// server before the Update or Delete that follows it. Grouped by inbox
// instead, a server without a shared inbox got up to deliveryConcurrency
// requests at once, one per follower it hosts.
func deliverToServers(byServer *queueGroups[*model.FediverseDelivery], pass *queuePass, send func(*model.FediverseDelivery)) []*model.FediverseDelivery {
	return byServer.run(deliveryConcurrency, pass, send)
}

// maxQueueRowsPerPass bounds one pass of a queue. The rows it tried are
// left out of its next reads by id, and an unbounded list of them could
// pass PostgreSQL's limit of query parameters; the rest wait for the next
// pass, a minute later at most.
var maxQueueRowsPerPass = 2000

// senderState is what an account may send: everything (an author who may
// publish), what a paused account may (see maySend), or nothing.
type senderState int

const (
	senderNone senderState = iota
	senderPaused
	senderReader
	senderFederated
)

// maySend reports whether an activity (FediverseDelivery.Activity) may go
// out. A paused account sends what Mastodon accepts from a suspended one:
// withdrawals (Delete, Undo, Reject) and its own profile (the notice of the
// pause). Everything sent from a paused account once was: a Create saved
// while its author was being paused went out under the paused account.
func (s senderState) maySend(activity string) bool {
	switch s {
	case senderFederated:
		return true
	case senderReader:
		if activity == "Vote" || activity == "Create Note" || activity == "Update Note" {
			return true
		}
		fallthrough
	case senderPaused:
		switch strings.SplitN(activity, " ", 2)[0] {
		case "Delete", "Undo", "Reject":
			return true
		}
		return activity == profileUpdateActivity
	}
	return false
}

// mayStillSend reports what an account's queued deliveries may be (see
// senderState). An author who lost the right while ActivityPub was off
// was never paused, and the queue sent the old articles once it was back
// on; such an author is paused now, which queues the notice.
//
// Only an author who is gone (not found) or may not send says no; a lookup
// that failed is an error, and the delivery waits.
//
// Reconcile a change of eligibility at most once per account per pass.
func (c *passChecks) mayStillSend(accountID string) (senderState, error) {
	for {
		var account model.Account
		if err := solitudes.System.DB.Take(&account, "id = ?", accountID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return senderNone, nil
			}
			return senderNone, err
		}
		if isFederated(&account) {
			return senderFederated, nil
		}
		if isReaderActor(&account) {
			return senderReader, nil
		}
		if isSuspendedActor(&account) {
			return senderPaused, nil
		}
		// A failed pause is not a missing author. Remember the failure for
		// later batches too, or a second withdrawal is discarded silently.
		if err, tried := c.synced[accountID]; tried {
			return senderNone, err
		}
		err := reconcileFederationState(accountID)
		c.synced[accountID] = err
		if err != nil {
			return senderNone, err
		}
		// Re-read the committed result, including a concurrent resumption.
	}
}

// Cache eligibility only for the rows already read in one batch. An
// account can resume and enqueue a new post during this pass. Synchronize
// its federation state at most once per pass, even for large backlogs.
type passChecks struct {
	senders   map[string]senderState
	synced    map[string]error
	published map[string]bool
}

func newPassChecks() *passChecks {
	return &passChecks{senders: map[string]senderState{}, synced: map[string]error{}, published: map[string]bool{}}
}

// maySend reports whether a due delivery may still go out; false drops it.
func (c *passChecks) maySend(delivery *model.FediverseDelivery) (bool, error) {
	state, known := c.senders[delivery.AccountID]
	if !known {
		var err error
		if state, err = c.mayStillSend(delivery.AccountID); err != nil {
			return false, fmt.Errorf("author: %w", err)
		}
		c.senders[delivery.AccountID] = state
	}
	// Accept is otherwise forbidden for readers (in particular Accept Follow).
	// Validate the actual request and grant again at the network boundary.
	if state == senderReader && delivery.Activity == "Accept QuoteRequest" {
		var activity activitypub.Object
		if err := json.Unmarshal([]byte(delivery.Payload), &activity); err != nil {
			return false, err
		}
		if !strings.HasPrefix(activitypub.ID(activity.Embedded("object")["object"]), commentObjectID("")) {
			return false, nil
		}
		return quoteAcceptanceAllowed(delivery, activity)
	}
	if !state.maySend(delivery.Activity) {
		return false, nil
	}
	// A reader's other Notes (including queued messages from an earlier
	// role) are never authorized. publishedNow rechecks comment eligibility.
	if state == senderReader && (delivery.Activity == "Create Note" || delivery.Activity == "Update Note") && !strings.HasPrefix(delivery.ObjectID, commentObjectID("")) {
		return false, nil
	}
	switch strings.SplitN(delivery.Activity, " ", 2)[0] {
	case "Add", "Remove":
		id, generation, ok := splitObjectGeneration(strings.TrimPrefix(delivery.ObjectID, articleObjectID("")))
		if !ok || uuid.Validate(id) != nil {
			return false, nil
		}
		var n int64
		err := solitudes.System.DB.Model(&model.Article{}).Where("id=? AND author_id=? AND visibility='public' AND federation_generation=? AND pinned=?", id, delivery.AccountID, generation, delivery.Activity == "Add").Count(&n).Error
		return n > 0, err
	case "Follow", "Like", "Announce":
		return interactionStillAllowed(delivery)
	case "Create", "Update":
	default:
		return true, nil
	}
	published, known := c.published[delivery.ObjectID]
	if !known {
		var err error
		if published, err = publishedNow(delivery.ObjectID); err != nil {
			return false, fmt.Errorf("object: %w", err)
		}
		c.published[delivery.ObjectID] = published
	}
	return published, nil
}

func quoteAcceptanceAllowed(delivery *model.FediverseDelivery, activity activitypub.Object) (bool, error) {
	request := activity.Embedded("object")
	if activity.Type() != "Accept" || request.Type() != "QuoteRequest" || activitypub.ID(activity["actor"]) != actorID(delivery.AccountID) {
		return false, nil
	}
	g, err := activeQuoteGrant(solitudes.System.DB, strings.TrimPrefix(delivery.ObjectID, quoteStamp("")))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return g.AccountID == delivery.AccountID && delivery.ObjectID == quoteStamp(g.ID) && activitypub.ID(activity["result"]) == delivery.ObjectID &&
		request.String("id") == g.RequestID && activitypub.ID(request["actor"]) == g.Actor && activitypub.ID(request["object"]) == g.Target &&
		activitypub.ID(request["instrument"]) == g.Quote && sameHost(g.Actor, delivery.Inbox), nil
}

func interactionStillAllowed(delivery *model.FediverseDelivery) (bool, error) {
	// Queue rows, including restored failures, are not authority to
	// repeat a superseded Follow or an interaction with a withdrawn post.
	var activity activitypub.Object
	if err := json.Unmarshal([]byte(delivery.Payload), &activity); err != nil {
		return false, err
	}
	id := activity.String("id")
	if id == "" {
		return false, nil
	}
	var count int64
	db := solitudes.System.DB
	if activity.Type() == "Follow" {
		err := db.Model(&model.FollowedSource{}).Where("kind='fediverse' AND account_id=? AND target=? AND follow_activity_id=? AND state=?", delivery.AccountID, delivery.ObjectID, id, model.FollowStatePending).Count(&count).Error
		return count > 0, err
	}
	if activity.Type() == "Announce" && strings.HasPrefix(delivery.ObjectID, commentObjectID("")) {
		subject, err := readLocalSubject(db, delivery.ObjectID, false)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var sender model.Account
		err = db.Model(&model.Account{}).Select("accounts.*").Joins("JOIN comment_reactions r ON r.account_id=accounts.id").
			Where("r.account_id=? AND r.comment_id=? AND r.kind='announce' AND r.source=? AND r.target=?", delivery.AccountID, subject.comment.ID, id, delivery.ObjectID).Limit(1).Find(&sender).Error
		return canShareComment(subject.article, subject.comment, subject.Author, &sender), err
	}
	if activity.Type() == "Announce" && strings.HasPrefix(delivery.ObjectID, articleObjectID("")) {
		source, err := quotedArticle(db, delivery.ObjectID, false)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var sender model.Account
		err = db.Model(&model.Account{}).Select("accounts.*").Joins("JOIN article_actions r ON r.account_id=accounts.id").
			Where("r.account_id=? AND r.article_id=? AND r.kind='announce' AND r.activity_id=? AND r.target=?", delivery.AccountID, source.ID, id, delivery.ObjectID).Limit(1).Find(&sender).Error
		return canShare(source, &sender), err
	}
	err := db.Table("remote_reactions r").Joins("JOIN remote_posts p ON p.id=r.post_id").Where("r.account_id=? AND r.activity_id=? AND r.kind=? AND p.object_id=? AND p.deleted_at IS NULL", delivery.AccountID, id, strings.ToLower(activity.Type()), delivery.ObjectID).Where("NOT "+hiddenPostBranch("p.id")).Where(privatePostCondition("p"), delivery.AccountID).Count(&count).Error
	return count > 0, err
}

// deliverActivity sends one queued activity. A 2xx answer ends the delivery;
// a permanent refusal (4xx other than 401, 408 and 429) marks it failed at once; anything
// else is retried until the last attempt fails.
//
// It reports whether the server answered at all and, when it did not,
// when it is tried again (zero when the delivery was given up).
// A delivery its author's key could not sign never asked the server and
// says nothing of it: it reports the server reached (see authorKeyError).
//
// When this site could not send (its proxy or resolver failed), the server
// was never asked: the delivery is put off without an attempt counted, and
// never given up during the local grace period. A proxy outage of half a day
// gave every server's queue up, deliveries never tried among them.
func deliverActivity(client *http.Client, delivery *model.FediverseDelivery) (reached bool, retryAt time.Time) {
	// A retry or replacement during the POST owns a new version of this row.
	db := solitudes.System.DB.Where("updated_at=?", delivery.UpdatedAt).Session(&gorm.Session{})
	// A stale attempt must not postpone or abandon other work on this host.
	save := func(values map[string]any) bool {
		result := db.Model(delivery).Updates(values)
		if result.Error != nil {
			log.Printf("fediverse delivery %s: %v", delivery.ID, result.Error)
		}
		return result.Error == nil && result.RowsAffected == 1
	}
	receipt, err := reserveNoteWithdrawal(delivery)
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("reserve withdrawal for %s: %v", delivery.ID, err)
		}
		return true, time.Time{}
	}
	started := time.Now()
	status, err := postActivity(client, delivery)
	elapsed := time.Since(started)
	// Once the POST was written, losing the response leaves delivery
	// uncertain. Keep its recipients for Delete even if this row was replaced.
	var uncertain unacknowledgedPost
	if receipt != nil && !errors.As(err, &uncertain) && (err != nil || status >= 300) {
		// Retire only this attempt. A withdrawal may already have consumed it.
		if cleanup := solitudes.System.DB.Delete(receipt).Error; cleanup != nil {
			log.Printf("retire withdrawal for %s: %v", delivery.ID, cleanup)
		}
	}
	// See outgoing_failures.go: this site's failures only put the
	// delivery off, until the grace has passed.
	putOff, since := takeLocalFailure(err, delivery.LocalFailureSince, time.Now())
	recordDelivery(elapsed, err == nil && status < 300, putOff)
	if putOff {
		retryAt = time.Now().Add(localFailureRetryDelay)
		if !save(map[string]any{"next_attempt_at": retryAt, "last_status": 0, "last_error": err.Error(),
			"local_failure_since": since}) {
			return true, time.Time{}
		}
		// An author's key that could not be read or used concerns that
		// author only: taken for the server's unreachability, one broken
		// key put off every other author's deliveries to the server.
		var keyFailure authorKeyError
		var unreachable inboxUnreachableError
		return errors.As(err, &keyFailure) || !errors.As(err, &unreachable), retryAt
	}
	var unreachable inboxUnreachableError
	reached = !errors.As(err, &unreachable)
	if err == nil && status < 300 {
		if err := db.Delete(delivery).Error; err != nil {
			log.Printf("fediverse delivery %s was sent but stays queued: %v", delivery.ID, err)
		}
		return reached, time.Time{}
	}
	message := http.StatusText(status)
	if err != nil {
		message = err.Error()
	}
	delivery.LastError = message
	delivery.Attempts++
	// 401 is what a server answers while it cannot fetch this site's key,
	// 408 a timeout: both pass, as Mastodon retries them with 429. Taken
	// as refusals, such deliveries were given up at the first try.
	refused := err == nil && status >= 400 && status < 500 &&
		status != http.StatusTooManyRequests && status != http.StatusUnauthorized && status != http.StatusRequestTimeout
	if refused || delivery.Attempts >= maxDeliveryAttempts {
		log.Printf("fediverse delivery to %s failed after %d attempts (status %d, %v)", delivery.Inbox, delivery.Attempts, status, err)
		if !save(map[string]any{"attempts": delivery.Attempts, "failed": true, "last_status": status, "last_error": message,
			"local_failure_since": since}) {
			return true, time.Time{}
		}
		// See refreshFailedCreates: the Update queued behind this Create
		// holds the newer content. The successful write advanced updated_at,
		// so only the failed state and id still identify this Create.
		if err := refreshFailedCreates(solitudes.System.DB.Where("id = ?", delivery.ID)); err != nil {
			log.Printf("fediverse delivery %s: %v", delivery.ID, err)
		}
		return reached, time.Time{}
	}
	delay := time.Duration(delivery.Attempts*delivery.Attempts) * 5 * time.Minute
	retryAt = time.Now().Add(delay)
	if !save(map[string]any{"attempts": delivery.Attempts, "next_attempt_at": retryAt, "last_status": status, "last_error": message,
		"local_failure_since": since}) {
		return true, time.Time{}
	}
	return reached, retryAt
}

func postActivity(client *http.Client, delivery *model.FediverseDelivery) (int, error) {
	// Reading or using the author's key fails on this site's side: counted
	// against the server, a database hiccup gave its deliveries up. It
	// concerns this author only (authorKeyError).
	key, err := actorKey(delivery.AccountID)
	if err != nil {
		return 0, &egress.LocalError{Err: authorKeyError{err}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), deliveryTimeout)
	defer cancel()
	body := []byte(delivery.Payload)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, delivery.Inbox, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", activitypub.ContentType)
	request.Header.Set("User-Agent", fediverseUserAgent())
	if err := activitypub.Sign(request, body, actorKeyID(delivery.AccountID), key.PrivateKeyPEM); err != nil {
		return 0, &egress.LocalError{Err: authorKeyError{err}}
	}
	// A delivery is a POST to the inbox itself. Followed, a 302 turned the
	// POST into a GET, and the page it led to, answering 200, counted as
	// delivered: a 301, 302 or 303 is the answer (retried). A 307 or 308
	// keeps the POST and is followed, as Mastodon follows them, within the
	// inbox's server (deliveryRedirectAllowed) and the client's own checks
	// (see egress.PostRedirects). The request is signed again for its new
	// address: the signature covers the host and path, and the copy of the
	// old one did not hold where the inbox moved.
	check := client.CheckRedirect
	direct := *client
	// The delivery has the time its context gives it (deliveryTimeout):
	// the fetch client's own, shorter, time ended it first.
	direct.Timeout = 0
	policy := egress.PostRedirects(func(next *http.Request, via []*http.Request) error {
		if err := deliveryRedirectAllowed(via[len(via)-1].URL, next.URL); err != nil {
			return err
		}
		if check != nil {
			if err := check(next, via); err != nil {
				return err
			}
		}
		return activitypub.Sign(next, body, actorKeyID(delivery.AccountID), key.PrivateKeyPEM)
	})
	// A redirect is the server's answer: what goes wrong after it (the
	// redirect refused, where it leads unreachable) concerns this delivery
	// only. Taken for the server being unreachable, an inbox redirecting
	// to a private address or to itself put off every delivery to its
	// server, and gave them all up once this one ran out of attempts.
	answered := false
	// net/http parses Location before CheckRedirect. Even a malformed
	// Location proves the original host answered.
	direct.Transport = requestTransport(func(req *http.Request) (*http.Response, error) {
		// Track each signed hop independently. A 307 proves reachability
		// even if the final POST completed without an acknowledgement.
		var written atomic.Bool
		trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				written.Store(true)
			}
		}}
		res, err := transportOf(client).RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
		if err != nil && res == nil && written.Load() {
			err = unacknowledgedPost{err}
		}
		if res != nil {
			answered = true
		}
		return res, err
	})
	direct.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		answered = true
		return policy(next, via)
	}
	response, err := direct.Do(request)
	if err != nil {
		if answered {
			return 0, err
		}
		return 0, inboxUnreachableError{err}
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxActivityBytes))
	return response.StatusCode, nil
}

type unacknowledgedPost struct{ error }

func (e unacknowledgedPost) Unwrap() error { return e.error }

// inboxUnreachableError is a delivery that got no answer: no connection,
// or no response in time.
type inboxUnreachableError struct{ err error }

// deliveryTimeout bounds one delivery, redirects included.
const deliveryTimeout = 20 * time.Second

// deliveryRedirectAllowed decides whether a delivery addressed to from
// follows a redirect to to: within the same server, and never from https
// to plain http. The delivery is signed again for the new address (see
// postActivity): followed to any host, an inbox could have this site's
// author sign a private message for whichever
// server it named, in plain text if it liked. An inbox that moved to
// another server requires an updated actor on that server.
func deliveryRedirectAllowed(from, to *url.URL) error {
	if !strings.EqualFold(from.Hostname(), to.Hostname()) {
		return errors.New("refused a redirect to another server: " + to.Hostname())
	}
	// Signing for another port delegates the message to another service.
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	if from.Scheme == to.Scheme && port(from) != port(to) || from.Scheme != to.Scheme && (port(from) != "80" || port(to) != "443") {
		return errors.New("refused a redirect to another service")
	}
	if from.Scheme == "https" && to.Scheme != "https" {
		return errors.New("refused a redirect from https to plain http")
	}
	return nil
}

func (e inboxUnreachableError) Error() string { return e.err.Error() }
func (e inboxUnreachableError) Unwrap() error { return e.err }

// authorKeyError is a delivery its author's key could not sign: the key
// could not be read, or not be used. The server was never asked.
type authorKeyError struct{ err error }

func (e authorKeyError) Error() string { return "author key: " + e.err.Error() }
func (e authorKeyError) Unwrap() error { return e.err }

// profileShownChanged reports whether a save (saved, from stored) changes
// what followers' servers show of a profile (see actorDocument): its name,
// introduction, links or handle. A save of anything else (a pending
// address, the directory choice) sent every follower's server an Update
// of a profile that had not changed.
func profileShownChanged(stored, saved *model.Account) bool {
	return stored.PublicFollows != saved.PublicFollows || stored.AllowFeaturing != saved.AllowFeaturing ||
		!slices.Equal(stored.FeaturedTags, saved.FeaturedTags) || !slices.Equal(stored.FeaturedAccounts, saved.FeaturedAccounts) ||
		stored.ApproveFollowers != saved.ApproveFollowers || stored.MovedTo != saved.MovedTo || !slices.Equal(stored.Aliases, saved.Aliases) ||
		stored.Nickname != saved.Nickname || stored.Bio != saved.Bio || stored.Links != saved.Links ||
		derefOrEmpty(stored.Username) != derefOrEmpty(saved.Username)
}

// profileUpdateDelivery prepares the Update of a profile as it will be
// saved (account), queued with the save (see saveAndSend): queued after,
// with failures logged, followers' servers kept the old name and bio. A
// newer profile replaces any earlier one still queued or refused: the old
// copy is out of date, and its failure would keep warning the author
// after they fixed what the server refused.
func profileUpdateDelivery(account *model.Account) (*preparedDelivery, error) {
	// Turning off the sender must not preserve an obsolete queued profile.
	if !hasActorIdentity(account) {
		return nil, nil
	}
	replacing := &preparedDelivery{accountID: account.ID, replaces: profileUpdateActivity}
	inboxes, err := followerInboxes(account.ID)
	if err != nil {
		return nil, err
	}
	if len(inboxes) == 0 {
		return replacing, nil
	}
	document, err := actorDocument(account)
	if err != nil {
		return nil, err
	}
	delete(document, "@context")
	activity := map[string]any{"@context": []any{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
		"id": newActivityID(account.ID), "type": "Update", "actor": actorID(account.ID),
		"to": []string{activitypub.PublicAudience}, "object": document}
	prepared, err := prepareFollowerDelivery(account.ID, inboxes, activity)
	if err != nil || prepared == nil {
		return replacing, err
	}
	prepared.replaces = profileUpdateActivity
	return prepared, nil
}

// profileMovedMeanwhile reports whether another save changed an account,
// read before a profile save prepared its Update (read), by the time the
// save holds it (locked), in what the Update says: sent as prepared, it
// would tell followers' servers the wrong thing.
func profileMovedMeanwhile(read, locked *model.Account) bool {
	return read.ReaderIdentity != locked.ReaderIdentity || (read.EmailVerifiedAt == nil) != (locked.EmailVerifiedAt == nil) || read.Role != locked.Role || (read.DisabledAt == nil) != (locked.DisabledAt == nil) ||
		(read.FederationPausedAt == nil) != (locked.FederationPausedAt == nil) || derefOrEmpty(read.Username) != derefOrEmpty(locked.Username) ||
		profileShownChanged(read, locked)
}

// Register a named public copy before releasing it to the network. A parent
// removal can replace the queue row during the POST, and withdrawal itself
// may commit before the response. Never hold a database lock across HTTP.
func reserveNoteWithdrawal(d *model.FediverseDelivery) (*model.DeliveredNote, error) {
	comment := strings.HasPrefix(d.ObjectID, commentObjectID("")) && d.Activity == "Create Note"
	article := strings.HasPrefix(d.ObjectID, articleObjectID("")) && (strings.HasPrefix(d.Activity, "Create ") || strings.HasPrefix(d.Activity, "Update ") || d.Activity == "QuoteRequest")
	if len(d.NamedRecipients) == 0 || (!comment && !article) {
		return nil, nil
	}
	var a activitypub.Object
	if err := json.Unmarshal([]byte(d.Payload), &a); err != nil {
		return nil, err
	}
	if !a.IsPublic() && d.Activity != "QuoteRequest" {
		return nil, nil
	}
	receipt := &model.DeliveredNote{DeliveryID: uuid.NewString(), AccountID: d.AccountID, ObjectID: d.ObjectID, Recipients: d.NamedRecipients}
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var current model.FediverseDelivery
		if err := tx.Clauses(lockForUpdate).Select("id").Take(&current, "id=? AND updated_at=? AND NOT failed AND NOT held_for_parent", d.ID, d.UpdatedAt).Error; err != nil {
			return err
		}
		return tx.Create(receipt).Error
	})
	return receipt, err
}
