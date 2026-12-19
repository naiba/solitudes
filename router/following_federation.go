package router

import (
	"context"
	"errors"
	"html"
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
	"github.com/naiba/solitudes/pkg/usercontent"
)

// fediverseCommentContent is a local comment as the HTML other servers
// show. Markdown uses direct links. Plain text is escaped into paragraphs.
func fediverseCommentContent(comment *model.Comment) string {
	if comment.Markdown {
		return usercontent.CommentHTML(comment.Content, nil)
	}
	var paragraphs []string
	for _, paragraph := range strings.Split(strings.TrimSpace(comment.Content), "\n\n") {
		paragraphs = append(paragraphs, "<p>"+strings.ReplaceAll(html.EscapeString(paragraph), "\n", "<br>")+"</p>")
	}
	return strings.Join(paragraphs, "")
}

// conversationRoot is the member reply that starts the conversation a
// comment of a reply page belongs to, for links: a read that fails stops
// at the comment it reached, whose page leads on to the conversation.
func conversationRoot(comment *model.Comment) string {
	root, _ := conversationRootOf(comment)
	return root
}

// conversationRootOf is conversationRoot for deciding who may read: a read
// that fails is an error, returned with the comment it reached.
func conversationRootOf(comment *model.Comment) (string, error) {
	return conversationRootAfter(comment, nil, nil)
}

// Build public reply links against the ancestry that will survive the edit.
// A parent being restored may still be hidden in the database until commit.
func conversationRootAfter(comment, removed, restored *model.Comment) (string, error) {
	id, parent := comment.ID, comment.ReplyTo
	// Removing a local root promotes its remote answers. They have no
	// member page, so link each surviving public branch at its first member.
	var member string
	public := !comment.Private && !comment.IsSpam && !comment.HeldWhileClosed
	if comment.AccountID != nil {
		member = id
	}
	// The rendering window limits siblings, not ancestry. UNION terminates
	// even if damaged rows form a cycle. Keep the original focus in the URL.
	if parent != nil {
		var ancestors []model.Comment
		if err := solitudes.System.DB.Raw(`WITH RECURSIVE parents AS (
 SELECT id,reply_to,account_id,private,is_spam,held_while_closed FROM comments WHERE id=?
 UNION SELECT c.id,c.reply_to,c.account_id,c.private,c.is_spam,c.held_while_closed FROM comments c JOIN parents p ON c.id=p.reply_to
 ) SELECT * FROM parents`, *parent).Scan(&ancestors).Error; err != nil {
			return id, err
		}
		byID := map[string]model.Comment{}
		for _, row := range ancestors {
			byID[row.ID] = row
		}
		for parent != nil {
			row, ok := byID[*parent]
			if !ok {
				break
			}
			delete(byID, *parent)
			if removed != nil && row.ID == removed.ID {
				parent = row.ReplyTo
				continue
			}
			// A restore is prepared while the old spam flag is still stored.
			if restored != nil && row.ID == restored.ID {
				row.IsSpam = false
			}
			public = public && !row.Private && !row.IsSpam && !row.HeldWhileClosed
			if row.AccountID != nil {
				member = row.ID
			}
			id, parent = row.ID, row.ReplyTo
		}
	}
	if public && parent == nil && member != "" {
		return member, nil
	}
	return id, nil
}

// replyPagePath is where a comment of a reply page is shown.
func replyPagePath(comment *model.Comment) string {
	return replyPagePathAt(comment, conversationRoot(comment))
}
func replyPagePathAt(comment *model.Comment, root string) string {
	if root == comment.ID {
		return "/replies/" + root
	}
	return "/replies/" + root + "?focus=" + comment.ID + "#comment-" + comment.ID
}

// fediverseMention is a Mention tag and the link that names it in the text.
// fediverseMention is an account a post mentions; name is how this site
// shows it to members.
type fediverseMention struct{ actor, handle, page, name string }

func (m fediverseMention) tag() map[string]any {
	return map[string]any{"type": "Mention", "href": m.actor, "name": m.handle}
}

func (m fediverseMention) link() string {
	page := m.page
	if page == "" {
		page = m.actor
	}
	user := strings.TrimPrefix(m.handle, "@")
	if name, _, ok := strings.Cut(user, "@"); ok {
		user = name
	}
	return `<span class="h-card"><a href="` + html.EscapeString(page) + `" class="u-url mention">@<span>` + html.EscapeString(user) + `</span></a></span>`
}

