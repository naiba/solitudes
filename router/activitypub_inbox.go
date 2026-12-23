package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/naiba/solitudes/pkg/akismet"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/webmention"
)

// errUnverifiedActivity answers 401: the sender may retry once its key is
// reachable, unlike a malformed or unsupported activity.
var errUnverifiedActivity = errors.New("activity signature could not be verified")

// errForeignObject refuses an object with an id on another server than its
// sender's: only that server may name it, as Mastodon requires. Accepted, a
// forged id could show somebody else's private post to a member here, or
// take the place of somebody else's reply.
var errForeignObject = rejectActivity("object is not on its sender's server")

// activityRejected is something wrong with an activity itself: it is
// answered 400. Temporary failures, including an unavailable third-party
// document needed for a boost, get 503 with Retry-After so the sender
// can redeliver the activity.
type activityRejected struct{ err error }

func (e activityRejected) Error() string { return e.err.Error() }
func (e activityRejected) Unwrap() error { return e.err }

func rejectActivity(message string) error { return activityRejected{errors.New(message)} }

// inboxErrorStatus is the answer to an activity the inbox could not take.
// Concurrent changes must be handled under the object lock before
// returning a terminal not-found error.
//
// What the database refuses as data (SQLSTATE class 22: text with a NUL
// byte, a value too long, an id that is no uuid) will be refused again:
// answered 503, the sender sent it over and over.
func inboxErrorStatus(err error) int {
	var rejected activityRejected
	if errors.As(err, &rejected) || errors.Is(err, gorm.ErrRecordNotFound) {
		return http.StatusBadRequest
	}
	if refusedAsData(err) {
		return http.StatusBadRequest
	}
	return http.StatusServiceUnavailable
}

// fediverseInbox receives activities for one actor or, on the shared inbox,
// for the whole site. A forwarded reply must also be verified at origin.
func fediverseInbox(writer http.ResponseWriter, httpRequest *http.Request) error {
	var recipient, reader *model.Account
	if id := routeParam(httpRequest, "id"); id != "" {
		account, err := actorAccountByID(id)
		// Only an account that is not here is 404, which servers take
		// as final; a lookup that failed asks the sender to try again.
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return writeStatus(writer, http.StatusNotFound)
		}
		if err != nil {
			log.Printf("fediverse inbox: %v", err)
			writer.Header().Set("Retry-After", "60")
			return writeStatus(writer, http.StatusServiceUnavailable)
		}
		// A paused actor takes nothing for itself; what concerns the site
		// (an unfollow, a deleted account) is handled as on the shared inbox.
		if isFederated(account) {
			recipient = account
		} else if isReaderActor(account) {
			reader = account
		}
	}
	body, err := io.ReadAll(io.LimitReader(httpRequest.Body, maxActivityBytes+1))
	if err != nil || len(body) > maxActivityBytes {
		return writeStatus(writer, http.StatusRequestEntityTooLarge)
	}
	activity, err := decodeObject(body)
	if err != nil {
		return writeStatus(writer, http.StatusBadRequest)
	}
	// Readers may decide quotes on their own public replies only. Preserve
	// shared inbox handling for unrelated activities such as actor deletions.
	if reader != nil && activity.Type() == "QuoteRequest" {
		recipient = reader
	}
	// A blocked server or account is refused before its key is fetched.
	// When the lookup fails the sender is asked to try again: refused,
	// the activity was lost; taken, a blocked server got in.
	blocked, err := lookupBlockedActor(activitypub.ID(activity["actor"]))
	if err != nil {
		log.Printf("inbox: %v", err)
		writer.Header().Set("Retry-After", "60")
		return writeStatus(writer, http.StatusServiceUnavailable)
	}
	if blocked {
		return writeStatus(writer, http.StatusForbidden)
	}
	// A deleted account's server announces the deletion to every server
	// the account knew, most of which never heard of it here. Each one made
	// this site ask that server twice whether the account was gone, waiting
	// for the answers, to remove nothing. With nothing here there is nothing
	// to remove or to confirm: it is taken at once, as Mastodon does.
	if actor := activitypub.ID(activity["actor"]); activity.Type() == "Delete" && actor != "" && activitypub.ID(activity["object"]) == actor {
		known, err := remoteActorHasDataHere(actor)
		if err != nil {
			log.Printf("inbox: %v", err)
			writer.Header().Set("Retry-After", "60")
			return writeStatus(writer, http.StatusServiceUnavailable)
		}
		if !known {
			return writeStatus(writer, http.StatusAccepted)
		}
	}
	ctx, cancel := context.WithTimeout(httpRequest.Context(), 20*time.Second)
	defer cancel()
	sender, err := verifyActivitySender(ctx, httpRequest, body, activity)
	if errors.Is(err, errUnverifiedActivity) && (activity.Type() == "Create" || activity.Type() == "Update") {
		err = receiveForwardedReply(ctx, httpRequest, body, activity, recipient)
		if err == nil {
			return writeStatus(writer, http.StatusAccepted)
		}
		if !errors.Is(err, errUnverifiedActivity) {
			status := inboxErrorStatus(err)
			if status == http.StatusServiceUnavailable {
				writer.Header().Set("Retry-After", "60")
			}
			return writeStatus(writer, status)
		}
	}
	// The sender's key could not be fetched for this site's failure (its
	// proxy): the sender is asked to try again. Answered 401, the
	// activity was taken as forged.
	if err != nil && egress.IsLocal(err) {
		log.Printf("fediverse inbox: %v", err)
		writer.Header().Set("Retry-After", "60")
		return writeStatus(writer, http.StatusServiceUnavailable)
	}
	if err != nil {
		// A deleted account announces its own deletion, but its key is gone
		// with it. Only its own server can confirm the deletion, by answering
		// 410 for the account. A temporary pause can return 404. Taking an unsigned
		// Delete on its word once let anyone erase what any remote account
		// had here: its comments, follows and likes.
		if actor := activitypub.ID(activity["actor"]); activity.Type() == "Delete" && activitypub.ID(activity["object"]) == actor {
			// Failure of our own signing key or proxy does not disprove a deletion.
			gone, checkErr := remoteActorGone(ctx, actor)
			if checkErr != nil {
				writer.Header().Set("Retry-After", "60")
				return writeStatus(writer, http.StatusServiceUnavailable)
			}
			if !gone {
				return writeStatus(writer, http.StatusUnauthorized)
			}
			if err := removeRemoteActor(actor); err != nil {
				log.Printf("fediverse inbox: %v", err)
				writer.Header().Set("Retry-After", "60")
				return writeStatus(writer, http.StatusServiceUnavailable)
			}
			return writeStatus(writer, http.StatusAccepted)
		}
		log.Printf("fediverse inbox: %v", err)
		return writeStatus(writer, http.StatusUnauthorized)
	}
	if err = handleActivity(ctx, activity, sender, recipient); err == nil {
		err = forwardInboxActivity(activity, body, sender)
	}
	if err != nil {
		log.Printf("fediverse inbox %s from %s: %v", activity.Type(), sender.ID, err)
		status := inboxErrorStatus(err)
		if status == http.StatusServiceUnavailable {
			writer.Header().Set("Retry-After", "60")
		}
		return writeStatus(writer, status)
	}
	return writeStatus(writer, http.StatusAccepted)
}

