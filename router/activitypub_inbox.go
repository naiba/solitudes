package router

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/adtac/go-akismet/akismet"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/notify"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/webmention"
)

// errUnverifiedActivity answers 401: the sender may retry once its key is
// reachable, unlike a malformed or unsupported activity.
var errUnverifiedActivity = errors.New("activity signature could not be verified")

// fediverseInbox receives activities for one actor or, on the shared inbox,
// for the whole site. Every activity must be signed by its actor.
func fediverseInbox(writer http.ResponseWriter, httpRequest *http.Request) error {
	var recipient *model.Account
	if id := routeParam(httpRequest, "id"); id != "" {
		account, err := federatedAccountByID(id)
		if err != nil {
			return writeStatus(writer, http.StatusNotFound)
		}
		recipient = account
	}
	body, err := io.ReadAll(io.LimitReader(httpRequest.Body, maxActivityBytes+1))
	if err != nil || len(body) > maxActivityBytes {
		return writeStatus(writer, http.StatusRequestEntityTooLarge)
	}
	activity, err := decodeObject(body)
	if err != nil {
		return writeStatus(writer, http.StatusBadRequest)
	}
	ctx, cancel := context.WithTimeout(httpRequest.Context(), 20*time.Second)
	defer cancel()
	sender, err := verifyActivitySender(ctx, httpRequest, body, activity)
	if err != nil {
		// A deleted account announces its own deletion, but its key is gone
		// with it; there is nothing to verify and nothing to keep.
		if activity.Type() == "Delete" && activitypub.ID(activity["object"]) == activitypub.ID(activity["actor"]) {
			removeRemoteActor(activitypub.ID(activity["actor"]))
			return writeStatus(writer, http.StatusAccepted)
		}
		log.Printf("fediverse inbox: %v", err)
		return writeStatus(writer, http.StatusUnauthorized)
	}
	if err := handleActivity(ctx, activity, sender, recipient); err != nil {
		log.Printf("fediverse inbox %s from %s: %v", activity.Type(), sender.ID, err)
		return writeStatus(writer, http.StatusBadRequest)
	}
	return writeStatus(writer, http.StatusAccepted)
}

// verifyActivitySender checks the HTTP signature and that the signer is the
// actor of the activity: a valid key of one actor must not speak for another.
func verifyActivitySender(ctx context.Context, httpRequest *http.Request, body []byte, activity activitypub.Object) (*model.RemoteActor, error) {
	parameters, err := activitypub.ParseSignature(httpRequest)
	if err != nil {
		return nil, err
	}
	actorURL := activitypub.ID(activity["actor"])
	if actorURL == "" || activitypub.KeyOwner(parameters.KeyID) != actorURL {
		return nil, errUnverifiedActivity
	}
	// Verify against the public URL: behind a proxy the request reaches the
	// application with another scheme or host than the sender signed.
	verified := httpRequest.Clone(ctx)
	if base, err := url.Parse(publicBaseURL()); err == nil {
		verified.Host = base.Host
	}
	for _, refresh := range []bool{false, true} {
		actor, err := remoteActor(ctx, actorURL, refresh)
		if err != nil {
			return nil, err
		}
		if actor.KeyID == parameters.KeyID && activitypub.Verify(verified, body, parameters, actor.PublicKeyPEM) == nil {
			return actor, nil
		}
	}
	return nil, errUnverifiedActivity
}

func handleActivity(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	switch activity.Type() {
	case "Follow":
		return acceptFollow(activity, sender, recipient)
	case "Undo":
		return undoActivity(activity, sender)
	case "Like", "Announce":
		return storeReaction(activity, sender)
	case "Create":
		return storeRemoteReply(ctx, activity, sender)
	case "Update":
		return updateRemoteReply(activity, sender)
	case "Delete":
		return deleteRemoteObject(activity, sender)
	}
	// Accept, Reject, Move and others need no action on this site.
	return nil
}