// conversationCommentObject describes a member's reply to a followed post,
// or a later comment of that conversation, as a Note. It names the post
// (or the comment) it answers and mentions its author, so their server
// threads it and tells them. A read that fails is an error (see
// parentComment): nothing is better sent than sent to the wrong people.
func conversationCommentObject(comment *model.Comment) (map[string]any, error) {
	db := solitudes.System.DB
	// Build the Note and Webmention from the same snapshot. A redirect
	// cleanup can invalidate the URL between preparation and commit.
	post := comment.RemotePost
	if post == nil {
		post = &model.RemotePost{}
		if err := db.Take(post, "id = ?", *comment.RemotePostID).Error; err != nil {
			return nil, err
		}
	}
	inReplyTo := post.ObjectID
	// Internal Feed keys are never public reply targets.
	if post.Kind == model.FollowKindFeed {
		inReplyTo = post.URL
	}
	cc := []string{actorID(comment.Account.ID) + "/followers"}
	var addressee *fediverseMention
	if post.AuthorID != "" {
		addressee = &fediverseMention{actor: post.AuthorID, handle: post.AuthorHandle, page: post.AuthorURL}
	}
	if comment.ReplyTo != nil {
		parent, err := parentComment(db.Preload("Account"), *comment.ReplyTo)
		if err != nil {
			return nil, err
		}
		if parent != nil {
			switch {
			case parent.RemoteID != nil:
				inReplyTo = *parent.RemoteID
				addressee = &fediverseMention{actor: parent.RemoteAuthorURL, page: parent.Website}
				actor, err := cachedRemoteActor(parent.RemoteAuthorURL)
				if err != nil {
					return nil, err
				}
				if actor != nil {
					addressee.handle = remoteHandle(actor)
				}
			case accountFederates(parent.Account):
				inReplyTo = publishedCommentID(parent, nil)
				addressee = &fediverseMention{actor: actorID(parent.Account.ID), handle: fediverseHandle(parent.Account), page: profileURL(parent.Account)}
			}
		}
	}
	content := fediverseCommentContent(comment)
	object := map[string]any{
		"id":           publishedCommentID(comment, nil),
		"type":         "Note",
		"attributedTo": actorID(comment.Account.ID),
		"inReplyTo":    inReplyTo,

		"published": comment.CreatedAt.UTC().Format(time.RFC3339),
		"to":        []string{activitypub.PublicAudience},
	}
	if inReplyTo == "" {
		delete(object, "inReplyTo")
	}
	if !comment.Private {
		object["url"] = publicBaseURL() + replyPagePath(comment)
		object["replies"] = publishedCommentID(comment, nil) + "/replies"
	}
	var mentions []fediverseMention
	// A handle is optional display text. The actor ID routes the reply.
	if addressee != nil && addressee.actor != "" {
		cc = append(cc, addressee.actor)
		mentions = []fediverseMention{*addressee}
	}
	object["cc"] = cc
	// A private reply is a direct message to the people answered, who are
	// mentioned (that makes Mastodon show it as one): not public, not to
	// the member's followers, and without a page address, as it has none.
	if comment.Private {
		recipients, err := privateReplyRecipientsOf(comment, post)
		if err != nil {
			return nil, err
		}
		mentions = recipients
		to := make([]string, 0, len(mentions))
		for _, mention := range mentions {
			to = append(to, mention.actor)
		}
		object["to"], object["cc"] = to, []string{}
		delete(object, "url")
	}
	content, tags := withMentions(content, mentions)
	if tags != nil {
		object["tag"] = tags
	}
	object["content"] = content
	if comment.Markdown {
		object["source"] = map[string]any{"content": comment.Content, "mediaType": "text/markdown"}
	}
	addEmojiTags(object)
	return object, nil
}

// privateReplyRecipients are the remote people a member's private reply
// goes to: the nearest remote author up the conversation, else the author
// of the followed post together with the others it was sent to, so an
// answer in a conversation of several people reaches all of them. A member
// may answer their own private reply; sent to the member answered, it went
// to this site's own actor and reached nobody.
//
// A parent that cannot be read is an error: taken for the end of the
// conversation, an answer to Carol went to Bob, whose post it was under,
// and Bob could fetch it.
func privateReplyRecipients(replyTo *string, post *model.RemotePost) ([]fediverseMention, error) {
	recipients, err := privateReplyAddressees(replyTo, post)
	if err != nil {
		return nil, err
	}
	return withoutBlockedMentions(recipients)
}