// remoteActorGone reports whether an account's own server says it no
// longer exists. An unreachable server says nothing.
func remoteActorGone(ctx context.Context, id string) (bool, error) {
	_, status, err := signedFetch(ctx, id)
	if egress.IsLocal(err) {
		return false, err
	}
	return err != nil && status == http.StatusGone, nil
}

// inboxSigner allows one extra cache lifetime for signature verification
// during a temporary outage. Never fall back on deletion, an invalid actor
// document, key rotation, or a failure of our own database or proxy.
func inboxSigner(ctx context.Context, id string) (actor *model.RemoteActor, fetched bool, err error) {
	var cached model.RemoteActor
	err = solitudes.System.DB.Take(&cached, "id = ?", id).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, outgoingDatabaseFailure(err)
	}
	age := time.Since(cached.FetchedAt)
	if err == nil && trustedInboxes(&cached) && age < 24*time.Hour {
		return &cached, false, nil
	}
	doc, status, err := signedFetch(ctx, id)
	if err == nil {
		actor, err = storeRemoteActorDocument(id, doc)
		return actor, true, err
	}
	var network *url.Error
	if trustedInboxes(&cached) && age < 48*time.Hour && ctx.Err() == nil && !egress.IsLocal(err) && (errors.As(err, &network) || transientStatus(status)) {
		return &cached, true, nil
	}
	return nil, true, err
}

// verifyActivitySender checks the HTTP signature and that the signer is the
// actor of the activity: a valid key of one actor must not speak for another.
func verifyActivitySender(ctx context.Context, httpRequest *http.Request, body []byte, activity activitypub.Object) (_ *model.RemoteActor, result error) {
	parameters, err := activitypub.ParseSignature(httpRequest)
	if err != nil {
		recordOperation(func(c *runtimeCounters) { c.Malformed++ })
		return nil, err
	}
	defer func() {
		switch {
		case result == nil:
			recordOperation(func(c *runtimeCounters) { c.Verified++; c.LastVerified = time.Now().Unix() })
		case errors.Is(result, errUnverifiedActivity):
			recordOperation(func(c *runtimeCounters) { c.BadSignature++ })
		default:
			recordOperation(func(c *runtimeCounters) { c.KeyUnavailable++ })
		}
	}()
	actorURL := activitypub.ID(activity["actor"])
	// The signer is the activity's actor only if that actor's own document
	// publishes the signing key (checked below). Do not derive the owner from
	// the key id text: GoToSocial names keys /users/alice/main-key, and
	// cutting at "#" rejected every activity it sent.
	if !sameHost(actorURL, parameters.KeyID) || activitypub.CheckSignatureHeaders(httpRequest, body, parameters) != nil {
		return nil, errUnverifiedActivity
	}
	// Verify against the public URL: behind a proxy the request reaches the
	// application with another scheme or host than the sender signed.
	verified := httpRequest.Clone(ctx)
	if base, err := url.Parse(publicBaseURL()); err == nil {
		verified.Host = base.Host
	}
	actor, fetched, err := inboxSigner(ctx, actorURL)
	if err != nil {
		return nil, err
	}
	if actor.KeyID == parameters.KeyID && activitypub.Verify(verified, body, parameters, actor.PublicKeyPEM) == nil {
		return actor, nil
	}
	// Refresh a cached key once for rotation. A stale fallback means this
	// request already tried the remote actor during an outage. Retrying
	// here doubled the traffic from each bad signature.
	// During cooldown an unfamiliar key belonging to this actor may be a
	// rotation. Defer it without fetching again or accepting a foreign key.
	if !fetched && time.Since(actor.FetchedAt) < time.Minute && actor.KeyID != parameters.KeyID && (strings.HasPrefix(parameters.KeyID, actorURL+"#") || strings.HasPrefix(parameters.KeyID, actorURL+"/")) {
		return nil, &egress.LocalError{Err: errors.New("actor key refresh cooling down")}
	}
	if fetched || time.Since(actor.FetchedAt) < time.Minute {
		return nil, errUnverifiedActivity
	}
	if actor, err = remoteActor(ctx, actorURL, true); err != nil {
		return nil, err
	}
	if actor.KeyID == parameters.KeyID && activitypub.Verify(verified, body, parameters, actor.PublicKeyPEM) == nil {
		return actor, nil
	}
	return nil, errUnverifiedActivity
}

