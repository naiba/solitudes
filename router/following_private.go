package router

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/akismet"
	"github.com/naiba/solitudes/pkg/siteurl"
)

// Followers-only posts and direct messages reach a member when they follow
// the author (and the author accepted) or when the post names them. Such a
// post is shown only to those members and administrators; a member's reply
// to it has a fixed set of recipients and no public page.

// privatePostCondition keeps rows of remote_posts (aliased as given) that an
// account may see: posts for everyone, or private posts it received. Held
// spam is out of sight of the member it is held for only (see
// RemotePostRecipient.HeldAsSpam). It takes the account id as its one
// argument.
func privatePostCondition(alias string) string {
	return privatePostFor(alias, "?")
}

// account is a placeholder or the account column of the joined subscription.
func privatePostFor(alias, account string) string {
	return "(" + alias + ".visibility NOT IN ('" + model.AudienceFollowers + "', '" + model.AudienceDirect + "')" +
		" OR EXISTS (SELECT 1 FROM remote_post_recipients x WHERE x.post_id = " + alias + ".id AND x.account_id = " + account + " AND NOT x.public_mention AND NOT x.held_as_spam))"
}

// privateCommentCondition keeps comments everyone may see and the
// account's own private replies. It takes the account id as its argument.
func privateCommentCondition(alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	return "(" + prefix + "private = false OR " + prefix + "account_id = ?)"
}

func isPublicAudience(id string) bool {
	return id == activitypub.PublicAudience || id == "as:Public" || id == "Public"
}

// audienceOf reads a post's audience from its addressing, as Mastodon
// does: public in "to" is public, in "cc" unlisted; addressed to the
// author's followers it is followers-only; otherwise it is direct.
func audienceOf(object activitypub.Object, author *model.RemoteActor) string {
	to, cc := activitypub.IDs(object["to"]), activitypub.IDs(object["cc"])
	for _, id := range append(to, activitypub.IDs(object["audience"])...) {
		if isPublicAudience(id) {
			return model.AudiencePublic
		}
	}
	for _, id := range cc {
		if isPublicAudience(id) {
			return model.AudienceUnlisted
		}
	}
	if addressesFollowers(object, author) {
		return model.AudienceFollowers
	}
	return model.AudienceDirect
}

// Blind addresses may authorize local reads but must never become
// visible participants or reply targets (see remoteAddressees).
func localAddresses(object activitypub.Object) []string {
	var ids []string
	for _, key := range []string{"to", "cc", "bto", "bcc", "audience"} {
		ids = append(ids, activitypub.IDs(object[key])...)
	}
	return ids
}

func addressesFollowers(object activitypub.Object, author *model.RemoteActor) bool {
	followers := author.Followers
	if followers == "" {
		followers = author.ID + "/followers"
	}
	for _, id := range localAddresses(object) {
		if id == followers {
			return true
		}
	}
	return false
}

// privateRecipients lists the members a private post was delivered to,
// with whether it names them: members it addresses by actor id, and for a
// followers-only post the accepted followers eligible for this discussion.
// A pending or refused follow does not count, even when another member's
// accepted follow brought the post to this server.
func privateRecipients(db *gorm.DB, object activitypub.Object, sender *model.RemoteActor) (map[string]bool, error) {
	recipients := map[string]bool{}
	var named []string
	for _, id := range localAddresses(object) {
		if accountID, ok := strings.CutPrefix(id, actorID("")); ok {
			if _, err := uuid.Parse(accountID); err == nil {
				named = append(named, accountID)
			}
		}
	}
	if len(named) > 0 {
		var accounts []model.Account
		if err := db.Where("id IN ? AND NOT coalesce(?=ANY(blocked_actors),false)", named, sender.ID).Find(&accounts).Error; err != nil {
			return nil, err
		}
		for i := range accounts {
			if isFederated(&accounts[i]) {
				recipients[accounts[i].ID] = true
			}
		}
	}
	if addressesFollowers(object, sender) {
		var followers []string
		if err := db.Table("followed_sources AS f").Where("f.target = ? AND f.kind = ? AND f.state = ?", sender.ID, model.FollowKindFediverse, model.FollowStateActive).
			Where(activeFollowerCondition).Where("NOT EXISTS(SELECT 1 FROM accounts b WHERE b.id=f.account_id AND ?=ANY(b.blocked_actors))", sender.ID).Pluck("f.account_id", &followers).Error; err != nil {
			return nil, err
		}
		for _, id := range followers {
			if _, ok := recipients[id]; !ok {
				recipients[id] = false
			}
		}
	}
	return recipients, nil
}