// privateReplyRecipientsOf are the remote people a member's private reply
// went to, fixed at send time. Replies without proof of their
// audience cannot inherit new participants from an edited parent.
func privateReplyRecipientsOf(comment *model.Comment, post *model.RemotePost) ([]fediverseMention, error) {
	if comment.PrivateTo == "" {
		return nil, nil
	}
	var recipients []fediverseMention
	for _, actor := range strings.Fields(comment.PrivateTo) {
		mention := knownMention(actor, "", "", "")
		if actor == post.AuthorID {
			mention = knownMention(actor, post.AuthorHandle, post.AuthorURL, post.AuthorName)
		}
		recipients = append(recipients, mention)
	}
	return withoutBlockedMentions(recipients)
}

// fixPrivateReplyRecipients records whom a member's private reply goes to
// as it is sent (see model.Comment.PrivateTo).
func fixPrivateReplyRecipients(comment *model.Comment) error {
	if !comment.Private {
		return nil
	}
	// A continuation inherits the original audience, minus later blocks.
	if comment.DirectTo != "" {
		kept, err := unblockedActors(comment.DirectRecipients())
		if err != nil {
			return err
		}
		if len(kept) == 0 {
			return errors.New("no remaining recipients")
		}
		comment.DirectTo = strings.Join(kept, " ")
		return nil
	}
	if comment.RemotePostID == nil {
		return errors.New("missing private reply target")
	}
	var post model.RemotePost
	if err := solitudes.System.DB.Take(&post, "id = ?", *comment.RemotePostID).Error; err != nil {
		return err
	}
	var recipients []fediverseMention
	var err error
	if comment.PrivateTo == "" {
		recipients, err = privateReplyRecipients(comment.ReplyTo, &post)
	} else {
		recipients, err = privateReplyRecipientsOf(comment, &post)
	}
	if err != nil {
		return err
	}
	actors := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		actors = append(actors, recipient.actor)
	}
	if len(actors) == 0 {
		return errors.New("no remaining recipients")
	}
	comment.PrivateTo = strings.Join(actors, " ")
	return nil
}

// withoutBlockedMentions leaves blocked accounts out (see unblockedActors).
func withoutBlockedMentions(recipients []fediverseMention) ([]fediverseMention, error) {
	actors := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		actors = append(actors, recipient.actor)
	}
	kept, err := unblockedActors(actors)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(recipients, func(recipient fediverseMention) bool { return !slices.Contains(kept, recipient.actor) }), nil
}

// privateReplyAddressees is privateReplyRecipients, blocked accounts
// included.
func privateReplyAddressees(replyTo *string, post *model.RemotePost) ([]fediverseMention, error) {
	db := solitudes.System.DB
	for steps := 0; replyTo != nil && steps < 200; steps++ {
		parent, err := parentComment(db.Select("id, reply_to, remote_id, remote_author_url, website, nickname,private,private_to"), *replyTo)
		if err != nil {
			return nil, err
		}
		if parent == nil {
			return nil, gorm.ErrRecordNotFound
		}
		// A removed intermediate message must never expand the saved audience.
		if parent.PrivateTo != "" || parent.Private && parent.RemoteID == nil {
			return privateReplyRecipientsOf(parent, post)
		}
		if parent.RemoteID != nil {
			return []fediverseMention{knownMention(parent.RemoteAuthorURL, "", parent.Website, parent.Nickname)}, nil
		}
		replyTo = parent.ReplyTo
	}
	if replyTo != nil {
		return nil, gorm.ErrRecordNotFound
	}
	recipients := []fediverseMention{knownMention(post.AuthorID, post.AuthorHandle, post.AuthorURL, post.AuthorName)}
	for _, actor := range strings.Fields(post.Addressees) {
		if actor != post.AuthorID {
			recipients = append(recipients, knownMention(actor, "", "", ""))
		}
	}
	return recipients, nil
}

// A discussion may outlive the cached author. Discover the current inbox
// after the caller checks access and before taking locks for the submission.
func interactionAuthor(ctx context.Context, id string) (*model.RemoteActor, error) {
	if validateFetchURL(id) != nil {
		return nil, newHTTPError(409)
	}
	blocked, err := lookupBlockedActor(id)
	if err != nil {
		return nil, err
	}
	if blocked {
		return nil, newHTTPError(403)
	}
	actor, err := remoteActor(ctx, id, false)
	if err != nil {
		if retryDocumentFetch(err) {
			return nil, newHTTPError(503)
		}
		return nil, newHTTPError(409)
	}
	if !trustedInboxes(actor) {
		return nil, newHTTPError(409)
	}
	return actor, nil
}