func handleActivity(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	if activity.Type() == "Create" || activity.Type() == "Update" {
		if err := observePublicQuote(activity, sender); err != nil {
			return err
		}
	}
	switch activity.Type() {
	case "QuoteRequest":
		return receiveQuoteRequest(ctx, activity, sender, recipient)
	case "Move":
		return receiveMove(ctx, activity, sender)
	case "Follow":
		return acceptFollow(activity, sender, recipient)
	case "Accept", "Reject":
		if id := activitypub.ID(activity["object"]); strings.HasSuffix(id, "/quote") && (strings.HasPrefix(id, statusObjectID("")) || strings.HasPrefix(id, articleObjectID(""))) {
			return answerQuote(ctx, activity, sender, recipient)
		}
		return answerFollow(activity, sender, activity.Type() == "Accept")
	case "Undo":
		return undoActivity(activity, sender)
	case "Like":
		return storeReaction(activity, sender)
	case "Announce":
		// A boost of one of our articles is a reaction to it; a boost by an
		// account a member follows brings the post to their reading page.
		if err := storeReaction(activity, sender); err != nil {
			return err
		}
		return storeBoostedPost(ctx, activity, sender)
	case "Create":
		if note := activity.Embedded("object"); note != nil && strings.HasPrefix(activitypub.ID(note["inReplyTo"]), statusObjectID("")) && note.String("name") != "" {
			return voteOnStatus(activity, note, sender, recipient)
		}
		// A poll choice has a name but no message body. Consume it
		// before the direct-message path, including rejected ballots.
		if note := activity.Embedded("object"); note != nil && note.Type() == "Note" && note.String("name") != "" && note.String("content") == "" && strings.HasPrefix(activitypub.ID(note["inReplyTo"]), articleObjectID("")) {
			return receiveNoteVote(activity, note, sender, recipient)
		}
		// Followers-only posts and direct messages are kept for the members
		// they were delivered to, never as public comments.
		if note := activity.Embedded("object"); note != nil && !note.IsPublic() {
			return storePrivateNote(ctx, activity, sender)
		}
		if err := storeRemoteReply(ctx, activity, sender); err != nil {
			return err
		}
		if err := storePublicMentions(activity.Embedded("object"), sender); err != nil {
			return err
		}
		return storeFollowedPost(activity, sender)
	case "Update":
		return updateRemoteReply(ctx, activity, sender)
	case "Delete":
		return deleteRemoteObject(activity, sender)
	}
	// Unknown extensions require no action.
	return nil
}

// Pending requests carry the exact Follow identity so a delayed decision
// cannot accept an Undo or a replacement request.
func acceptFollow(activity activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	return decideFollow(activity, sender, recipient, false)
}
func decideFollow(activity activitypub.Object, sender *model.RemoteActor, recipient *model.Account, approved bool) error {
	target := activitypub.ID(activity["object"])
	if recipient == nil {
		id := strings.TrimPrefix(target, actorID(""))
		if id == target {
			return rejectActivity("follow is not addressed to a local actor")
		}
		account, err := federatedAccountByID(id)
		if err != nil {
			return err
		}
		recipient = account
	}
	if target != actorID(recipient.ID) {
		return rejectActivity("follow names another actor")
	}
	follower := model.FediverseFollower{AccountID: recipient.ID, ActorID: sender.ID, Inbox: sender.Inbox, SharedInbox: sender.SharedInbox, FollowID: activity.String("id")}
	// Kept with its Accept, or not at all (see saveAndSend): kept alone,
	// the follower was sent posts by a server it never heard back from.
	accept, err := prepareDelivery(recipient.ID, []string{sender.Inbox}, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actorID(recipient.ID) + "#accepts/" + url.QueryEscape(activity.String("id")),
		"type":     "Accept",
		"actor":    actorID(recipient.ID),
		// Echo only the Follow identity, never untrusted extension data.
		"object": map[string]any{"type": "Follow", "id": follower.FollowID, "actor": sender.ID, "object": target},
	})
	if err != nil {
		return err
	}
	work := &outgoingWork{}
	err = saveAndSend(work, func(tx *gorm.DB) error {
		// Cleanup may have finished while the signature was being verified.
		blocks, err := lockRecipientBlocks(tx)
		if err != nil {
			return err
		}
		if gone, err := deletedActor(tx, sender.ID); err != nil {
			return err
		} else if gone {
			return errAlreadyDone
		}
		if blocks.actor(sender.ID) {
			return errAlreadyDone
		}
		var owner model.Account
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Take(&owner, "id=?", recipient.ID).Error; err != nil {
			return err
		}
		if !isFederated(&owner) || slices.Contains(owner.BlockedActors, sender.ID) || owner.MovedTo != "" {
			return errAlreadyDone
		}
		var current model.RemoteActor
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("inbox,shared_inbox").Take(&current, "id=?", sender.ID).Error; err != nil {
			return err
		}
		if current.Inbox != sender.Inbox || current.SharedInbox != sender.SharedInbox {
			return errChangedMeanwhile
		}
		// Follow and Undo serialize even when the relationship is absent.
		if err := lockRemoteObject(tx, sender.ID, "incoming follows"); err != nil {
			return err
		}
		var old model.FediverseFollower
		if err := tx.Take(&old, "account_id=? AND actor_id=?", recipient.ID, sender.ID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var revoked bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM remote_object_revocations WHERE key=?)", remoteObjectKey(sender.ID, "follow:"+follower.FollowID)).Row().Scan(&revoked); err != nil {
			return err
		}
		if revoked || follower.FollowID == "" {
			return errAlreadyDone
		}
		if approved && (!old.Pending || old.FollowID != follower.FollowID) {
			return newHTTPError(409)
		}
		follower.Pending = !approved && (owner.ApproveFollowers && old.FollowID == "" || old.Pending)
		if !follower.Pending {
			work.deliver(accept)
		}
		if old.FollowID != "" && old.FollowID != follower.FollowID {
			if err := revokeRemoteCreate(tx, sender.ID, "follow:"+old.FollowID); err != nil {
				return err
			}
		}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&follower).Error; err != nil {
			return err
		}
		return cancelFollowAccept(tx, recipient.ID, sender.ID, old.FollowID)
	})
	if errors.Is(err, errAlreadyDone) {
		return nil
	}
	return err
}