// acceptFollow records a follower and answers with Accept. Followers are
// accepted automatically: everything an actor publishes is public anyway.
func acceptFollow(activity activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	target := activitypub.ID(activity["object"])
	if recipient == nil {
		id := strings.TrimPrefix(target, actorID(""))
		if id == target {
			return errors.New("follow is not addressed to a local actor")
		}
		account, err := federatedAccountByID(id)
		if err != nil {
			return err
		}
		recipient = account
	}
	if target != actorID(recipient.ID) {
		return errors.New("follow names another actor")
	}
	follower := model.FediverseFollower{AccountID: recipient.ID, ActorID: sender.ID, Inbox: sender.Inbox, SharedInbox: sender.SharedInbox}
	if err := solitudes.System.DB.Clauses(clause.OnConflict{UpdateAll: true}).Create(&follower).Error; err != nil {
		return err
	}
	return enqueueDelivery(recipient.ID, []string{sender.Inbox}, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actorID(recipient.ID) + "#accepts/" + url.QueryEscape(activity.String("id")),
		"type":     "Accept",
		"actor":    actorID(recipient.ID),
		"object":   map[string]any(activity),
	})
}

func undoActivity(activity activitypub.Object, sender *model.RemoteActor) error {
	undone := activity.Embedded("object")
	undoneID := activitypub.ID(activity["object"])
	kind := ""
	if undone != nil {
		kind = undone.Type()
		if actor := activitypub.ID(undone["actor"]); actor != "" && actor != sender.ID {
			return errors.New("undo of another actor's activity")
		}
	}
	db := solitudes.System.DB
	switch kind {
	case "Follow":
		return db.Where("actor_id = ? AND account_id = ?", sender.ID, strings.TrimPrefix(activitypub.ID(undone["object"]), actorID(""))).
			Delete(&model.FediverseFollower{}).Error
	default:
		// Likes and announces are stored under their activity id, together
		// with who sent them, so only the sender can take them back.
		return db.Where("source = ? AND author_url = ?", undoneID, sender.URL).Delete(&model.Webmention{}).Error
	}
}

// storeReaction keeps a like or a boost of an article like the likes and
// reposts that arrive by Webmention, so all themes show them together.
func storeReaction(activity activitypub.Object, sender *model.RemoteActor) error {
	article, comment := localObjectFor(activitypub.ID(activity["object"]))
	if article == nil || comment != nil || article.DisableComment {
		return nil
	}
	kind := webmention.TypeLike
	if activity.Type() == "Announce" {
		kind = webmention.TypeRepost
	}
	now := time.Now()
	reaction := model.Webmention{ArticleID: article.ID, Source: activity.String("id"), Target: publicBaseURL() + siteurl.ArticlePath(article.Slug),
		Status: model.WebmentionVerified, Type: kind, AuthorName: remoteDisplayName(sender), AuthorURL: sender.URL,
		AuthorPhoto: sender.Icon, URL: sender.URL, PublishedAt: &now, NextCheckAt: now}
	if reaction.Source == "" || validateFetchURL(reaction.Source) != nil {
		return errors.New("reaction has no usable id")
	}
	return solitudes.System.DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&reaction).Error
}