// knownMention describes an account to mention, completed from what this
// site knows of it.
func knownMention(actor, handle, page, name string) fediverseMention {
	mention := fediverseMention{actor: actor, handle: handle, page: page, name: name}
	if cached, err := remoteActorFromCache(actor); err == nil {
		if mention.handle == "" {
			mention.handle = remoteHandle(cached)
		}
		if mention.page == "" {
			mention.page = cached.URL
		}
		if mention.name == "" {
			mention.name = remoteDisplayName(cached)
		}
	}
	if mention.name == "" {
		mention.name = mention.handle
	}
	if mention.name == "" {
		mention.name = actor
	}
	return mention
}

// mentionNames names the people of a list, joined by separator.
func mentionNames(mentions []fediverseMention, separator string) string {
	names := make([]string, 0, len(mentions))
	for _, mention := range mentions {
		// Display names collide across instances. Identify the actual destination.
		names = append(names, firstNonEmpty(mention.handle, mention.actor))
	}
	return strings.Join(names, separator)
}

// withMentions puts the mentions at the start of a post's text, as servers
// show them, and returns their tags. Accounts without a known handle are
// still addressed, only not written in the text.
func withMentions(content string, mentions []fediverseMention) (string, []any) {
	var links []string
	var tags []any
	for _, mention := range mentions {
		if mention.actor == "" || mention.handle == "" {
			continue
		}
		links = append(links, mention.link())
		tags = append(tags, mention.tag())
	}
	if len(links) == 0 {
		return content, nil
	}
	prefix := strings.Join(links, " ")
	if strings.HasPrefix(content, "<p>") {
		return "<p>" + prefix + " " + strings.TrimPrefix(content, "<p>"), tags
	}
	return "<p>" + prefix + "</p>" + content, tags
}

// storeConversationReply keeps an answer, received from the fediverse, to
// a comment of a member's reply page.
func storeConversationReply(note activitypub.Object, sender *model.RemoteActor, parent *model.Comment) error {
	return untilUnchanged(func() error { return storeConversationReplyOnce(note, sender, parent) })
}
func storeConversationReplyOnce(note activitypub.Object, sender *model.RemoteActor, parent *model.Comment) error {
	remoteID := note.String("id")
	if validateFetchURL(remoteID) != nil {
		return nil
	}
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
	comment := model.Comment{Nickname: remoteDisplayName(sender), Content: content, Website: sender.URL, Source: "activitypub",
		RemoteID: &remoteID, RemoteUpdatedAt: revision, RemoteURL: webURLOrEmpty(activitypub.ID(note["url"])), RemoteAuthorURL: sender.ID, RemoteAvatar: sender.Icon, RemoteEmojis: emojiTags(note), AuthorEmojis: sender.Emojis,
		RemotePostID: parent.RemotePostID, ReplyTo: &parent.ID, CreatedAt: time.Now()}
	if comment.RemoteURL == "" {
		comment.RemoteURL = remoteID
	}
	if published, err := time.Parse(time.RFC3339, note.String("published")); err == nil && published.Before(time.Now()) {
		comment.CreatedAt = published
	}
	// Stored once, checked once (see storeRemoteReply).
	var repeats int64
	if err := solitudes.System.DB.Model(&model.Comment{}).Where("remote_id = ?", remoteID).Count(&repeats).Error; err != nil {
		return err
	}
	if repeats > 0 {
		return nil
	}
	if solitudes.System.Config().Akismet != "" {
		// Unchecked text waits for the administrator, like other replies.
		comment.IsSpam = akismetSaysSpam(&akismet.Comment{Blog: publicBaseURL(), UserIP: "0.0.0.0", UserAgent: "ActivityPub",
			CommentType: "reply", Permalink: publicBaseURL() + replyPagePath(parent), CommentAuthor: comment.Nickname,
			CommentAuthorURL: sender.URL, CommentContent: content})
	}
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if blocked, err := remoteCommentBlocked(tx, sender.ID, remoteID); err != nil || blocked {
			return err
		}
		if err := confirmReplyBody(tx, note, &comment); err != nil {
			return err
		}
		if ok, err := acceptsPublicReply(tx, &comment); err != nil || !ok {
			return err
		}
		if err := tx.Omit("Account", "RemotePost").Clauses(clause.OnConflict{DoNothing: true}).Create(&comment).Error; err != nil {
			return err
		}
		// Only a redundant public crawl copy belongs to this discussion.
		// A private grant or an independent source survives deduplication.
		return tx.Exec(`DELETE FROM remote_posts p WHERE p.object_id=? AND p.author_id=? AND p.visibility IN ('public','unlisted')
 AND p.thread_root_id=(SELECT COALESCE(thread_root_id,id) FROM remote_posts WHERE id=?)
 AND NOT EXISTS(SELECT 1 FROM remote_post_origins o WHERE o.post_id=p.id)
 AND NOT EXISTS(SELECT 1 FROM remote_post_recipients x WHERE x.post_id=p.id)
 AND NOT EXISTS (SELECT 1 FROM comments c WHERE c.remote_post_id=p.id) AND NOT EXISTS (SELECT 1 FROM remote_reactions r WHERE r.post_id=p.id)`, remoteID, sender.ID, parent.RemotePostID).Error
	})
}

