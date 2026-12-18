package router

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/akismet"
)

// Private messages are shown as conversations. ActivityPub has no
// conversation object: each message is a post of its own, and a reply
// names what it answers (inReplyTo). A conversation here is a message
// that answers nothing private (or a new message a member wrote), with
// everything that answers it, directly or not.

// Page through mailbox reads so older unread messages remain reachable.
// A conversation may span many pages. Reactions and read receipts bind
// the complete ID list as one PostgreSQL array to avoid the parameter limit.
const privateMessageBatchSize = 2000

// privateItem is one message of a member's conversations: received from
// another server, or sent by the member.
type privateItem struct {
	At            time.Time
	Received      *model.RemotePost
	Sent          *model.Comment
	Unread        bool
	TargetMissing bool
}

func (i privateItem) id() string {
	if i.Sent != nil {
		return i.Sent.ID
	}
	return i.Received.ID
}

// loadPrivateItems reads the private messages a member received (and was
// named in) and the ones they sent, oldest first.
func loadPrivateItems(account *model.Account) ([]privateItem, error) {
	db := solitudes.System.DB
	// Only what sorts messages into conversations and names their people
	// is read here, into small structs; fillPrivateItems reads the messages
	// a page shows. Every message was read whole, its text too, to show 20
	// conversations: at 2000 messages that was 45 ms and 9 MB a view, most
	// of it copying rows.
	//
	// Read every batch of deliveries newest first and fetch the matching
	// posts by ID. A single join scanned every followed post to find
	// the few thousand delivered to this member.
	type delivery struct {
		PostID     string
		ReadAt     *time.Time
		ReceivedAt time.Time
	}
	type messageHead struct {
		ID, ObjectID, AuthorID, AuthorName, AuthorHandle, AuthorURL, InReplyTo, Addressees, Visibility string
		ThreadRootID                                                                                   *string
	}
	items := make([]privateItem, 0, privateMessageBatchSize)

	var last *delivery
	for {
		// A message held for this member is not theirs to see (see
		// RemotePostRecipient.HeldAsSpam); held for others, it is.
		query := db.Model(&model.RemotePostRecipient{}).Select("post_id, read_at, received_at").Where("account_id = ? AND mentioned AND NOT held_as_spam", account.ID)
		if last != nil {
			query = query.Where("(received_at, post_id) < (?, ?)", last.ReceivedAt, last.PostID)
		}
		// Scanned by hand: through gorm's reflection, copying the rows
		// was most of the page's time.
		batch := make([]delivery, 0, privateMessageBatchSize)
		err := scanRows(query.Order("received_at DESC, post_id DESC").Limit(privateMessageBatchSize), func(rows *sql.Rows) error {
			var item delivery
			if err := rows.Scan(&item.PostID, &item.ReadAt, &item.ReceivedAt); err != nil {
				return err
			}
			batch = append(batch, item)
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		ids := make([]string, 0, len(batch))
		for _, item := range batch {
			ids = append(ids, item.PostID)
		}
		heads := make([]messageHead, 0, len(ids))
		err = scanRows(db.Model(&model.RemotePost{}).Select("id,object_id, author_id, author_name, author_handle, author_url, in_reply_to, addressees, visibility, thread_root_id").
			Where("id IN ? AND deleted_at IS NULL", ids), func(rows *sql.Rows) error {
			// These text columns may hold NULL (rows written before they had
			// defaults, or by hand): read as empty, as gorm reads them. Read
			// into plain strings, one NULL failed the whole page.
			var head messageHead
			var authorID, authorName, authorHandle, authorURL, inReplyTo, addressees, visibility sql.NullString
			if err := rows.Scan(&head.ID, &head.ObjectID, &authorID, &authorName, &authorHandle, &authorURL, &inReplyTo, &addressees, &visibility, &head.ThreadRootID); err != nil {
				return err
			}
			head.AuthorID, head.AuthorName, head.AuthorHandle, head.AuthorURL = authorID.String, authorName.String, authorHandle.String, authorURL.String
			head.InReplyTo, head.Addressees, head.Visibility = inReplyTo.String, addressees.String, visibility.String
			heads = append(heads, head)
			return nil
		})
		if err != nil {
			return nil, err
		}
		kept := make(map[string]*messageHead, len(heads))
		for i := range heads {
			kept[heads[i].ID] = &heads[i]
		}
		for _, item := range batch {
			head, ok := kept[item.PostID]
			if !ok {
				continue
			}

			items = append(items, privateItem{At: item.ReceivedAt, Unread: item.ReadAt == nil, Received: &model.RemotePost{
				ID: head.ID, ObjectID: head.ObjectID, AuthorID: head.AuthorID, AuthorName: head.AuthorName, AuthorHandle: head.AuthorHandle, AuthorURL: head.AuthorURL,
				InReplyTo: head.InReplyTo, Addressees: head.Addressees, Visibility: head.Visibility, ThreadRootID: head.ThreadRootID}})
		}
		if len(batch) < privateMessageBatchSize {
			break
		}
		last = &batch[len(batch)-1]
	}
	type sentHead struct {
		FederationGeneration             int
		ID                               string
		CreatedAt                        time.Time
		AccountID, ReplyTo, RemotePostID *string
		DirectTo, PrivateTo              string
		Private, IsSpam, TargetMissing   bool
	}
	var sent []sentHead
	// A sent message keeps its history and audience even if the source was
	// withdrawn or removed from this mailbox. Neither grants access back.
	if err := db.Table("comments AS c").Select(`c.id, c.created_at, c.account_id, c.reply_to, c.remote_post_id,
  c.federation_generation, c.direct_to, c.private_to, c.private, c.is_spam,
  c.remote_post_id IS NOT NULL AND NOT EXISTS (
   SELECT 1 FROM remote_posts p WHERE p.id=c.remote_post_id AND p.deleted_at IS NULL AND `+privatePostFor("p", "c.account_id")+`
  ) AS target_missing`).
		Where(sentPrivateCondition, account.ID).Order("c.created_at DESC").Find(&sent).Error; err != nil {
		return nil, err
	}
	for _, head := range sent {
		items = append(items, privateItem{At: head.CreatedAt, TargetMissing: head.TargetMissing, Sent: &model.Comment{ID: head.ID, FederationGeneration: head.FederationGeneration, CreatedAt: head.CreatedAt, AccountID: head.AccountID,
			ReplyTo: head.ReplyTo, RemotePostID: head.RemotePostID, DirectTo: head.DirectTo, PrivateTo: head.PrivateTo, Private: head.Private, IsSpam: head.IsSpam}})
	}
	sort.SliceStable(items, func(a, b int) bool {
		if !items[a].At.Equal(items[b].At) {
			return items[a].At.Before(items[b].At)
		}
		return items[a].id() < items[b].id()
	})
	return items, nil
}

// scanRows runs query and hands each row to scan.
func scanRows(query *gorm.DB, scan func(*sql.Rows) error) error {
	rows, err := query.Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

var errMessageWithdrawn = errors.New("message withdrawn during grouping")

// fillPrivateItems reads in full the messages about to be shown, read by
// loadPrivateItems with only what sorts them into conversations.
func fillPrivateItems(accountID string, items []privateItem) error {
	for len(items) > privateMessageBatchSize {
		if err := fillPrivateItems(accountID, items[:privateMessageBatchSize]); err != nil {
			return err
		}
		items = items[privateMessageBatchSize:]
	}
	var postIDs, commentIDs []string
	for _, item := range items {
		if item.Sent != nil {
			commentIDs = append(commentIDs, item.Sent.ID)
		} else {
			postIDs = append(postIDs, item.Received.ID)
		}
	}
	db := solitudes.System.DB
	posts := map[string]model.RemotePost{}
	if len(postIDs) > 0 {
		var found []model.RemotePost
		// Recheck visibility when loading bodies after grouping.
		if err := db.Where("id IN ? AND deleted_at IS NULL AND EXISTS (SELECT 1 FROM remote_post_recipients x WHERE x.post_id=remote_posts.id AND x.account_id=? AND x.mentioned AND NOT x.held_as_spam)", postIDs, accountID).Find(&found).Error; err != nil {
			return err
		}
		for _, post := range found {
			posts[post.ID] = post
		}
	}
	comments := map[string]model.Comment{}
	if len(commentIDs) > 0 {
		var found []model.Comment
		// Sent drafts under review belong to the sender too. Keep the owner check.
		if err := db.Table("comments AS c").Preload("Account").Where("c.id IN ?", commentIDs).Where(sentPrivateCondition, accountID).Find(&found).Error; err != nil {
			return err
		}
		for _, comment := range found {
			comments[comment.ID] = comment
		}
	}
	for _, item := range items {
		if item.Sent != nil {
			if comment, ok := comments[item.Sent.ID]; ok {
				*item.Sent = comment
			} else {
				return errMessageWithdrawn
			}
		} else if post, ok := posts[item.Received.ID]; ok {
			*item.Received = post
		} else {
			return errMessageWithdrawn
		}
	}
	return nil
}

// conversationKeys finds the conversation of each message by following
// what it answers, remembering what it looked up. A key is "c-" and the
// id of the local comment that starts it, or "p-" and the id of the
// remote post that does.
type conversationKeys struct {
	// Index only this viewer’s messages. A global lookup per reply both
	// repeated reads and let another viewer’s parent determine this key.
	byObject, byID map[string]*model.RemotePost
	byComment      map[string]*model.Comment
	posts          map[string]string
	comments       map[string]string
	// audiences are the remote people each of the member's messages went
	// to, by comment id (see joins).
	audiences map[string][]string
	// commentPrefix starts the ActivityPub id of this site's comments,
	// worked out once: building it for every message was a sixth of the
	// time spent sorting them.
	commentPrefix string
}

func newConversationKeys(items []privateItem) *conversationKeys {
	k := &conversationKeys{posts: map[string]string{}, comments: map[string]string{}, audiences: map[string][]string{}, commentPrefix: commentObjectID(""), byObject: map[string]*model.RemotePost{}, byID: map[string]*model.RemotePost{}, byComment: map[string]*model.Comment{}}
	for _, item := range items {
		if p := item.Received; p != nil {
			k.byObject[p.ObjectID] = p
			k.byID[p.ID] = p
		} else {
			k.byComment[item.Sent.ID] = item.Sent
		}
	}
	return k
}

// maxConversationDepth bounds how far up a conversation is followed.
const maxConversationDepth = 60

// A received message joins the conversation of what it answers only when
// its author is one of that message's people: its author or whom it went
// to. Anyone can answer anything: grouped by the followed post a private
// message was under (its discussion), or by any message it named, a
// stranger writing to a member joined the member's conversation with
// someone else and, newest, took the member's next reply. Otherwise the
// message starts a conversation of its own.
func (k *conversationKeys) joinsPost(author string, parent *model.RemotePost) bool {
	if !parent.IsPrivate() {
		return false
	}
	if parent.AuthorID == author {
		return true
	}
	for _, actor := range strings.Fields(parent.Addressees) {
		if actor == author {
			return true
		}
	}
	return false
}

func (k *conversationKeys) joinsComment(author string, parent *model.Comment) bool {
	if !parent.Private {
		return false
	}
	if parent.DirectTo != "" || parent.PrivateTo != "" {
		return slices.Contains(strings.Fields(parent.DirectTo+" "+parent.PrivateTo), author)
	}
	audience, ok := k.audiences[parent.ID]
	if !ok {
		for _, mention := range sentRecipients(parent) {
			audience = append(audience, mention.actor)
		}
		k.audiences[parent.ID] = audience
	}
	for _, actor := range audience {
		if actor == author {
			return true
		}
	}
	return false
}

func (k *conversationKeys) ofPost(post *model.RemotePost, depth int) string {
	if key, ok := k.posts[post.ID]; ok {
		return key
	}
	key := "p-" + post.ID
	switch {
	case depth < maxConversationDepth && strings.HasPrefix(post.InReplyTo, k.commentPrefix):
		// Match discussionRootFor: invalid or future generations have no parent.
		commentID, generation, valid := splitObjectGeneration(strings.TrimPrefix(post.InReplyTo, k.commentPrefix))
		if parent := k.byComment[commentID]; valid && parent != nil && generation <= parent.FederationGeneration && k.joinsComment(post.AuthorID, parent) {
			key = k.ofComment(parent, depth+1)
		}
	case depth < maxConversationDepth && post.InReplyTo != "":
		if parent := k.byObject[post.InReplyTo]; parent != nil && k.joinsPost(post.AuthorID, parent) {
			key = k.ofPost(parent, depth+1)
		}
	}
	k.posts[post.ID] = key
	return key
}

func (k *conversationKeys) ofComment(comment *model.Comment, depth int) string {
	if key, ok := k.comments[comment.ID]; ok {
		return key
	}
	key := "c-" + comment.ID
	switch {
	case depth >= maxConversationDepth:
	case comment.ReplyTo != nil:
		if parent := k.byComment[*comment.ReplyTo]; parent != nil {
			key = k.ofComment(parent, depth+1)
		}
	case comment.RemotePostID != nil:
		// A followers-only root may be visible without being a message itself.
		key = "p-" + *comment.RemotePostID
		if post := k.byID[*comment.RemotePostID]; post != nil {
			key = k.ofPost(post, depth+1)
		}
	}
	k.comments[comment.ID] = key
	return key
}

func (k *conversationKeys) of(item privateItem) string {
	if item.Sent != nil {
		return k.ofComment(item.Sent, 0)
	}
	return k.ofPost(item.Received, 0)
}

// privateConversation is the messages of one conversation, oldest first.
type privateConversation struct {
	Key   string
	Items []privateItem
}

func (c privateConversation) last() privateItem { return c.Items[len(c.Items)-1] }

// groupConversations sorts messages into conversations, the one with the
// newest message first.
func groupConversations(items []privateItem) []privateConversation {
	keys := newConversationKeys(items)
	index := map[string]int{}
	var conversations []privateConversation
	for _, item := range items {
		key := keys.of(item)
		at, ok := index[key]
		if !ok {
			at = len(conversations)
			index[key] = at
			conversations = append(conversations, privateConversation{Key: key})
		}
		conversations[at].Items = append(conversations[at].Items, item)
	}
	sort.SliceStable(conversations, func(a, b int) bool { return conversations[a].last().At.After(conversations[b].last().At) })
	return conversations
}

// people are the people of other servers in a conversation: authors of
// what was received, and whom it went to.
func (c privateConversation) people() []fediverseMention {
	seen := map[string]bool{}
	var people []fediverseMention
	// A person is looked up the first time only. Every message looked its
	// author and addressees up again (this site's member too) before they
	// were compared with the people found: two lookups per message of a
	// long conversation between two people.
	ownPrefix := publicBaseURL() + "/"
	skip := func(actor string) bool {
		return actor == "" || seen[actor] || strings.HasPrefix(actor, ownPrefix)
	}
	add := func(actor, handle, page, name string) {
		if skip(actor) {
			return
		}
		seen[actor] = true
		people = append(people, knownMention(actor, handle, page, name))
	}
	for _, item := range c.Items {
		if item.Received != nil {
			post := item.Received
			add(post.AuthorID, post.AuthorHandle, post.AuthorURL, post.AuthorName)
			for _, actor := range strings.Fields(post.Addressees) {
				add(actor, "", "", "")
			}
			continue
		}
		if item.Sent.DirectTo != "" || item.Sent.PrivateTo != "" {
			for _, recipient := range strings.Fields(item.Sent.DirectTo + " " + item.Sent.PrivateTo) {
				add(recipient, "", "", "")
			}
			continue
		}
		for _, mention := range sentRecipients(item.Sent) {
			if !skip(mention.actor) {
				seen[mention.actor] = true
				people = append(people, mention)
			}
		}
	}
	return people
}

// sentRecipients are whom a member's private message went to, as pages
// show and group conversations: a read that fails shows nobody (logged),
// and sends nothing (what is sent reads privateReplyRecipients itself).
func sentRecipients(comment *model.Comment) []fediverseMention {
	if comment.DirectTo != "" {
		recipients, err := unblockedActors(comment.DirectRecipients())
		if err != nil {
			log.Printf("recipients of message %s: %v", comment.ID, err)
		}
		var mentions []fediverseMention
		for _, recipient := range recipients {
			mentions = append(mentions, knownMention(recipient, "", "", ""))
		}
		return mentions
	}
	if comment.RemotePostID == nil {
		return nil
	}
	var post model.RemotePost
	if err := solitudes.System.DB.Take(&post, "id = ?", *comment.RemotePostID).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("recipients of message %s: %v", comment.ID, err)
		}
		return nil
	}
	recipients, err := privateReplyRecipientsOf(comment, &post)
	if err != nil {
		log.Printf("recipients of message %s: %v", comment.ID, err)
	}
	return recipients
}

// context says what a conversation started from, when it did not start
// as a private message.
func (c privateConversation) context(viewerID string) privateContext {
	first := c.Items[0]
	if first.Received != nil {
		return privateContextOf(first.Received, viewerID)
	}
	if first.Sent.RemotePostID != nil && !first.TargetMissing {
		// Only the post itself is known to have been readable by the sender.
		return privateContext{Kind: "post", Link: "/following/posts/" + *first.Sent.RemotePostID}
	}
	return privateContext{Kind: "message"}
}

// conversationSummary is a conversation as the messages page lists it.
type conversationSummary struct {
	Key        string
	People     []messageRecipientView
	Context    privateContext
	LastAuthor string
	LastText   string
	LastSent   bool
	LastAt     time.Time
	Count      int
	Unread     int
	Held       bool
}

func summarizeConversation(conversation privateConversation, viewerID string) conversationSummary {
	summary := conversationSummary{Key: conversation.Key, Context: conversation.context(viewerID), Count: len(conversation.Items)}
	for _, mention := range conversation.people() {
		summary.People = append(summary.People, newMessageRecipientView(mention))
	}
	for _, item := range conversation.Items {
		if item.Unread {
			summary.Unread++
		}
	}
	last := conversation.last()
	summary.LastAt = last.At
	if last.Sent != nil {
		summary.LastSent, summary.Held = true, last.Sent.IsSpam
		summary.LastAuthor = last.Sent.PublicName()
		summary.LastText = clipText(commentText(last.Sent.Content, last.Sent.Markdown), 140)
	} else {
		summary.LastAuthor = last.Received.AuthorName
		// A title or an attachment can be the entire message.
		text := firstNonEmpty(activitypub.HTMLToText(last.Received.Content, 400), last.Received.Summary, last.Received.Title)
		if text == "" && last.Received.Attachments != "" {
			var media []remoteAttachment
			if json.Unmarshal([]byte(last.Received.Attachments), &media) == nil {
				for _, item := range media {
					if item.URL != "" {
						text = firstNonEmpty(item.Name, "📎")
						break
					}
				}
			}
		}
		// A remote photo can be inline, without a separate attachment.
		if text == "" && last.Received.Content != "" {
			if doc, err := goquery.NewDocumentFromReader(strings.NewReader(last.Received.Content)); err == nil {
				if img := doc.Find("img[src]").First(); strings.TrimSpace(img.AttrOr("src", "")) != "" {
					text = firstNonEmpty(strings.TrimSpace(img.AttrOr("alt", "")), "📎")
				}
			}
		}
		summary.LastText = clipText(text, 140)
	}
	return summary
}

// conversationsPerPage is how many conversations a messages page lists.
const conversationsPerPage = followingPageSize

// listConversations is the messages page's list: one line per
// conversation, the newest first.
func listConversations(writer http.ResponseWriter, httpRequest *http.Request, account *model.Account, data viewData) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	return conversationSummaries(writer, httpRequest, account, data, page, true)
}
func conversationSummaries(writer http.ResponseWriter, httpRequest *http.Request, account *model.Account, data viewData, page int, retry bool) error {
	items, err := loadPrivateItems(account)
	if err != nil {
		return err
	}
	conversations := groupConversations(items)
	total := int64(len(conversations))
	start := (page - 1) * conversationsPerPage
	if start > len(conversations) {
		start = len(conversations)
	}
	end := min(start+conversationsPerPage, len(conversations))
	// A summary shows the text of each conversation's newest message.
	shown := make([]privateItem, 0, end-start)
	for _, conversation := range conversations[start:end] {
		shown = append(shown, conversation.last())
	}
	// A disappearing head changes grouping and pagination. Regroup once,
	// then omit only conversations whose last message disappeared again.
	if err := fillPrivateItems(account.ID, shown); errors.Is(err, errMessageWithdrawn) {
		if retry {
			return conversationSummaries(writer, httpRequest, account, data, page, false)
		}
		kept := make([]privateConversation, 0, end-start)
		for _, conversation := range conversations[start:end] {
			if err := fillPrivateItems(account.ID, []privateItem{conversation.last()}); errors.Is(err, errMessageWithdrawn) {
				total--
				continue
			} else if err != nil {
				return err
			}
			kept = append(kept, conversation)
		}
		conversations, start, end = kept, 0, len(kept)
	} else if err != nil {
		return err
	}
	summaries := make([]conversationSummary, 0, end-start)
	for _, conversation := range conversations[start:end] {
		summaries = append(summaries, summarizeConversation(conversation, account.ID))
	}
	data["conversations"] = summaries
	data["navigation"] = countedNavigation(writer, httpRequest, "page", page, total, conversationsPerPage, "")
	return nil
}