// discussionRootFor finds the followed post whose discussion an object
// continues: a member's reply, an answer to one, or a post kept here.
// "" is no discussion. A lookup that fails is an error: taken for "no
// discussion", a followers-only reply naming no member was dropped while
// the sender was told it was received.
func discussionRootFor(ref string) (string, error) {
	db := solitudes.System.DB
	found := func(err error) (bool, error) {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	rootOf := func(postID string) (string, error) {
		var post model.RemotePost
		if ok, err := found(db.Select("id, thread_root_id").Take(&post, "id = ?", postID).Error); !ok {
			return "", err
		}
		if post.ThreadRootID != nil {
			return *post.ThreadRootID, nil
		}
		return post.ID, nil
	}
	if rest, ok := strings.CutPrefix(ref, commentObjectID("")); ok {
		// Only real generations can establish a private discussion.
		commentID, generation, valid := splitObjectGeneration(rest)
		if !valid {
			return "", nil
		}
		if _, err := uuid.Parse(commentID); err != nil {
			return "", nil
		}
		var comment model.Comment
		if ok, err := found(db.Select("id, remote_post_id").Take(&comment, "id = ? AND federation_generation>=?", commentID, generation).Error); !ok || comment.RemotePostID == nil {
			return "", err
		}
		return rootOf(*comment.RemotePostID)
	}
	var post model.RemotePost
	if ok, err := found(db.Select("id").Take(&post, "object_id = ?", ref).Error); err != nil {
		return "", err
	} else if ok {
		return rootOf(post.ID)
	}
	var comment model.Comment
	if ok, err := found(db.Select("id, remote_post_id").Take(&comment, "remote_id = ? AND remote_post_id IS NOT NULL", ref).Error); !ok {
		return "", err
	}
	return rootOf(*comment.RemotePostID)
}

// storePrivateNote keeps a followers-only or direct post for the members
// it was delivered to. Accepted followers can also receive replies to a
// known discussion or local object. An unknown parent limits a reply to
// named recipients. Akismet checks private messages for non-followers
// and only holds messages for those members when the check fails.
func storePrivateNote(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor) error {
	note := activity.Embedded("object")
	if note == nil || activitypub.ID(note["attributedTo"]) != sender.ID || note.IsPublic() {
		return nil
	}
	post, ok := readRemotePost(note, sender)
	if post == nil {
		return nil
	}
	// A conflicting audience closes public delivery even when no local
	// member is named. A later partial edit must not inherit public access.
	db := solitudes.System.DB
	if blocked, err := remoteCreateConflict(db, sender.ID, post.ObjectID, true); err != nil {
		return err
	} else if blocked {
		// Seal conflicting public copies under the same lock as the final grant.
		return db.Transaction(func(tx *gorm.DB) error {
			_, err := remoteCreateBlocked(tx, sender.ID, post.ObjectID, true)
			return err
		})
	}
	if !ok {
		return nil
	}
	recipients, err := privateRecipients(solitudes.System.DB, note, sender)
	if err != nil || len(recipients) == 0 {
		return err
	}
	timelineEligible := true
	if post.InReplyTo != "" {
		root, err := discussionRootFor(post.InReplyTo)
		if err != nil {
			return err
		}
		if root != "" {
			post.ThreadRootID = &root
		} else {
			article, comment, err := localObjectFor(post.InReplyTo)
			if err != nil {
				return err
			}
			if article == nil && comment == nil {
				timelineEligible = false
				for id, mentioned := range recipients {
					if !mentioned {
						delete(recipients, id)
					}
				}
				if len(recipients) == 0 {
					return nil
				}
			}
		}
	}
	// Exclude dismissed messages before disclosing text to moderation.
	if err := excludeDismissedMessages(db, sender.ID, post.ObjectID, recipients); err != nil {
		return err
	}
	if len(recipients) == 0 {
		return nil
	}
	var ids []string
	for id := range recipients {
		ids = append(ids, id)
	}
	// Only members the message reaches for the first time are counted. A
	// message delivered again to more members was kept as first checked:
	// sent first to a member following its author (no check), it reached
	// strangers unchecked the second time.
	var known []string
	if err := db.Table("remote_post_recipients AS x").Joins("JOIN remote_posts p ON p.id = x.post_id").
		Where("p.object_id = ?", post.ObjectID).Pluck("x.account_id", &known).Error; err != nil {
		return err
	}
	var strangers []string
	if err := db.Model(&model.Account{}).Where("id IN ?", ids).Where("id NOT IN ?", append(known, uuid.Nil.String())).
		Where("NOT EXISTS (SELECT 1 FROM followed_sources f WHERE f.kind='fediverse' AND f.account_id = accounts.id AND f.target = ? AND f.state = ?)", sender.ID, model.FollowStateActive).
		Pluck("id", &strangers).Error; err != nil {
		return err
	}
	// The members following its author see it whatever the check says:
	// held as a whole, a message stayed hidden from them for a check made
	// for the others.
	heldFor := map[string]bool{}
	// Only identical batches can add grants. Never send the first copy to
	// moderation on the strength of a different Create's recipients.
	text := messageReviewText(post)
	var original model.RemotePost
	if err := db.Take(&original, "object_id=?", post.ObjectID).Error; err == nil {
		// Deletion also prunes stored audiences between batches. Compare the
		// same surviving actors before moderation and again under the grant lock.
		// Keep the ownership rejection from storeRemotePost even when
		// the preflight comparison would otherwise ignore a mismatched batch.
		if original.AuthorID != sender.ID || original.Kind != post.Kind {
			return errForeignObject
		}
		if err := pruneDeletedAddressees(db, post, &original); err != nil {
			return err
		}
		if !samePrivateCreate(&original, post) {
			return nil
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if len(strangers) > 0 && text != "" && solitudes.System.Config().Akismet != "" {
		spam, err := akismet.Check(&akismet.Comment{Blog: publicBaseURL(), UserIP: "0.0.0.0", UserAgent: "ActivityPub", CommentType: "message",
			CommentAuthor: remoteDisplayName(sender), CommentAuthorURL: sender.URL, CommentContent: text}, solitudes.System.Config().Akismet)
		if err != nil {
			// Unchecked text waits for the administrator, like other replies.
			log.Printf("akismet check of a private message: %v", err)
			spam = true
		}
		for _, id := range strangers {
			heldFor[id] = spam
		}
	}
	now := time.Now()
	// Another delivery may win the insert, or an edit arrive during the
	// check. Grant access only to the text that actually passed it.
	if err := db.Transaction(func(tx *gorm.DB) error {
		// Block cleanup can finish during verification or moderation. Serialize
		// the grant with both actor and server block writes, even for direct mail.
		blocks, err := lockRecipientBlocks(tx)
		if err != nil || blocks.actor(sender.ID) {
			return err
		}
		allowed, err := lockIncomingRecipients(tx, ids, sender.ID)
		if err != nil || len(allowed) == 0 {
			return err
		}
		for id := range recipients {
			if !allowed[id] {
				delete(recipients, id)
			}
		}
		var current model.RemotePost
		// An Update closes the initial, possibly multi-batch delivery.
		if blocked, err := remoteCreateBlocked(tx, sender.ID, post.ObjectID, true); err != nil || blocked {
			return err
		}
		// A personal dismissal must survive re-delivery while leaving other
		// recipients eligible for a later batch of the same Create.
		if err := excludeDismissedMessages(tx, sender.ID, post.ObjectID, recipients); err != nil {
			return err
		}
		// Serialize grants with Reject and unfollow, keeping only original recipients.
		var sources []model.FollowedSource
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id, account_id, state").Where("kind='fediverse' AND target=? AND account_id IN ?", sender.ID, ids).Order("id").Find(&sources).Error; err != nil {
			return err
		}
		eligible, err := privateRecipients(tx, note, sender)
		if err != nil {
			return err
		}
		for member := range recipients {
			if _, ok := eligible[member]; !ok {
				delete(recipients, member)
			}
		}
		if len(recipients) == 0 {
			return nil
		}
		// Do not reintroduce a deleted group member after a delayed check.
		if err := pruneDeletedAddressees(tx, post, &original); err != nil {
			return err
		}
		id, err := storeRemotePost(tx, post, "")
		if err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&current, "id = ?", id).Error; err != nil {
			return err
		}
		// A deletion marker commits before the actor cleanup rewrites old
		// messages. Compare and persist the pruned audience in this window.
		savedAudience, overflow := current.Addressees, current.BatchAddressees
		if err := pruneDeletedAddressees(tx, &current); err != nil {
			return err
		}
		if !samePrivateCreate(&current, post) {
			return nil
		}

		if current.Addressees != savedAudience || current.BatchAddressees != overflow {
			if err := tx.Model(&current).Updates(map[string]any{"addressees": current.Addressees, "batch_addressees": current.BatchAddressees}).Error; err != nil {
				return err
			}
		}
		// Approval and unfollow can both race the check. Use the locked grants
		// for this first delivery, keeping unchecked strangers held.
		if text != "" && solitudes.System.Config().Akismet != "" {
			for id := range recipients {
				if _, checked := heldFor[id]; !checked {
					heldFor[id] = true
				}
			}
			for _, source := range sources {
				if source.State == model.FollowStateActive {
					delete(heldFor, source.AccountID)
				}
			}
		}
		for accountID, mentioned := range recipients {
			// Held from the start: written visible and held after, a stranger
			// could read it in between. A member it reached before keeps the
			// hold it had.
			row := model.RemotePostRecipient{PostID: id, AccountID: accountID, Mentioned: mentioned, ReceivedAt: now, HeldAsSpam: heldFor[accountID]}
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "post_id"}, {Name: "account_id"}},
				DoUpdates: clause.Assignments(map[string]any{"mentioned": gorm.Expr("remote_post_recipients.mentioned OR excluded.mentioned")})}).
				Create(&row).Error; err != nil {
				return err
			}
		}
		// Keep the source in the grant transaction so a later direct edit
		// cannot be followed by a stale timeline insert.
		if timelineEligible && current.Visibility == model.AudienceFollowers {
			return ensureFollowerOrigin(tx, id, sender.ID, now)
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// privateUnreadCount is the number of private messages a member has not
// opened yet.
func privateUnreadCount(account *model.Account) int64 { return privateUnreadExcept(account, nil) }

// One UUID array keeps receipts, reactions and the displayed total within
// PostgreSQL's parameter limit even for a very long conversation.
func privateUnreadExcept(account *model.Account, seen []string) int64 {
	if account == nil || !isFederated(account) {
		return 0
	}
	var count int64
	q := solitudes.System.DB.Table("remote_post_recipients AS x").Joins("JOIN remote_posts p ON p.id = x.post_id").Where("x.account_id = ? AND x.mentioned AND x.read_at IS NULL AND NOT x.held_as_spam AND p.deleted_at IS NULL", account.ID)
	if len(seen) > 0 {
		q = q.Where("x.post_id <> ALL(?::uuid[])", pq.Array(seen))
	}
	if err := q.Count(&count).Error; err != nil {
		return 0
	}
	return count
}

// markPrivateRead records that a member saw private posts.
func markPrivateRead(db *gorm.DB, accountID string, postIDs []string) error {
	if len(postIDs) == 0 {
		return nil
	}
	return db.Model(&model.RemotePostRecipient{}).Where("account_id = ? AND post_id = ANY(?::uuid[]) AND read_at IS NULL AND mentioned AND NOT held_as_spam AND EXISTS(SELECT 1 FROM remote_posts p WHERE p.id=remote_post_recipients.post_id AND p.deleted_at IS NULL)", accountID, pq.Array(postIDs)).Update("read_at", time.Now()).Error
}

// privateContext says what a private message answers.
type privateContext struct {
	Kind  string
	Title string
	Link  string
}

// privateContextOf says what a message a member received answers. A
// message of this site answered is quoted, or linked, only to the member
// who wrote it: an account answering one member's private message and
// copying in another showed the other what the first had written.
func privateContextOf(post *model.RemotePost, viewerID string) privateContext {
	if post.ThreadRootID != nil {
		// The child may name a recipient who cannot read its parent.
		return privateContext{Kind: "conversation", Link: "/following/posts/" + post.ID}
	}
	if post.InReplyTo == "" {
		return privateContext{Kind: "message"}
	}
	article, comment, err := localObjectFor(post.InReplyTo)
	if err != nil {
		log.Printf("what message %s answers: %v", post.ID, err)
		return privateContext{Kind: "message"}
	}
	ownComment := comment != nil && comment.AccountID != nil && *comment.AccountID == viewerID
	switch {
	case comment != nil && article != nil:
		return privateContext{Kind: "comment", Title: article.Title, Link: siteurl.ArticlePath(article.Slug) + "?thread=" + comment.ID + "#comment-" + comment.ID}
	case article != nil:
		return privateContext{Kind: "article", Title: article.Title, Link: siteurl.ArticlePath(article.Slug)}
	case ownComment && comment.DirectTo != "":
		// An answer to a private message the member wrote: its start says
		// which one, as it has no page to link to.
		return privateContext{Kind: "direct", Title: clipText(commentText(comment.Content, comment.Markdown), 80)}
	case ownComment:
		return privateContext{Kind: "reply", Link: replyPagePath(comment)}
	}
	return privateContext{Kind: "message"}
}

// privateMessageView is one entry of the messages page.
type privateMessageView struct {
	View    remotePostView
	Context privateContext
	Unread  bool
	// Sent is set instead for a private message the member sent.
	Sent *sentMessageView
}

// followingPrivatePage lists the private messages, private replies and
// mentions a member received, and the ones they sent, newest first, under
// the form to write a new one. Only displayed messages on a conversation
// or discussion detail page are marked read.
func followingPrivatePage(writer http.ResponseWriter, httpRequest *http.Request) error {
	extra := viewData{"notice": followingNotice(httpRequest)}
	// ?to= names recipients (a "message" link next to an account): the
	// form opens with them filled in.
	if values, err := url.ParseQuery(httpRequest.URL.RawQuery); err == nil && len(values["to"]) > 0 {
		tokens := messageRecipientTokens(strings.Join(values["to"], " "))
		if len(tokens) > maxMessageRecipients {
			tokens = tokens[:maxMessageRecipients]
		}
		extra["compose_open"], extra["compose_recipients"], extra["compose_text"] = true, composeRecipients(tokens), strings.Join(tokens, " ")
	}
	return renderPrivatePage(writer, httpRequest, currentAccount(writer, httpRequest), extra)
}

// renderPrivatePage shows the messages page; extra carries a notice and
// what the form holds after a message could not be sent.
func renderPrivatePage(writer http.ResponseWriter, httpRequest *http.Request, account *model.Account, extra viewData) error {
	data := viewData{"tab": "private", "federated": isFederated(account), "return_to": requestTarget(httpRequest)}
	for key, value := range extra {
		data[key] = value
	}
	recipients, _ := data["compose_recipients"].([]composeRecipient)
	data["compose_recipients_json"] = composeRecipientsJSON(recipients)
	data["max_recipients"] = maxMessageRecipients
	tr := followingTr(httpRequest)
	if !isFederated(account) {
		return followingRender(writer, httpRequest, "admin/following_private", tr.T("following_private_title"), data)
	}
	if err := listConversations(writer, httpRequest, account, data); err != nil {
		return err
	}
	return followingRender(writer, httpRequest, "admin/following_private", tr.T("following_private_title"), data)
}

func removedMessageKey(member, object string) string { return "recipient:" + member + ":" + object }

// removePrivateMessage takes a message off the member's messages page; it
// goes at the next cleanup unless something else keeps it.
func removePrivateMessage(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := requireFederatedMember(writer, httpRequest)
	if err != nil {
		return err
	}
	id := routeParam(httpRequest, "id")
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var post model.RemotePost
		if err := tx.Select("id,object_id,author_id,visibility").Take(&post, "id=?", id).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		} else if err != nil {
			return err
		}
		if err := lockRemoteObject(tx, post.AuthorID, post.ObjectID); err != nil {
			return err
		}
		result := tx.Where("post_id=? AND account_id=? AND mentioned", id, account.ID).Delete(&model.RemotePostRecipient{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return newHTTPError(http.StatusNotFound)
		}
		// Losing this grant also removes the member's Undo control.
		// Retire only their activity while the recipient row remains locked.
		if err := withdrawPostReactions(tx, &post, account.ID); err != nil {
			return err
		}
		return revokeRemoteCreate(tx, post.AuthorID, removedMessageKey(account.ID, post.ObjectID))
	})
	if err != nil {
		return err
	}
	wakeDeliveryWorker()
	return redirectWithNotice(writer, httpRequest, "/following/private", "private_removed")
}