func followActivityID(accountID string) string {
	return actorID(accountID) + "#follows/" + uuid.NewString()
}

// followDelivery prepares the request asking a remote account to let a
// member follow it, queued with the follow (see saveAndSend).
func followDelivery(source *model.FollowedSource, inbox string) (*preparedDelivery, error) {
	return prepareDelivery(source.AccountID, []string{inbox}, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams", "id": source.FollowActivityID, "type": "Follow",
		"actor": actorID(source.AccountID), "object": source.Target,
	})
}

// unfollowDelivery prepares the withdrawal of a member's follow (Undo of
// the Follow), queued with the unfollow; nil when there is nothing to
// withdraw. A lookup that fails is an error: logged and passed over, the
// follow ended here and went on there.
func unfollowDelivery(source *model.FollowedSource) (*preparedDelivery, error) {
	if source.FollowActivityID == "" {
		return nil, nil
	}
	inbox, err := addresseeInbox(source.Target)
	if err != nil || inbox == "" {
		return nil, err
	}
	return prepareDelivery(source.AccountID, []string{inbox}, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams", "id": newActivityID(source.AccountID), "type": "Undo",
		"actor":  actorID(source.AccountID),
		"object": map[string]any{"id": source.FollowActivityID, "type": "Follow", "actor": actorID(source.AccountID), "object": source.Target},
	})
}

// reactionActivity is the Like or Announce a member sent for a post.
func reactionActivity(reaction *model.RemoteReaction, post *model.RemotePost) map[string]any {
	activity := map[string]any{"id": reaction.ActivityID, "actor": actorID(reaction.AccountID), "object": post.ObjectID}
	if reaction.Kind == model.ReactionAnnounce {
		activity["type"] = "Announce"
		activity["published"] = reaction.CreatedAt.UTC().Format(time.RFC3339)
		activity["to"] = []string{activitypub.PublicAudience}
		activity["cc"] = []string{post.AuthorID, actorID(reaction.AccountID) + "/followers"}
	} else {
		// Only the author is addressed. A public post does not make its likes public.
		activity["type"] = "Like"
		activity["to"] = []string{post.AuthorID}
	}
	return activity
}

func reactionEnvelope(reaction *model.RemoteReaction, post *model.RemotePost, undo bool) map[string]any {
	activity := reactionActivity(reaction, post)
	if undo {
		activity = map[string]any{"id": newActivityID(reaction.AccountID), "type": "Undo", "actor": actorID(reaction.AccountID),
			"object": activity, "to": activity["to"]}
		if cc, ok := activity["object"].(map[string]any)["cc"]; ok {
			activity["cc"] = cc
		}
	}
	activity["@context"] = "https://www.w3.org/ns/activitystreams"
	return activity
}

// reactionDelivery prepares a like or boost, or with undo its withdrawal,
// queued with the reaction's save (see saveAndSend).
func reactionDelivery(reaction *model.RemoteReaction, post *model.RemotePost, undo bool) (*preparedDelivery, error) {
	activity := reactionEnvelope(reaction, post, undo)
	// A boost can share a row with a follower broadcast. Keep the
	// post author's destination explicit even when both addresses coincide.
	inbox, err := addresseeInbox(post.AuthorID)
	if err != nil {
		return nil, err
	}
	inboxes := []string{inbox}
	if reaction.Kind == model.ReactionAnnounce {
		followers, err := followerInboxes(reaction.AccountID)
		if err != nil {
			return nil, err
		}
		inboxes = append(inboxes, followers...)
	}
	return (&pendingDelivery{accountID: reaction.AccountID, activity: activity, inboxes: inboxes, namedInboxes: map[string]string{post.AuthorID: inbox}}).prepare()
}