// findConversation is a member's conversation by its key.
func findConversation(account *model.Account, key string) (*privateConversation, error) {
	if !strings.HasPrefix(key, "c-") && !strings.HasPrefix(key, "p-") {
		return nil, newHTTPError(http.StatusNotFound)
	}
	items, err := loadPrivateItems(account)
	if err != nil {
		return nil, err
	}
	for _, conversation := range groupConversations(items) {
		if conversation.Key == key {
			if err := fillPrivateItems(account.ID, conversation.Items); err != nil {
				if errors.Is(err, errMessageWithdrawn) {
					return nil, newHTTPError(http.StatusNotFound)
				}
				return nil, err
			}
			return &conversation, nil
		}
	}
	return nil, newHTTPError(http.StatusNotFound)
}

// privateConversationPage shows one conversation, oldest first, with the
// form to answer it at its end; opening it marks its messages read.
func privateConversationPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := requireFederatedMember(writer, httpRequest)
	if err != nil {
		return err
	}
	conversation, err := findConversation(account, routeParam(httpRequest, "key"))
	if err != nil {
		return err
	}
	db := solitudes.System.DB
	var receivedIDs []string
	for _, item := range conversation.Items {
		if item.Received != nil {
			receivedIDs = append(receivedIDs, item.Received.ID)
		}
	}
	reactions, err := accountReactions(db, account.ID, receivedIDs)
	if err != nil {
		return err
	}
	entries := make([]privateMessageView, 0, len(conversation.Items))
	for _, item := range conversation.Items {
		if item.Sent != nil {
			view := newSentMessageView(item.Sent)
			entries = append(entries, privateMessageView{Sent: &view})
			continue
		}
		view := newRemotePostView(*item.Received)
		view.Liked = reactions[item.Received.ID][model.ReactionLike]
		entries = append(entries, privateMessageView{View: view, Unread: item.Unread})
	}

	tr := followingTr(httpRequest)
	people := conversation.people()
	var peopleViews []messageRecipientView
	for _, mention := range people {
		peopleViews = append(peopleViews, newMessageRecipientView(mention))
	}
	// The form answers the newest message shown, named in the form, and
	// says whom the reply goes to, worked out as the reply will be. It named
	// everyone in the conversation, and a member who meant to answer one of
	// them reached another.
	answered := conversation.last()
	// Another reply may have arrived while this form was open. Never bind
	// an unsent draft to that newer message, even after a validation failure.
	answerID := answered.id()
	if _, draft := httpRequest.Context().Value(replyDraftKey{}).(replyDraft); draft {
		answerID = ""
		for _, item := range conversation.Items {
			if item.id() == formValue(httpRequest, "answer") {
				answered = item
				answerID = item.id()
				break
			}
		}
	}
	var recipients []fediverseMention
	if answerID != "" {
		// A new answer to an incoming message has no saved audience yet.
		// Only an existing outgoing message may supply a historical snapshot.
		if answered.Received != nil {
			recipients, err = privateReplyRecipients(nil, answered.Received)
			if err != nil {
				return err
			}
		} else {
			// Held messages remain readable by their author. The save
			// transaction rejects them as parents, so keep drafts read-only
			// until approval instead of silently choosing an earlier message.
			visible, err := visibleCommentAncestors(db, answered.Sent)
			if err != nil {
				return err
			}
			if visible && !answered.TargetMissing && !answered.Sent.IsSpam && !answered.Sent.HeldWhileClosed {
				recipients = sentRecipients(answered.Sent)
			}
		}
		if len(recipients) == 0 {
			answerID = ""
		}
	}
	data := viewData{"tab": "private", "federated": true, "notice": followingNotice(httpRequest), "conversation": conversation.Key,
		"entries": entries, "people": peopleViews, "people_names": mentionNames(recipients, tr.T("name_separator")),
		"context": conversation.context(account.ID), "answer": answerID, "audience": mentionAudience(recipients), "target_missing": answerID == ""}
	writer.Header().Set("Cache-Control", "private, no-store")
	return renderFollowingPage(writer, httpRequest, "site/following_conversation", tr.T("private_conversation_title", mentionNames(people, tr.T("name_separator"))), data, receivedIDs)
}