// signedRequesterAmong is the remote actor among allowed that signed a GET
// request, when it is known here and the signature holds; nil otherwise.
// Private replies are served only to the people they were sent to.
//
// Any actor document may name any key id and copy the public key, which
// anyone can read, so several actors can verify one signature. Only those
// on the key's own host count (an impostor elsewhere was taken for the
// signer), and among them the one the reply was sent to: the first one
// verifying was taken, and another account of the recipient's server
// claiming the key kept the recipient from the reply.
//
// A lookup of the actors that fails is an error: answered 404, which is
// final, the server dropped the reply it had been sent.
func signedRequesterAmong(httpRequest *http.Request, allowed []string) (*model.RemoteActor, error) {
	parameters, err := activitypub.ParseSignature(httpRequest)
	if err != nil {
		return nil, nil
	}
	verified := httpRequest.Clone(httpRequest.Context())
	if base, err := url.Parse(publicBaseURL()); err == nil {
		verified.Host = base.Host
	}
	// Bound private reads by the same actor cache lifetime as the inbox.
	if activitypub.CheckSignatureHeaders(verified, nil, parameters) != nil {
		return nil, nil
	}
	var actors []model.RemoteActor
	if err := solitudes.System.DB.Where("id IN ?", allowed).Order("fetched_at DESC").Find(&actors).Error; err != nil {
		return nil, err
	}
	// Continue past an unavailable group peer.
	var refreshErr error
	for i := range actors {
		a := &actors[i]
		if !sameHost(a.ID, parameters.KeyID) {
			continue
		}
		if time.Since(a.FetchedAt) >= 24*time.Hour {
			a, err = remoteActor(httpRequest.Context(), a.ID, false)
			if err != nil {
				refreshErr = err
				continue
			}
		}
		if a.KeyID == parameters.KeyID && activitypub.Verify(verified, nil, parameters, a.PublicKeyPEM) == nil {
			// Blocked since it was sent: it reads nothing more (see
			// unblockedActors), even with its own key.
			if blocked, err := lookupBlockedActor(actors[i].ID); err != nil || blocked {
				return nil, err
			}
			return a, nil
		}
	}
	return nil, refreshErr
}