// An Accept addresses the remote actor inside the Follow. Its inbox
// may also serve a different, still authorized follower.
func cancelFollowAccept(tx *gorm.DB, account, actor, followID string) error {
	// First contact has no outstanding Accept. A replacement or withdrawal
	// names one Follow, but different actors can supply the same activity ID.
	if followID == "" {
		return nil
	}
	var rows []model.FediverseDelivery
	q := tx.Select("id,payload").Where("account_id=? AND activity='Accept Follow' AND object_id=?", account, followID)
	if err := q.Find(&rows).Error; err != nil {
		return err
	}
	var ids []string
	for _, row := range rows {
		var a activitypub.Object
		if json.Unmarshal([]byte(row.Payload), &a) == nil && activitypub.ID(a.Embedded("object")["actor"]) == actor {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return tx.Where("id IN ?", ids).Delete(&model.FediverseDelivery{}).Error
}

func undoActivity(activity activitypub.Object, sender *model.RemoteActor) error {
	undone := activity.Embedded("object")
	undoneID := activitypub.ID(activity["object"])
	kind := ""
	if undone != nil {
		kind = undone.Type()
		if actor := activitypub.ID(undone["actor"]); actor != "" && actor != sender.ID {
			return rejectActivity("undo of another actor's activity")
		}
	}
	db := solitudes.System.DB
	// Remember withdrawn ids even if Undo arrives before Follow.
	if kind == "Follow" || kind == "" {
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := lockRemoteObject(tx, sender.ID, "incoming follows"); err != nil {
				return err
			}
			if undoneID != "" {
				if err := revokeRemoteCreate(tx, sender.ID, "follow:"+undoneID); err != nil {
					return err
				}
			}
			q := tx.Where("actor_id=?", sender.ID)
			if account, ok := strings.CutPrefix(activitypub.ID(undone["object"]), actorID("")); ok && kind == "Follow" {
				q = q.Where("account_id=? AND follow_id=?", account, undoneID)
			} else if undoneID != "" {
				q = q.Where("follow_id=?", undoneID)
			} else {
				return nil
			}
			var removed []model.FediverseFollower
			if err := q.Clauses(clause.Returning{}).Delete(&removed).Error; err != nil {
				return err
			}
			for _, row := range removed {
				if err := cancelFollowAccept(tx, row.AccountID, sender.ID, row.FollowID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil || kind == "Follow" {
			return err
		}
	}
	if undoneID == "" {
		return nil
	}
	// Undo can precede the activity or race a boost fetch. Serialize both
	// representations with the final insert, scoped to the signing actor.
	return db.Transaction(func(tx *gorm.DB) error {
		key := "reaction:" + undoneID
		if err := lockRemoteObject(tx, sender.ID, key); err != nil {
			return err
		}
		if err := revokeRemoteCreate(tx, sender.ID, key); err != nil {
			return err
		}
		if err := tx.Where("source=? AND remote_actor_id=?", undoneID, sender.ID).Delete(&model.CommentReaction{}).Error; err != nil {
			return err
		}
		if err := tx.Where("source=? AND remote_actor_id=?", undoneID, sender.ID).Delete(&model.Webmention{}).Error; err != nil {
			return err
		}
		return tx.Where("announce_key=? AND announce_id=? AND source=?", announceKey(undoneID), undoneID, sender.ID).Delete(&model.RemotePostOrigin{}).Error
	})
}

// storeReaction keeps a like or a boost of an article like the likes and
// reposts that arrive by Webmention, so all themes show them together.
func storeReaction(activity activitypub.Object, sender *model.RemoteActor) error {
	article, comment, err := localObjectFor(activitypub.ID(activity["object"]))
	if err != nil {
		return err
	}
	if article == nil && comment == nil || article != nil && personalBlock(&article.Author, sender.ID) || comment != nil && (comment.Private || comment.DirectTo != "" || personalBlock(comment.Account, sender.ID)) {
		return nil
	}
	// A Like without addressing is common. Explicitly restricted reactions
	// are never anonymous page content.
	if makesPrivate(activity) {
		return nil
	}
	kind := webmention.TypeLike
	if activity.Type() == "Announce" {
		// This record is visible to anonymous readers, even for a signed activity.
		if !activity.IsPublic() {
			return nil
		}
		kind = webmention.TypeRepost
	}
	// An activity's id is on its sender's server. An id elsewhere could
	// take the place of somebody else's like or Webmention.
	if !sameHost(activity.String("id"), sender.ID) {
		return errForeignObject
	}
	now := time.Now()
	reaction := model.Webmention{Source: activity.String("id"),
		Status: model.WebmentionVerified, Type: kind, AuthorName: remoteDisplayName(sender), AuthorURL: sender.URL,
		AuthorPhoto: sender.Icon, URL: sender.URL, PublishedAt: &now, NextCheckAt: now, RemoteActorID: sender.ID}
	if article != nil {
		reaction.ArticleID, reaction.Target = article.ID, publicBaseURL()+siteurl.ArticlePath(article.Slug)
	}
	// Reactions share the Webmention unique index, including its byte limit.
	if reaction.Source == "" || validateFetchURL(reaction.Source) != nil || !fitsWebmentionIndex(reaction.Source, reaction.Target) {
		return rejectActivity("reaction has no usable id")
	}
	// Reactions observe the same locked comment policy as replies.
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var locked *model.Article
		if article != nil {
			var err error
			locked, err = readPreparedArticle(tx, article.ID, true)
			if err != nil || locked == nil || !federatesAsArticle(locked) || locked.FederationGeneration != article.FederationGeneration || personalBlock(&locked.Author, sender.ID) {
				return err
			}
		}
		if revoked, err := reactionRevoked(tx, sender.ID, reaction.Source); err != nil || revoked {
			return err
		}
		if comment != nil {
			var c model.Comment
			err := tx.Clauses(lockForUpdate).Preload("Account").Take(&c, "id=? AND article_id IS NOT DISTINCT FROM ? AND source='' AND direct_to='' AND NOT (private OR is_spam OR held_while_closed OR local_only)", comment.ID, comment.ArticleID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if !commentPublisher(&c) || personalBlock(c.Account, sender.ID) || publishedCommentID(&c, locked) != activitypub.ID(activity["object"]) {
				return nil
			}
			if visible, err := visibleCommentAncestors(tx, &c); err != nil || !visible {
				return err
			}
			return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.CommentReaction{Kind: strings.ToLower(activity.Type()), CommentID: c.ID, RemoteActorID: sender.ID, Source: &reaction.Source, AuthorName: reaction.AuthorName, HeldWhileClosed: locked != nil && locked.DisableComment}).Error
		}
		// The locked article serializes replays across slug changes. The
		// activity ID, including its fragment, survives a change of target.
		var count int64
		if err := tx.Model(&model.Webmention{}).Where("article_id=? AND source_digest=? AND remote_actor_id=? AND source=?", locked.ID, model.WebmentionSourceDigest(reaction.Source, sender.ID), sender.ID, reaction.Source).Count(&count).Error; err != nil || count != 0 {
			return err
		}
		reaction.ArticleVersion = federatedTargetVersion(activitypub.ID(activity["object"]), locked, nil)
		reaction.Target = publicBaseURL() + siteurl.ArticleVersionPath(locked.Slug, reaction.ArticleVersion)
		if !fitsWebmentionIndex(reaction.Source, reaction.Target) {
			return rejectActivity("reaction has no usable id")
		}
		reaction.HeldWhileClosed = locked.DisableComment
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&reaction).Error
	})
}

// localObjectFor has verified the address and the visibility of its target.
// Object IDs have no edition, so resolve those under the article lock.
func federatedTargetVersion(ref string, article *model.Article, parent *model.Comment) uint {
	if strings.HasPrefix(ref, publicBaseURL()+"/") {
		if version := articleLinkVersion(ref); version != 0 {
			return version
		}
	}
	if parent != nil && parent.Version != 0 {
		return parent.Version
	}
	return article.Version
}

// storeRemoteReply turns a public reply to an article, or to a comment on
// it, into a comment of that article. Replies that answer nothing here,
// private messages and followers-only posts are ignored. With comments
// closed the reply is still kept, held until comments open again: refusing
// it lost the reply for good.
func storeRemoteReply(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor) error {
	return untilUnchanged(func() error { return storeRemoteReplyOnce(ctx, activity, sender) })
}
func storeRemoteReplyOnce(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor) error {
	note := activity.Embedded("object")
	if note == nil {
		return nil
	}
	if activitypub.ID(note["attributedTo"]) != sender.ID || !note.IsPublic() {
		return nil
	}
	if activitypub.ID(note["inReplyTo"]) == "" {
		return nil
	}
	if blocked, err := remoteCreateConflict(solitudes.System.DB, sender.ID, note.String("id"), false); err != nil || blocked {
		return err
	}
	article, parent, err := localObjectFor(activitypub.ID(note["inReplyTo"]))
	if err != nil {
		return err
	}
	if article == nil {
		// An answer to a member's reply to a followed post continues that
		// conversation on its reply page.
		if parent != nil && parent.RemotePostID != nil {
			return storeConversationReply(note, sender, parent)
		}
		return nil
	}
	if slices.Contains(article.Author.BlockedActors, sender.ID) || parent != nil && parent.Account != nil && slices.Contains(parent.Account.BlockedActors, sender.ID) {
		return nil
	}
	remoteID := note.String("id")
	if validateFetchURL(remoteID) != nil {
		return rejectActivity("reply has no usable id")
	}
	// A reply on another server than its sender's could take the id of a
	// reply still to come there, which would then be dropped as a repeat.
	if !sameHost(remoteID, sender.ID) {
		return errForeignObject
	}
	content, revision, err := publicReplyBody(solitudes.System.DB, note, sender.ID)
	if err != nil {
		return err
	}
	if content == "" {
		return nil
	}
	comment := model.Comment{Nickname: remoteDisplayName(sender), Content: content, Website: sender.URL, Version: article.Version,
		ArticleID: &article.ID, Source: "activitypub", RemoteID: &remoteID, RemoteUpdatedAt: revision, RemoteURL: webURLOrEmpty(activitypub.ID(note["url"])),
		RemoteAuthorURL: sender.ID, RemoteAvatar: sender.Icon, RemoteEmojis: emojiTags(note), AuthorEmojis: sender.Emojis, CreatedAt: time.Now()}
	if comment.RemoteURL == "" {
		comment.RemoteURL = remoteID
	}
	if parent != nil {
		comment.ReplyTo = &parent.ID
	}
	if published, err := time.Parse(time.RFC3339, note.String("published")); err == nil && published.Before(time.Now()) {
		comment.CreatedAt = published
	}
	// A reply delivered again (servers resend, and send to each inbox) is
	// stored once: checked first, so it is not sent to Akismet each time.
	// The insert below still ignores a repeat that arrives meanwhile.
	var repeats int64
	if err := solitudes.System.DB.Model(&model.Comment{}).Where("remote_id = ?", remoteID).Count(&repeats).Error; err != nil {
		return err
	}
	if repeats > 0 {
		return nil
	}
	if solitudes.System.Config().Akismet != "" {
		// A reply Akismet could not check waits for review, as other text
		// (see akismetSaysSpam): taken for "not spam", it was shown
		// unchecked whenever Akismet failed.
		comment.IsSpam = akismetSaysSpam(&akismet.Comment{Blog: publicBaseURL(), UserIP: "0.0.0.0", UserAgent: "ActivityPub",
			CommentType: "reply", Permalink: publicBaseURL() + siteurl.ArticlePath(article.Slug), CommentAuthor: comment.Nickname,
			CommentAuthorURL: sender.URL, CommentContent: content})
	}
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if blocked, err := remoteCommentBlocked(tx, sender.ID, remoteID); err != nil || blocked {
			return err
		}
		if err := confirmReplyBody(tx, note, &comment); err != nil {
			return err
		}
		// A member publishes their own Note, even on an article whose author
		// has no actor. Lock the publisher of the addressed object first.
		publisher := article.AuthorID
		if parent != nil && parent.AccountID != nil {
			publisher = parent.AccountID
		}
		if publisher == nil {
			return nil
		}
		var author model.Account
		if err := tx.Clauses(lockForUpdate).Take(&author, "id=?", *publisher).Error; err != nil {
			return err
		}
		if !isFederated(&author) && !(parent != nil && parent.ReaderReply && hasFederatedIdentity(&author) && author.FederationPausedAt == nil) {
			return nil
		}
		// The article first (see the lock order): the insert's foreign
		// keys lock the article and the comment it answers, in no set
		// order, and a member answering or a moderator hiding that comment
		// locks the article first; each could wait for the other.
		locked, err := readPreparedArticle(tx, article.ID, true)
		if err != nil || locked == nil {
			return err
		}
		if derefOrEmpty(locked.AuthorID) != derefOrEmpty(article.AuthorID) || !federatesAsArticle(locked) {
			return nil
		}
		// Whether comments are closed is read under the lock: read before
		// it, a reply arriving as the author closed comments was shown.
		if ok, err := acceptsReplyToParent(tx, &comment, parent); err != nil || !ok {
			return err
		}
		comment.Version = federatedTargetVersion(activitypub.ID(note["inReplyTo"]), locked, parent)
		comment.HeldWhileClosed = locked.DisableComment
		comment.MentionTargets, err = addressedCommentMentions(tx, note, sender.ID)
		if err != nil {
			return err
		}
		result := tx.Omit("Account").Clauses(clause.OnConflict{DoNothing: true}).Create(&comment)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if err := refreshArticleWebmentions(tx, locked, &comment); err != nil {
			return err
		}
		// If the same post arrived as a Webmention first, replacing that
		// entry may leave the visible total unchanged, even on a hold.
		var overlaps bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM webmentions WHERE article_id=? AND type='reply' AND source IN (?,?))`, article.ID, remoteID, comment.RemoteURL).Row().Scan(&overlaps); err != nil {
			return err
		}
		if overlaps {
			return recountArticleComments(tx, article.ID)
		}
		if comment.CountsTowardArticle() {
			return tx.Model(&model.Article{}).Where("id = ?", article.ID).UpdateColumn("comment_num", gorm.Expr("comment_num + 1")).Error
		}
		return nil
	})
	return err
}

// updateRemoteReply applies an edit made on the reply's own server.
func updateRemoteReply(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor) error {
	object := activity.Embedded("object")
	if object == nil {
		return nil
	}
	if object.Type() == "Person" || object.Type() == "Service" || object.Type() == "Application" {
		if object.String("id") == sender.ID {
			// The profile is read from its server, within the inbox's
			// time. Only this site's failure asks the sender again (503):
			// any failure, the other server's too, was answered 503, and
			// the sender sent the update again and again, each time fetched
			// again.
			_, err := remoteActor(ctx, sender.ID, true)
			if err != nil && !egress.IsLocal(err) {
				return rejectActivity("the profile could not be read: " + err.Error())
			}
			return err
		}
		return nil
	}
	return applyRemotePostEdit(object, sender)
}

// A remote object may also be a comment. A discussion fetch and a signed
// inbox edit must apply the same revision and withdrawal rules to both.
func applyRemotePostEdit(object activitypub.Object, sender *model.RemoteActor) error {
	return untilUnchanged(func() error { return applyRemoteEditOnce(object, sender) })
}
func applyRemoteEditOnce(object activitypub.Object, sender *model.RemoteActor) error {
	// Seal both tables before looking for either copy. The original
	// Create may still be in moderation or arrive out of order.
	if id := object.String("id"); makesPrivate(object) && sameHost(id, sender.ID) {
		if err := markRemoteWithdrawal(sender.ID, id); err != nil {
			return err
		}
		// Keep the grants of a private object subject to their own audience clock.
		var private bool
		if err := solitudes.System.DB.Raw("SELECT EXISTS(SELECT 1 FROM remote_posts WHERE object_id=? AND author_id=? AND visibility IN ('direct','followers'))", id, sender.ID).Row().Scan(&private); err != nil {
			return err
		}
		if !private {
			return removeWithdrawnCopies(id, sender)
		}
		return updateFollowedPost(object, sender)
	}
	// Clearing attachments alone leaves the comment text intact. Only an
	// explicit blank body or loss of public access withdraws the comment.
	if _, hasBody := object["content"]; !hasBody && !makesPrivate(object) {
		return updateFollowedPost(object, sender)
	}
	content := activitypub.HTMLToText(object.String("content"), maxRemoteCommentRunes)
	var comments []model.Comment
	if err := solitudes.System.DB.Where("remote_id = ? AND remote_author_url = ?", object.String("id"), sender.ID).Find(&comments).Error; err != nil {
		return err
	}
	for i := range comments {
		// Never publish an edit whose author withdrew public access.
		blocked, err := remoteCreateConflict(solitudes.System.DB, sender.ID, object.String("id"), false)
		if err != nil {
			return err
		}
		// A replay barrier prevents republication. It does not authorize
		// deleting another copy of the object.
		if blocked {
			return nil
		}
		if content == "" {
			return removeComment(comments[i], &publicPostEdit{object: object})
		}
		return editRemoteCopies(&comments[i], content, sender, remoteRevision(object), &publicPostEdit{object: object})
	}
	return updateFollowedPost(object, sender)
}

// editRemoteComment applies an edited text. New text is checked like the
// text of a new reply: an edit once went straight on the page, so a reply
// could pass the check and then be edited into spam. A failed check hides
// it for review; a passed one never shows what was hidden.
func editRemoteComment(comment *model.Comment, content string, sender *model.RemoteActor, revision *time.Time) error {
	return editRemoteCopies(comment, content, sender, revision, nil)
}

func editRemoteCopies(comment *model.Comment, content string, sender *model.RemoteActor, revision *time.Time, edit *publicPostEdit) error {
	// A reply found shown when the edit is saved, but hidden when the edit
	// was checked (an administrator restored it meanwhile), is checked
	// again: its new text, not checked as the reply was hidden, was shown.
	for range 3 {
		saved, err := saveRemoteEdit(comment, content, sender, revision, edit)
		if err != nil || saved {
			return err
		}
	}
	return fmt.Errorf("reply %s kept changing while its edit was saved", comment.ID)
}

// saveRemoteEdit checks and saves an edit once. It reports false, saving
// nothing, when the reply was restored since its text was (not) checked.
func saveRemoteEdit(comment *model.Comment, content string, sender *model.RemoteActor, revision *time.Time, edit *publicPostEdit) (bool, error) {
	// Whether the reply is hidden is read again: an administrator may
	// have hidden or restored it since it was read.
	var current model.Comment
	if err := solitudes.System.DB.Select("is_spam,content,remote_updated_at").Take(&current, "id = ?", comment.ID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) && edit != nil {
			if edit.origin != nil {
				return false, errChangedMeanwhile
			}
			return true, updateFollowedPost(edit.object, sender)
		}
		return false, err
	}
	checking := solitudes.System.Config().Akismet != "" && !staleRevision(current.RemoteUpdatedAt, revision) && (revision != nil || current.Content != content)
	spam := false
	if !current.IsSpam && checking {
		permalink := publicBaseURL()
		if comment.ArticleID != nil {
			var article model.Article
			if solitudes.System.DB.Select("slug").Take(&article, "id = ?", *comment.ArticleID).Error == nil {
				permalink += siteurl.ArticlePath(article.Slug)
			}
		}
		spam = akismetSaysSpam(&akismet.Comment{Blog: publicBaseURL(), UserIP: "0.0.0.0", UserAgent: "ActivityPub", CommentType: "reply",
			Permalink: permalink, CommentAuthor: comment.Nickname, CommentAuthorURL: sender.URL, CommentContent: content})
	}
	remoteEditChecked(comment.ID)
	// An edit caught by Akismet hides the same branch as manual moderation.
	work := &outgoingWork{}
	if spam {
		state, err := commentState(comment)
		if err != nil {
			return false, err
		}
		state.commentID = "" // The edit rechecks the parent's revision and spam state below.
		work.dependsOn(state)
		if err := prepareModeratedReplies(work, comment, true, false); err != nil {
			return false, err
		}
	}
	saved := false
	var images []string
	withdrew := false
	// The count goes down only when this edit is what hides the reply, as
	// decided on the row locked here. Decided on the reply as first read,
	// with an unconditional update, it went down again when an
	// administrator had hidden the reply meanwhile, and once for each of
	// two copies of one Update handled together.
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// Moderation ran without a lock. Do not commit across a withdrawal.
		if comment.RemoteID != nil {
			if blocked, err := remoteCreateBlocked(tx, sender.ID, *comment.RemoteID, false); err != nil || blocked {
				saved = blocked
				return err
			}
		}
		if spam {
			if err := work.confirm(tx); err != nil {
				return err
			}
		}
		// Without an origin timestamp either edit may finish first. Commit
		// both copies together, even if only the post survives moderation.
		if edit != nil {
			var err error
			var stale bool
			_, stale, images, err = editPublicCommentPost(tx, sender.ID, edit)
			if stale {
				saved = true
				return err
			}
			if err != nil {
				return err
			}
		}
		row, err := lockComment(tx, comment.ID, "is_spam", "reply_to", "held_while_closed", "remote_updated_at", "content", "private", "mention_targets")
		if errors.Is(err, gorm.ErrRecordNotFound) {
			saved = true
			return nil
		}
		if err != nil {
			return err
		}
		if staleRevision(row.RemoteUpdatedAt, revision) || (revision == nil && row.Content == content) {
			saved = true
			return nil
		}
		if !row.IsSpam && solitudes.System.Config().Akismet != "" && (!checking || current.IsSpam) {
			return errChangedMeanwhile
		}
		updates := map[string]any{"content": content, "remote_updated_at": revision}
		if edit != nil {
			if _, present := edit.object["tag"]; present {
				updates["remote_emojis"] = emojiTags(edit.object)
				// An edit may remove a pending mention but cannot use an old
				// delivery to add another recipient. Keep partial edits intact.
				if row.ArticleID != nil && len(row.MentionTargets) > 0 && edit.object.HasAudience() {
					current, err := addressedCommentMentions(tx, edit.object, sender.ID)
					if err != nil {
						return err
					}
					for handle, id := range current {
						if row.MentionTargets[handle] != id {
							delete(current, handle)
						}
					}
					updates["mention_targets"] = nil
					if len(current) != 0 {
						encoded, err := json.Marshal(current)
						if err != nil {
							return err
						}
						updates["mention_targets"] = string(encoded)
					}
				}
			}
		}
		hides := spam && !row.IsSpam
		if hides {
			updates["is_spam"] = true
		}
		if err := tx.Model(&model.Comment{}).Where("id = ?", row.ID).Updates(updates).Error; err != nil {
			return err
		}
		saved = true
		if err := refreshArticleWebmentions(tx, nil, &row); err != nil {
			return err
		}
		if hides && row.ArticleID != nil {
			if err := recountArticleComments(tx, *row.ArticleID); err != nil {
				return err
			}
		}
		if hides {
			withdrew = true
			return work.storeIn(tx)
		}
		return nil
	})
	if errors.Is(err, errChangedMeanwhile) {
		if edit != nil && edit.origin != nil {
			return false, err
		}
		return false, nil
	}
	if err == nil && len(images) > 0 {
		forgetCachedImages(images)
	}
	if err == nil && withdrew {
		work.wake()
	}
	return saved, err
}

// remoteEditChecked runs between the spam check of an edited reply and
// its saving; tests use it to change the reply meanwhile.
var remoteEditChecked = func(commentID string) {}

// akismetSaysSpam checks text with Akismet; text it could not check counts
// as spam, so it waits for the administrator.
func akismetSaysSpam(comment *akismet.Comment) bool {
	spam, err := akismet.Check(comment, solitudes.System.Config().Akismet)
	if err != nil {
		log.Printf("akismet check of a %s: %v", comment.CommentType, err)
		return true
	}
	return spam
}

// Serialize the withdrawal marker with every path that can recreate an
// object, including a late signed Create after the last reference is gone.
func markRemoteWithdrawal(author, id string) error {
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockRemoteObject(tx, author, id); err != nil {
			return err
		}
		return revokeRemoteCreate(tx, author, id)
	})
}

// deleteRemoteObject removes a reply deleted at its origin, or everything of
// an actor that deleted its account. A deletion is honoured as a deletion:
// the fediverse expects withdrawn posts to disappear, not to be hidden.
func deleteRemoteObject(activity activitypub.Object, sender *model.RemoteActor) error {
	target := activitypub.ID(activity["object"])
	if target == sender.ID {
		return removeRemoteActor(sender.ID)
	}
	if target == "" || !sameHost(target, sender.ID) {
		return nil
	}
	return withdrawRemoteObject(target, sender)
}

// A verified withdrawal from a discussion fetch invalidates both public
// copies, just like a signed Delete. It can never delete an actor.
func withdrawRemoteObject(target string, sender *model.RemoteActor) error {
	if err := markRemoteWithdrawal(sender.ID, target); err != nil {
		return err
	}
	return removeWithdrawnCopies(target, sender)
}

func removeWithdrawnCopies(target string, sender *model.RemoteActor) error {
	if err := removeQuoteSource(sender.ID, target); err != nil {
		return err
	}
	if err := revokeQuotes(sender.ID, target); err != nil {
		return err
	}
	var comments []model.Comment
	if err := solitudes.System.DB.Where("remote_id = ? AND remote_author_url = ?", target, sender.ID).Find(&comments).Error; err != nil {
		return err
	}
	for i := range comments {
		cm := comments[i]
		if err := untilUnchanged(withCommentReadAgain(&cm, func() error { return removeCommentUnderLock(cm, nil, nil, true) })); err != nil {
			return err
		}
	}
	return deleteFollowedPost(target, sender)
}

// removeRemoteActor removes what a deleted remote account had here. A step
// that fails stops the removal with an error, for the inbox to ask the
// sender again (503): ignored, the account's comments and follows stayed
// while its server was told the deletion was done.
func removeRemoteActor(id string) error {
	db := solitudes.System.DB
	// Fence verified account deletion before enumerating its data. Writers
	// already past the shared lock finish first, later checks see the marker.
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockRemoteObject(tx, id, deletedActorKey); err != nil {
			return err
		}
		// Match the order used for grants: sender first, then group audience.
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", groupAudienceLock).Error; err != nil {
			return err
		}
		return revokeRemoteCreate(tx, id, deletedActorKey)
	}); err != nil {
		return err
	}
	if err := removeQuoteSource(id, ""); err != nil {
		return err
	}
	if err := revokeQuotes(id, ""); err != nil {
		return err
	}
	var comments []model.Comment
	if err := db.Where("remote_author_url = ?", id).Find(&comments).Error; err != nil {
		return err
	}
	for i := range comments {
		if err := removeComment(comments[i], nil); err != nil {
			return fmt.Errorf("remove comments of deleted actor %s: %w", id, err)
		}
	}
	if err := db.Where("actor_id = ?", id).Delete(&model.FediverseFollower{}).Error; err != nil {
		return err
	}
	if err := forgetFollowedAuthor(id); err != nil {
		return err
	}
	// Its likes and boosts are found by the account itself: the address
	// it declares may be any site's, whose Webmentions would go too.
	if err := db.Where("remote_actor_id = ?", id).Delete(&model.CommentReaction{}).Error; err != nil {
		return err
	}
	if err := db.Where("remote_actor_id = ?", id).Delete(&model.Webmention{}).Error; err != nil {
		return err
	}
	// The picture is forgotten after the account's row is deleted: while
	// the row named it, the picture counted as shown and stayed cached.
	actor, cachedErr := remoteActorFromCache(id)
	// Serialize deletion with the recipient check in a private send. Clean
	// saved audiences only after earlier sends have committed.
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", id).Delete(&model.RemoteActor{}).Error; err != nil {
			return err
		}
		// Incoming group mail carries a separate snapshot of the recipients.
		// Match complete actor IDs, never a prefix of a different account.
		if err := tx.Exec(`UPDATE remote_posts SET addressees=array_to_string(array_remove(string_to_array(addressees,' '),?),' ') WHERE addressees<>'' AND `+model.RecipientMatchSQL(model.PostRecipientsSQL, "?"), id, id, id).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE remote_posts SET batch_addressees=array_to_string(array_remove(string_to_array(batch_addressees,' '),?),' ') WHERE batch_addressees<>'' AND ?=ANY(string_to_array(batch_addressees,' '))`, id, id).Error; err != nil {
			return err
		}
		return forgetPrivateRecipients(tx.Where(model.RecipientMatchSQL(model.PrivateRecipientsSQL, "?"), id, id).Session(&gorm.Session{}), func(actor string) bool { return actor == id })
	}); err != nil {
		return err
	}
	if cachedErr == nil {
		forgetCachedImages([]string{actor.Icon})
	}
	return nil
}