// conversationReplyTarget is a reply to one message of a conversation: it
// threads after that message and goes to its people.
func conversationReplyTarget(last privateItem) model.Comment {
	var comment model.Comment
	switch {
	case last.Received != nil:
		comment.RemotePostID = &last.Received.ID
	case last.Sent.DirectTo != "":
		// A follow-up to a message nobody answered yet: to the same people.
		comment.DirectTo, comment.ReplyTo = last.Sent.DirectTo, &last.Sent.ID
	default:
		comment.PrivateTo = last.Sent.PrivateTo
		comment.RemotePostID, comment.ReplyTo = last.Sent.RemotePostID, &last.Sent.ID
	}
	return comment
}

// replyInConversation answers the message of a conversation the page
// named (the form's "answer"), checked to be in the conversation. It
// answered whatever was newest when the form was sent: a message that
// arrived after the page was opened took the reply, and it reached someone
// the member had not seen.
func replyInConversation(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := requireFederatedMember(writer, httpRequest)
	if err != nil {
		return err
	}
	key := routeParam(httpRequest, "key")
	// Sent again, the form leads where it led the first time (see
	// formSubmission).
	submission := submissionOf(httpRequest, account.ID)
	if handled, err := submission.answerSentBefore(writer, httpRequest); handled || err != nil {
		return err
	}
	conversation, err := findConversation(account, key)
	if err != nil { // A revocation while writing must not discard the member's own draft.
		return unavailableReplyDraft(writer, httpRequest, err)
	}
	back := "/following/private/c/" + key
	var answered *privateItem
	for i := range conversation.Items {
		if conversation.Items[i].id() == formValue(httpRequest, "answer") {
			answered = &conversation.Items[i]
			break
		}
	}
	if answered == nil {
		// The page comes back with the text kept and the conversation as
		// it is now (see showDraftAgain): answered 400, a reply written on
		// a page opened before the form named its message was lost.
		return showDraftAgain(writer, httpRequest, formValue(httpRequest, "content"), "private_conversation_changed", privateConversationPage, nil, "")
	}
	content := multilineFormText(formValue(httpRequest, "content"))
	if content == "" {
		return newHTTPError(http.StatusBadRequest, "write a reply")
	}
	if utf8.RuneCountInString(content) > maxReplyRunes {
		return showDraftAgain(writer, httpRequest, content, "following_error_reply_length", privateConversationPage, nil, "")
	}
	db := solitudes.System.DB
	if err := checkOutgoingQuota(db, account, time.Now()); err != nil {
		if !errors.Is(err, errOutgoingLimit) {
			return err
		}
		return showDraftAgain(writer, httpRequest, content, errOutgoingLimit.Key, privateConversationPage, nil, "")
	}
	comment := conversationReplyTarget(*answered)
	comment.ID, comment.CreatedAt = uuid.NewString(), time.Now()
	comment.Nickname, comment.Email, comment.AccountID, comment.Account, comment.Content = account.Nickname, account.Email, &account.ID, account, content
	comment.Markdown, comment.Private, comment.IP, comment.UserAgent = true, true, requestIP(httpRequest), httpRequest.UserAgent()
	if solitudes.System.Config().Akismet != "" && !account.Role.IsAdmin() {
		comment.IsSpam = akismetSaysSpam(&akismet.Comment{Blog: publicBaseURL(), UserIP: comment.IP, UserAgent: comment.UserAgent,
			CommentType: "message", Referrer: httpRequest.Referer(), CommentAuthor: account.Nickname, CommentAuthorEmail: account.Email,
			CommentContent: content})
	}
	// Saved with its activity, or not at all, the page coming back with
	// the text (see saveAndSend).
	work := &outgoingWork{}
	// Whom it goes to is kept with it, held or not (see
	// model.Comment.PrivateTo).
	recipients, err := replyRecipients(httpRequest.Context(), &comment)
	if err != nil {
		log.Printf("conversation reply not sent: %v", err)
		return showDraftAgain(writer, httpRequest, content, errNotSentNotice, privateConversationPage, nil, "")
	}
	if audienceChanged(httpRequest, &comment) {
		return showDraftAgain(writer, httpRequest, content, "private_conversation_changed", privateConversationPage, nil, "")
	}
	if !comment.IsSpam {
		prepared, err := commentDelivery(&comment, nil, "Create")
		if err != nil {
			log.Printf("conversation reply not sent: %v", err)
			return showDraftAgain(writer, httpRequest, content, errNotSentNotice, privateConversationPage, nil, "")
		}
		work.deliver(prepared)
	}
	location := back + "#m-" + comment.ID
	if comment.IsSpam {
		location = noticePath(back, "reply_held")
	}
	if err := saveAndSend(work, func(tx *gorm.DB) error {
		if err := submission.claim(tx, location); err != nil {
			return err
		}
		if err := reserveOutgoing(tx, account, 1); err != nil {
			return err
		}
		if err := confirmReplySubmission(tx, account, &comment, answered.Sent, recipients, ""); err != nil {
			return err
		}
		return tx.Omit("Account", "Article", "RemotePost").Create(&comment).Error
	}); err != nil {
		if errors.Is(err, errSubmittedBefore) {
			if handled, err := submission.answerSentBefore(writer, httpRequest); handled || err != nil {
				return err
			}
			// A different draft collided with an already used token. Render a fresh form.
		}
		log.Printf("conversation reply not saved: %v", err)
		return showDraftAgain(writer, httpRequest, content, errNotSentNotice, privateConversationPage, nil, "")
	}
	return redirectResponse(writer, httpRequest, location, http.StatusSeeOther)
}

// Bind the rendered names to actor IDs. Rechecking just the message ID
// misses changes to the audience (for example, lifting a block).
func audienceFingerprint(ids []string) string {
	sort.Strings(ids)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(ids, "\n"))))
}
func mentionAudience(mentions []fediverseMention) string {
	ids := make([]string, 0, len(mentions))
	for _, m := range mentions {
		ids = append(ids, m.actor)
	}
	return audienceFingerprint(ids)
}
func audienceChanged(r *http.Request, c *model.Comment) bool {
	shown := formValue(r, "audience")
	if shown == "" {
		return false
	} // Clients submitting a reply without the site form.
	if !c.Private {
		return shown != "public"
	}
	return shown != audienceFingerprint(strings.Fields(c.DirectTo+" "+c.PrivateTo))
}