// Moderation and personal removal can take away the controls for a live post.
// Scope a personal removal to that recipient, and withdraw in the same transaction.
// A concurrent member Undo owns the same reaction row, so only one wins.
func withdrawPostReactions(tx *gorm.DB, post *model.RemotePost, accountID string) error {
	var reactions []model.RemoteReaction
	query := tx.Clauses(lockForUpdate).Where("post_id=?", post.ID)
	if accountID != "" {
		query = query.Where("account_id=?", accountID)
	}
	if err := query.Order("id").Find(&reactions).Error; err != nil || len(reactions) == 0 {
		return err
	}
	blocks, err := readFediverseBlocks(tx)
	if err != nil {
		return err
	}
	var author model.RemoteActor
	if err := tx.Where("id=?", post.AuthorID).Find(&author).Error; err != nil {
		return err
	}
	var inbox string
	if !blocks.actor(post.AuthorID) && trustedInboxes(&author) {
		inbox = author.Inbox
	}
	for _, r := range reactions {
		inboxes := []string{inbox}
		if r.Kind == model.ReactionAnnounce {
			followers, err := readFollowerInboxes(tx, r.AccountID, true)
			if err != nil {
				return err
			}
			inboxes = append(inboxes, followers...)
		}
		pending := pendingDelivery{accountID: r.AccountID, activity: reactionEnvelope(&r, post, true), inboxes: inboxes, namedInboxes: map[string]string{post.AuthorID: inbox}}
		delivery, err := pending.prepareWithBlocks(func(hosts []string) (map[string]bool, error) {
			blocked := map[string]bool{}
			for _, host := range hosts {
				blocked[host] = blocks.host(host)
			}
			return blocked, nil
		})
		if err != nil {
			return err
		}
		if err := delivery.storeIn(tx); err != nil {
			return err
		}
	}
	return tx.Delete(&reactions).Error
}

// prepareReplyWebmention tells a followed feed's site about a member's reply
// (W3C Webmention): the reply page links to the entry with u-in-reply-to.
// Sent again when the reply is deleted, the receiver finds the page gone.
//
// The returned function queues it in the transaction that saves the reply
// (see saveAndSend).
func prepareReplyWebmention(comment *model.Comment, post *model.RemotePost) (func(tx *gorm.DB) error, error) {
	// Disabling new notifications does not cancel withdrawals of prior sends.
	if !webmentionEnabled() || post.URL == "" || post.Kind != model.FollowKindFeed || comment.ReplyTo != nil {
		return func(*gorm.DB) error { return nil }, nil
	}
	return prepareOutgoingWebmentions(publicBaseURL()+"/replies/"+comment.ID, nil, &comment.ID, map[string]bool{post.URL: true})
}

// resendReplyWebmentionsIn queues again, in tx (the deletion or hiding of
// the reply), what a reply had sent.
func resendReplyWebmentionsIn(tx *gorm.DB, commentID string) error {
	return tx.Model(&model.OutgoingWebmention{}).Where("comment_id = ?", commentID).Updates(outgoingWebmentionRestart()).Error
}

// accountReactions lists which of the posts a member liked or boosted.
func accountReactions(db *gorm.DB, accountID string, postIDs []string) (map[string]map[string]bool, error) {
	reactions := map[string]map[string]bool{}
	if len(postIDs) == 0 {
		return reactions, nil
	}
	var rows []model.RemoteReaction
	if err := db.Raw(`SELECT post_id,kind FROM remote_reactions WHERE account_id=? AND post_id=ANY(?::uuid[])
 UNION ALL SELECT post_id,'vote' FROM remote_ballots WHERE account_id=? AND post_id=ANY(?::uuid[])`, accountID, pq.Array(postIDs), accountID, pq.Array(postIDs)).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if reactions[row.PostID] == nil {
			reactions[row.PostID] = map[string]bool{}
		}
		reactions[row.PostID][row.Kind] = true
	}
	return reactions, nil
}