// remoteActorHasDataHere reports whether anything removeRemoteActor would
// remove exists for an account.
func remoteActorHasDataHere(id string) (bool, error) {
	var known bool
	err := solitudes.System.DB.Raw(`SELECT EXISTS (SELECT 1 FROM remote_actors WHERE id = @id)
		OR EXISTS (SELECT 1 FROM fediverse_followers WHERE actor_id = @id)
		OR EXISTS (SELECT 1 FROM quote_grants WHERE actor=@id)
		OR EXISTS (SELECT 1 FROM comments WHERE remote_author_url<>'' AND remote_author_url=@id)
		OR EXISTS (SELECT 1 FROM comments WHERE private AND `+model.RecipientMatchSQL(model.PrivateRecipientsSQL, "@id")+`)
		OR EXISTS (SELECT 1 FROM followed_sources WHERE kind='fediverse' AND target = @id)
		OR EXISTS (SELECT 1 FROM remote_posts WHERE author_id = @id)
		OR EXISTS (SELECT 1 FROM remote_posts WHERE batch_addressees<>'' AND @id = ANY(string_to_array(batch_addressees,' ')))
		OR EXISTS (SELECT 1 FROM remote_posts WHERE addressees<>'' AND `+model.RecipientMatchSQL(model.PostRecipientsSQL, "@id")+`)
		OR EXISTS (SELECT 1 FROM comment_reactions WHERE remote_actor_id = @id)
 OR EXISTS (SELECT 1 FROM webmentions WHERE remote_actor_id = @id)`, sql.Named("id", id)).Scan(&known).Error
	if err != nil {
		return false, fmt.Errorf("look up remote account %s: %w", id, err)
	}
	return known, nil
}

