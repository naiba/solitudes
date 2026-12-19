package router

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/webmention"
)

// ActivityPub §7.1.2 only permits expansion of collections on the original
// envelope. An embedded Note can prove the relationship, never add recipients.
func addressesCollection(a activitypub.Object, collection string) bool {
	for _, field := range []string{"to", "cc", "audience"} {
		if slices.Contains(activitypub.IDs(a[field]), collection) {
			return true
		}
	}
	return false
}

// Limit traversal to a direct reaction or the parent of an embedded reply.
// We have moderation decisions for these interactions only. A tag or target
// on an unrelated activity must not turn the site into an open relay.
func forwardingTarget(a activitypub.Object) string {
	switch a.Type() {
	case "Like", "Announce":
		return activitypub.ID(a["object"])
	case "Create", "Update":
		return activitypub.ID(a.Embedded("object")["inReplyTo"])
	}
	return ""
}

func publicForward(a activitypub.Object) bool {
	if !a.IsPublic() || a["bto"] != nil || a["bcc"] != nil {
		return false
	}
	obj := a.Embedded("object")
	if obj["bto"] != nil || obj["bcc"] != nil {
		return false
	}
	switch a.Type() {
	case "Like", "Announce":
		// An embedded copy may contain content the site has never published.
		_, ok := a["object"].(string)
		return ok
	case "Create", "Update":
		author := activitypub.ID(a["actor"])
		return obj.IsPublic() && followedObjectTypes[obj.Type()] && activitypub.ID(obj["attributedTo"]) == author && sameHost(author, obj.String("id"))
	}
	return false
}

// Bind the collection to the owner of the exact current publication and
// recheck the visible copy on retries. Older generations can still receive
// late replies locally, but must never broadcast to a new readership.
func forwardingOwner(a activitypub.Object) (*model.Account, error) {
	if !publicForward(a) {
		return nil, nil
	}
	ref := forwardingTarget(a)
	article, parent, err := localObjectFor(ref)
	if err != nil || article == nil {
		return nil, err
	}
	owner := &article.Author
	if parent != nil {
		if parent.Source != "" || parent.Private || parent.Account == nil || publishedCommentID(parent, article) != ref {
			return nil, nil
		}
		owner = parent.Account
	} else if articleObjectIDOf(article) != ref {
		return nil, nil
	}
	author := activitypub.ID(a["actor"])
	if !addressesCollection(a, actorID(owner.ID)+"/followers") || personalBlock(owner, author) || personalBlock(&article.Author, author) || !isFederated(owner) || owner.FederationPausedAt != nil {
		return nil, nil
	}
	db := solitudes.System.DB
	var count int64
	switch a.Type() {
	case "Create", "Update":
		note := a.Embedded("object")
		body := activitypub.HTMLToText(note.String("content"), maxRemoteCommentRunes)
		if body == "" {
			return nil, nil
		}
		q := publicCommentRows(db).Where("comments.article_id=? AND comments.remote_id=? AND comments.remote_author_url=? AND comments.content=?", article.ID, note.String("id"), author, body)
		if parent != nil {
			q = q.Where("comments.reply_to=?", parent.ID)
		} else {
			q = q.Where("comments.reply_to IS NULL")
		}
		err = q.Count(&count).Error
	case "Like", "Announce":
		kind := webmention.TypeLike
		if a.Type() == "Announce" {
			kind = webmention.TypeRepost
		}
		err = db.Model(&model.Webmention{}).Where("article_id=? AND remote_actor_id=? AND source=? AND type=? AND status=? AND NOT is_spam AND NOT held_while_closed", article.ID, author, a.String("id"), kind, model.WebmentionVerified).Count(&count).Error
	}
	if err != nil || count == 0 {
		return nil, err
	}
	return owner, nil
}

func eligibleForwardFollower(blocks *fediverseBlockList, owner *model.Account, author string, f *model.FediverseFollower) bool {
	return !f.Pending && f.ActorID != author && !sameHost(f.ActorID, publicBaseURL()) && !personalBlock(owner, f.ActorID) && !blocks.actor(f.ActorID) && !blocks.url(f.Inbox) && sameHost(f.ActorID, f.Inbox)
}