var errPrivateBoost = errors.New("followers-only posts and private messages cannot be boosted")

func excludeDismissedMessages(tx *gorm.DB, actor, object string, recipients map[string]bool) error {
	keys := make([]string, 0, len(recipients))
	members := map[string]string{}
	for member := range recipients {
		key := remoteObjectKey(actor, removedMessageKey(member, object))
		members[key] = member
		keys = append(keys, key)
	}
	var removed []string
	if err := tx.Model(&model.RemoteObjectRevocation{}).Where("key IN ?", keys).Pluck("key", &removed).Error; err != nil {
		return err
	}
	for _, key := range removed {
		delete(recipients, members[key])
	}
	return nil
}

// One shared lock fences all group grants against the short transaction
// recording an actor deletion. A lock per recipient can exhaust PostgreSQL's
// shared lock pool before a large private message has even been stored.
const groupAudienceLock = "private group audience"

// Check each actor once for both copies so a deletion between two
// comparisons cannot make identical batches appear different.
func pruneDeletedAddressees(tx *gorm.DB, posts ...*model.RemotePost) error {
	// Batch lookups keep a large visible audience from costing one round
	// trip per actor.
	keys := map[string]string{}
	var ids []string
	for _, post := range posts {
		for _, id := range strings.Fields(post.Addressees + " " + post.BatchAddressees) {
			if _, ok := keys[id]; !ok {
				keys[id] = remoteObjectKey(id, deletedActorKey)
				ids = append(ids, keys[id])
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(hashtextextended(?,0))", groupAudienceLock).Error; err != nil {
		return err
	}
	var removed []string
	if err := tx.Model(&model.RemoteObjectRevocation{}).Where("key=ANY(?::text[])", pq.Array(ids)).Pluck("key", &removed).Error; err != nil {
		return err
	}
	gone := map[string]bool{}
	for _, key := range removed {
		gone[key] = true
	}
	for _, post := range posts {
		for _, list := range []*string{&post.Addressees, &post.BatchAddressees} {
			*list = strings.Join(slices.DeleteFunc(strings.Fields(*list), func(id string) bool { return gone[keys[id]] }), " ")
		}
	}
	return nil
}

// A Create may split its recipients across requests, but never its content.
func samePrivateCreate(a, b *model.RemotePost) bool {
	sameTime := a.RemoteUpdatedAt == nil && b.RemoteUpdatedAt == nil || a.RemoteUpdatedAt != nil && b.RemoteUpdatedAt != nil && a.RemoteUpdatedAt.Equal(*b.RemoteUpdatedAt)
	// The visible external reply list is shared by every grant. Only local
	// recipients can vary between batches, otherwise replies leak across groups.
	left, right := strings.Fields(a.Addressees+" "+a.BatchAddressees), strings.Fields(b.Addressees+" "+b.BatchAddressees)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right) && sameTime && a.DeletedAt == nil && a.Kind == b.Kind && a.AuthorID == b.AuthorID && a.ObjectID == b.ObjectID && a.Visibility == b.Visibility && a.Content == b.Content && a.Title == b.Title && a.Attachments == b.Attachments && a.Sensitive == b.Sensitive && a.Summary == b.Summary && a.InReplyTo == b.InReplyTo && a.URL == b.URL
}