func remoteActorFromCache(id string) (*model.RemoteActor, error) {
	var actor model.RemoteActor
	if err := solitudes.System.DB.Take(&actor, "id = ?", id).Error; err != nil {
		return nil, err
	}
	if !trustedInboxes(&actor) {
		return nil, gorm.ErrRecordNotFound
	}
	return &actor, nil
}

// cachedRemoteActor is remoteActorFromCache for what is sent: an account
// not cached here is nil, a read that fails is an error. Taken for "not
// cached", a failed read left the person answered out of the recipients.
func cachedRemoteActor(id string) (*model.RemoteActor, error) {
	actor, err := remoteActorFromCache(id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return actor, err
}

// addresseeInbox is the inbox a remote account is sent to, "" when it is
// not cached here or is blocked. A server's block is checked again when
// the delivery is queued (prepareDelivery); an account's block is checked
// here, as an inbox does not name its account: unchecked, a blocked
// account answered or followed still got the members' posts.
func addresseeInbox(id string) (string, error) {
	actor, err := cachedRemoteActor(id)
	if err != nil || actor == nil {
		return "", err
	}
	blocked, err := lookupBlockedActor(actor.ID)
	if err != nil || blocked {
		return "", err
	}
	return actor.Inbox, nil
}

// parentComment reads the comment a comment answers, for what is sent or
// who may read it: nil when it is gone, an error when the read fails.
// Taken for "gone", a failed read sent a reply as an answer to the
// article, or a private answer to the author of the post it was under.
func parentComment(db *gorm.DB, id string) (*model.Comment, error) {
	var parent model.Comment
	if err := db.Take(&parent, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &parent, nil
}