func forwardInboxActivity(a activitypub.Object, body []byte, sender *model.RemoteActor) error {
	ref, id := forwardingTarget(a), a.String("id")
	if (!strings.HasPrefix(ref, articleObjectID("")) && !strings.HasPrefix(ref, commentObjectID(""))) || !sameHost(id, sender.ID) || validateFetchURL(id) != nil {
		return nil
	}
	// Local object resolution uses the site's connection. Do it before
	// opening a transaction so a single-connection pool cannot deadlock.
	// The queue checks the same decision again immediately before POST.
	owner, err := forwardingOwner(a)
	if err != nil {
		return err
	}
	var queued bool
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// Consume the forwarding right even for a held reply, an omitted
		// collection or an empty audience. Replays cannot change that decision.
		key := remoteObjectKey(sender.ID, "forward:"+id)
		q := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.RemoteObjectRevocation{Key: key})
		if q.Error != nil || q.RowsAffected == 0 {
			return q.Error
		}
		if owner == nil {
			return nil
		}
		blocks, err := readFediverseBlocks(tx)
		if err != nil || blocks.actor(sender.ID) {
			return err
		}
		var followers []model.FediverseFollower
		if err := tx.Where("account_id=? AND NOT pending", owner.ID).Find(&followers).Error; err != nil {
			return err
		}
		object := id
		if a.Type() == "Create" || a.Type() == "Update" {
			object = activitypub.ID(a["object"])
		}
		now := time.Now()
		// Sign transport only. Rebuilding an activity as a local Create would
		// change its authorship and invalidate any attached proof.
		payload := string(body)
		rows := make([]model.FediverseDelivery, 0, 32)
		for i := range followers {
			f := &followers[i]
			if !eligibleForwardFollower(blocks, owner, sender.ID, f) {
				continue
			}
			rows = append(rows, model.FediverseDelivery{AccountID: owner.ID, Activity: "Forward " + a.Type(), ObjectID: object, Inbox: f.Inbox, NamedRecipients: []string{f.ActorID}, ForwardFollowID: f.FollowID, NextAttemptAt: now, Payload: payload})
		}
		if len(rows) == 0 {
			return nil
		}
		queued = true
		return tx.CreateInBatches(&rows, 32).Error
	})
	if err == nil && queued {
		wakeDeliveryWorker()
	}
	return err
}

func (r *deliveryRefusals) refuseForward(d *model.FediverseDelivery, a activitypub.Object) (bool, error) {
	author := activitypub.ID(a["actor"])
	if len(d.NamedRecipients) != 1 || r.blocks.actor(author) {
		return true, nil
	}
	owner, err := forwardingOwner(a)
	if err != nil || owner == nil || owner.ID != d.AccountID {
		return true, err
	}
	var f model.FediverseFollower
	err = solitudes.System.DB.Take(&f, "account_id=? AND actor_id=? AND inbox=? AND follow_id=?", owner.ID, d.NamedRecipients[0], d.Inbox, d.ForwardFollowID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true, nil
	}
	return err != nil || !eligibleForwardFollower(r.blocks, owner, author, &f), err
}

// A forwarding server's HTTP signature authenticates the transport, not
// the original author. Only accept public replies from a followed relay and
// require an independent, same-origin copy before storing any content.
func receiveForwardedReply(ctx context.Context, req *http.Request, body []byte, a activitypub.Object, recipient *model.Account) error {
	if (a.Type() != "Create" && a.Type() != "Update") || !publicForward(a) {
		return errUnverifiedActivity
	}
	author, id := activitypub.ID(a["actor"]), a.String("id")
	if !sameHost(author, id) || sameHost(author, publicBaseURL()) {
		return errUnverifiedActivity
	}
	params, err := activitypub.ParseSignature(req)
	if err != nil || activitypub.CheckSignatureHeaders(req, body, params) != nil {
		return errUnverifiedActivity
	}
	var relay model.RemoteActor
	db := solitudes.System.DB
	q := db.Table("remote_actors").Select("remote_actors.*").Joins("JOIN followed_sources f ON f.target=remote_actors.id").Where("key_id=? AND remote_actors.id<>? AND f.kind=? AND f.state IN ?", params.KeyID, author, model.FollowKindFediverse, []string{model.FollowStateActive, model.FollowStateFailing}).Where(activeFollowerCondition)
	if recipient != nil {
		q = q.Where("f.account_id=?", recipient.ID)
	}
	if err := q.Take(&relay).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errUnverifiedActivity
		}
		return err
	}
	blocked, err := lookupBlockedActor(relay.ID)
	if err != nil {
		return err
	}
	if blocked || !sameHost(relay.ID, forwardingTarget(a)) {
		return errUnverifiedActivity
	}
	signer, err := verifyActivitySender(ctx, req, body, activitypub.Object{"actor": relay.ID})
	if err != nil {
		return forwardingFetchError(err)
	}
	collection := signer.Followers
	if collection == "" {
		collection = signer.ID + "/followers"
	}
	if !sameHost(collection, signer.ID) || !addressesCollection(a, collection) {
		return errUnverifiedActivity
	}
	original, _, err := signedFetch(ctx, id)
	if err != nil {
		return forwardingFetchError(err)
	}
	if !reflect.DeepEqual(original, a) {
		return errUnverifiedActivity
	}
	actor, err := remoteActor(ctx, author, false)
	if err != nil {
		return forwardingFetchError(err)
	}
	note := original.Embedded("object")
	post, ok := remotePostFromObject(note, actor)
	if !ok {
		return errUnverifiedActivity
	}
	postID, err := saveOriginPost(post, note, actor)
	if err != nil {
		return err
	}
	return addPostOrigin(postID, relay.ID, "", "", time.Now())
}

func forwardingFetchError(err error) error {
	if retryDocumentFetch(err) {
		return err
	}
	return errUnverifiedActivity
}