// storeRemoteReply turns a public reply to an article, or to a comment on
// it, into a comment of that article. Replies that answer nothing here,
// private messages and followers-only posts are ignored.
func storeRemoteReply(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor) error {
	note := activity.Embedded("object")
	if note == nil {
		return nil
	}
	if activitypub.ID(note["attributedTo"]) != sender.ID || !note.IsPublic() {
		return nil
	}
	article, parent := localObjectFor(activitypub.ID(note["inReplyTo"]))
	if article == nil || article.DisableComment {
		return nil
	}
	remoteID := note.String("id")
	if validateFetchURL(remoteID) != nil {
		return errors.New("reply has no usable id")
	}
	content := activitypub.HTMLToText(note.String("content"), maxRemoteCommentRunes)
	if content == "" {
		return nil
	}
	comment := model.Comment{Nickname: remoteDisplayName(sender), Content: content, Website: sender.URL, Version: article.Version,
		ArticleID: &article.ID, Source: "activitypub", RemoteID: &remoteID, RemoteURL: webURLOrEmpty(activitypub.ID(note["url"])),
		RemoteAuthorURL: sender.ID, RemoteAvatar: sender.Icon, CreatedAt: time.Now()}
	if comment.RemoteURL == "" {
		comment.RemoteURL = remoteID
	}
	if parent != nil {
		comment.ReplyTo = &parent.ID
	}
	if published, err := time.Parse(time.RFC3339, note.String("published")); err == nil && published.Before(time.Now()) {
		comment.CreatedAt = published
	}
	if solitudes.System.Config.Akismet != "" {
		spam, err := akismet.Check(&akismet.Comment{Blog: publicBaseURL(), UserIP: "0.0.0.0", UserAgent: "ActivityPub",
			CommentType: "reply", Permalink: publicBaseURL() + siteurl.ArticlePath(article.Slug), CommentAuthor: comment.Nickname,
			CommentAuthorURL: sender.URL, CommentContent: content}, solitudes.System.Config.Akismet)
		if err != nil {
			log.Printf("akismet check of a fediverse reply: %v", err)
		}
		comment.IsSpam = spam
	}
	created := false
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Omit("Account").Clauses(clause.OnConflict{DoNothing: true}).Create(&comment)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		created = true
		if comment.CountsTowardArticle() {
			return tx.Model(&model.Article{}).Where("id = ?", article.ID).UpdateColumn("comment_num", gorm.Expr("comment_num + 1")).Error
		}
		return nil
	})
	if err == nil && created && !comment.IsSpam {
		go notify.TGNotify(&comment, article, nil)
	}
	return err
}

// updateRemoteReply applies an edit made on the reply's own server.
func updateRemoteReply(activity activitypub.Object, sender *model.RemoteActor) error {
	object := activity.Embedded("object")
	if object == nil {
		return nil
	}
	if object.Type() == "Person" || object.Type() == "Service" || object.Type() == "Application" {
		if object.String("id") == sender.ID {
			_, err := remoteActor(context.Background(), sender.ID, true)
			return err
		}
		return nil
	}
	content := activitypub.HTMLToText(object.String("content"), maxRemoteCommentRunes)
	if content == "" {
		return nil
	}
	return solitudes.System.DB.Model(&model.Comment{}).
		Where("remote_id = ? AND remote_author_url = ?", object.String("id"), sender.ID).
		Update("content", content).Error
}

// deleteRemoteObject removes a reply deleted at its origin, or everything of
// an actor that deleted its account. A deletion is honoured as a deletion:
// the fediverse expects withdrawn posts to disappear, not to be hidden.
func deleteRemoteObject(activity activitypub.Object, sender *model.RemoteActor) error {
	target := activitypub.ID(activity["object"])
	if target == sender.ID {
		removeRemoteActor(sender.ID)
		return nil
	}
	var comments []model.Comment
	if err := solitudes.System.DB.Where("remote_id = ? AND remote_author_url = ?", target, sender.ID).Find(&comments).Error; err != nil {
		return err
	}
	for i := range comments {
		if err := removeComment(comments[i]); err != nil {
			return err
		}
	}
	return nil
}

func removeRemoteActor(id string) {
	db := solitudes.System.DB
	var comments []model.Comment
	if db.Where("remote_author_url = ?", id).Find(&comments).Error == nil {
		for i := range comments {
			if err := removeComment(comments[i]); err != nil {
				log.Printf("remove comments of deleted actor %s: %v", id, err)
			}
		}
	}
	db.Where("actor_id = ?", id).Delete(&model.FediverseFollower{})
	if actor, err := remoteActorFromCache(id); err == nil {
		db.Where("author_url = ? AND source LIKE ?", actor.URL, "http%").Delete(&model.Webmention{})
	}
	db.Where("id = ?", id).Delete(&model.RemoteActor{})
}

func remoteActorFromCache(id string) (*model.RemoteActor, error) {
	var actor model.RemoteActor
	if err := solitudes.System.DB.Take(&actor, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &actor, nil
}
