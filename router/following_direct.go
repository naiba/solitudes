package router

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/akismet"
)

// A member may write a private message to fediverse accounts, not only
// answer one: that is how people of other servers are reached. Several
// recipients either share one conversation (each sees the others, and
// answers go to all, as in Mastodon) or get the message each on their own.

// maxMessageRecipients bounds the recipients of one message.
const maxMessageRecipients = 10

// Ways to send to several recipients.
const (
	messageTogether = "together"
	messageSeparate = "separate"
)

var (
	errMessageNotFound   = &followError{"private_error_not_found"}
	errMessageLocal      = &followError{"private_error_local"}
	errMessageNotAccount = &followError{"private_error_not_account"}
)

// messageRecipientTokens splits what was typed into recipients: handles or
// account addresses, separated by spaces or commas. Each counts once.
func messageRecipientTokens(input string) []string {
	var fields []string
	// Actor paths are opaque. Only handles use punctuation as separators.
	words := strings.Fields(input)
	for i, token := range words {
		// In free text a comma before whitespace separates two addresses.
		// Selected actors arrive as individual fields and bypass tokenization.
		if i+1 < len(words) {
			token = strings.TrimSuffix(token, ",")
		}
		if strings.Contains(token, "://") {
			fields = append(fields, token)
			continue
		}
		fields = append(fields, strings.FieldsFunc(token, func(r rune) bool { return strings.ContainsRune(",;，；、", r) })...)
	}
	seen := map[string]bool{}
	var tokens []string
	for _, field := range fields {
		key := strings.ToLower(strings.TrimPrefix(field, "@"))
		if strings.Contains(field, "://") {
			key = field
		}
		if field == "" || seen[key] {
			continue
		}
		seen[key] = true
		tokens = append(tokens, field)
	}
	return tokens
}

// sendPrivateMessage writes a new private message to one or several
// accounts. Actor IDs can use the cache. Handles are always
// looked up the way a follow is. A failure shows the form again with what
// was written and which recipient failed, so nothing is lost.
func sendPrivateMessage(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := requireFederatedMember(writer, httpRequest)
	if err != nil {
		return err
	}
	// Sent again (a double click, a reload), the form leads where it led
	// the first time, nothing sent twice (see formSubmission).
	submission := submissionOf(httpRequest, account.ID)
	if handled, err := submission.answerSentBefore(writer, httpRequest); handled || err != nil {
		return err
	}
	input := strings.TrimSpace(formValue(httpRequest, "recipients"))
	content := multilineFormText(formValue(httpRequest, "content"))
	mode := formValue(httpRequest, "mode")
	if mode != messageSeparate {
		mode = messageTogether
	}
	tokens := append(messageRecipientTokens(input), httpRequest.PostForm["recipient"]...)
	input = strings.Join(tokens, " ")
	again := func(notice, failed string) error {
		return renderPrivatePage(writer, httpRequest, account, viewData{"notice": notice, "compose_open": true,
			"compose_recipients": composeRecipients(tokens), "compose_text": input, "compose_content": content, "compose_mode": mode, "compose_failed": failed})
	}
	if len(tokens) == 0 || content == "" || utf8.RuneCountInString(content) > maxReplyRunes {
		return again("private_error_invalid", "")
	}
	if len(tokens) > maxMessageRecipients {
		return again("private_error_too_many", "")
	}
	db := solitudes.System.DB
	// Handles and actor URIs can resolve to the same person. Check one
	// slot now and reserve the actual number of copies after resolution.
	if err := checkOutgoingQuotaFor(db, account, time.Now(), 1); err != nil {
		// See replyToFollowedPost: a count that failed is no limit.
		if !errors.Is(err, errOutgoingLimit) {
			return err
		}
		return again(errOutgoingLimit.Key, "")
	}
	var recipients []*model.RemoteActor
	seen := map[string]bool{}
	for _, token := range tokens {
		recipient, err := messageRecipientFor(httpRequest.Context(), account, token)
		if err != nil {
			key, ok := noticeFor(err)
			if !ok {
				key = "following_error_unavailable"
			}
			return again(key, token)
		}
		if !seen[recipient.ID] {
			seen[recipient.ID] = true
			recipients = append(recipients, recipient)
		}
	}
	groups := [][]*model.RemoteActor{recipients}
	if mode == messageSeparate {
		groups = nil
		for _, recipient := range recipients {
			groups = append(groups, []*model.RemoteActor{recipient})
		}
	}
	// Never submit a draft to the spam service if the resolved copies
	// already exceed the quota. The transaction still reserves them together.
	if len(groups) > 1 {
		if err := checkOutgoingQuotaFor(db, account, time.Now(), len(groups)); err != nil {
			if errors.Is(err, errOutgoingLimit) {
				return again(errOutgoingLimit.Key, "")
			}
			return err
		}
	}
	spam := false
	if solitudes.System.Config().Akismet != "" && !account.Role.IsAdmin() {
		spam = akismetSaysSpam(&akismet.Comment{Blog: publicBaseURL(), UserIP: requestIP(httpRequest), UserAgent: httpRequest.UserAgent(),
			CommentType: "message", Referrer: httpRequest.Referer(), CommentAuthor: account.Nickname, CommentAuthorEmail: account.Email,
			CommentContent: content})
	}
	// Every copy is saved with its activity in one transaction, or none
	// (see saveAndSend): the form comes back with the text.
	comments := make([]model.Comment, 0, len(groups))
	work := &outgoingWork{}
	for _, group := range groups {
		ids := make([]string, 0, len(group))
		for _, recipient := range group {
			ids = append(ids, recipient.ID)
		}
		comment := model.Comment{ID: uuid.NewString(), CreatedAt: time.Now(), Nickname: account.Nickname, Email: account.Email, AccountID: &account.ID, Account: account, Content: content,
			Markdown: true, Private: true, DirectTo: strings.Join(ids, " "), IP: requestIP(httpRequest), UserAgent: httpRequest.UserAgent(), IsSpam: spam}
		if !spam {
			prepared, err := commentDelivery(&comment, nil, "Create")
			if err != nil {
				log.Printf("private message not sent: %v", err)
				return again(errNotSentNotice, "")
			}
			work.deliver(prepared)
		}
		comments = append(comments, comment)
	}
	// One message opens its conversation; several separate ones stay in
	// the list, where each is a conversation of its own.
	location := noticePath("/following/private", "message_sent")
	switch {
	case spam:
		location = noticePath("/following/private", "message_held")
	case len(groups) == 1:
		location = noticePath("/following/private/c/c-"+comments[0].ID, "message_sent")
	}
	if err := saveAndSend(work, func(tx *gorm.DB) error {
		if err := submission.claim(tx, location); err != nil {
			return err
		}
		if err := reserveOutgoing(tx, account, len(groups)); err != nil {
			return err
		}
		if err := confirmPrivateRecipients(tx, account.ID, recipients); err != nil {
			return err
		}
		for i := range comments {
			if err := tx.Omit("Account", "Article", "RemotePost").Create(&comments[i]).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if errors.Is(err, errSubmittedBefore) {
			if handled, err := submission.answerSentBefore(writer, httpRequest); handled || err != nil {
				return err
			}
			// A different draft collided with an already used token. Render a fresh form.
		}
		if errors.Is(err, errOutgoingLimit) {
			return again(errOutgoingLimit.Key, "")
		}
		log.Printf("private message not saved: %v", err)
		return again(errNotSentNotice, "")
	}
	return redirectResponse(writer, httpRequest, location, http.StatusSeeOther)
}

// messageRecipientFor finds an account to write to: one this site already
// knows by its stable actor URI (picked from the suggestions) without
// asking any server, else by looking it up, within the member's lookups.
func messageRecipientFor(ctx context.Context, account *model.Account, token string) (*model.RemoteActor, error) {
	if known := knownRemoteActor(token); known != nil {
		if personalBlock(account, known.ID) {
			return nil, errFollowBlocked
		}
		if blocked, err := lookupBlockedActor(known.ID); err != nil {
			return nil, err
		} else if blocked {
			return nil, errFollowBlocked
		}
		return known, nil
	}
	if !allowFollowLookup(account.ID, time.Now()) {
		return nil, errOutgoingLimit
	}
	actor, err := messageRecipient(ctx, token)
	if actor != nil && personalBlock(account, actor.ID) {
		return nil, errFollowBlocked
	}
	return actor, err
}

// knownRemoteActor accepts only an exact actor URI. Handles can move.
func knownRemoteActor(token string) *model.RemoteActor {
	db := solitudes.System.DB
	var actor model.RemoteActor
	if strings.Contains(token, "://") {
		if db.Take(&actor, "id = ?", token).Error == nil && trustedInboxes(&actor) {
			return &actor
		}
		return nil
	}
	// Handles can move. Only a selected actor URI pins an identity.
	return nil
}

// messageRecipient looks up the fediverse account a member wants to write to.
func messageRecipient(parent context.Context, input string) (*model.RemoteActor, error) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	candidate, err := resolveFollowTarget(ctx, input)
	switch {
	case errors.Is(err, errFollowNotFound):
		return nil, errMessageNotFound
	case errors.Is(err, errFollowLocal):
		return nil, errMessageLocal
	case err != nil:
		return nil, err
	case candidate.Kind != model.FollowKindFediverse:
		// A site or a feed: there is nobody to write to.
		return nil, errMessageNotAccount
	}
	if blocked, err := lookupBlockedActor(candidate.Target); err != nil {
		return nil, err
	} else if blocked {
		return nil, errFollowBlocked
	}
	return remoteActor(ctx, candidate.Target, false)
}

// directMessageObject describes a member's new private message as a Note
// addressed to its recipients only, who are mentioned at its start: that
// is what makes Mastodon show it as a direct message, to all of them.
func directMessageObject(comment *model.Comment) (map[string]any, error) {
	recipients, err := unblockedActors(comment.DirectRecipients())
	if err != nil {
		return nil, err
	}
	mentions := make([]fediverseMention, 0, len(recipients))
	for _, recipient := range recipients {
		mentions = append(mentions, knownMention(recipient, "", "", ""))
	}
	content, tags := withMentions(fediverseCommentContent(comment), mentions)
	object := map[string]any{
		"id":           publishedCommentID(comment, nil),
		"type":         "Note",
		"attributedTo": actorID(comment.Account.ID),
		"published":    comment.CreatedAt.UTC().Format(time.RFC3339),
		"to":           recipients,
		"cc":           []string{},
		"content":      content,
	}
	if tags != nil {
		object["tag"] = tags
	}
	// A follow-up in a conversation threads after what it follows.
	if comment.ReplyTo != nil {
		// See parentComment: a follow-up is not sent unthreaded.
		parent, err := parentComment(solitudes.System.DB.Select("id, remote_id,federation_generation"), *comment.ReplyTo)
		if err != nil {
			return nil, err
		}
		if parent != nil {
			object["inReplyTo"] = firstNonEmpty(derefOrEmpty(parent.RemoteID), publishedCommentID(parent, nil))
		}
	}
	if comment.Markdown {
		object["source"] = map[string]any{"content": comment.Content, "mediaType": "text/markdown"}
	}
	addEmojiTags(object)
	return object, nil
}

// messageRecipientView is a recipient as a page shows it.
type messageRecipientView struct {
	Name, Handle, URL string
}

func newMessageRecipientView(mention fediverseMention) messageRecipientView {
	return messageRecipientView{Name: mention.name, Handle: mention.handle, URL: externalLink(mention.page)}
}

// sentMessageView is a private message a member sent, as its conversation
// shows it: a new message, or a private reply. Whom it went to is the
// conversation's people, named above it.
type sentMessageView struct {
	ID         string
	HTML       template.HTML
	CreatedAt  time.Time
	AvatarSeed string
	AuthorName string
	AuthorURL  string
	Held       bool
}

func newSentMessageView(comment *model.Comment) sentMessageView {
	view := sentMessageView{ID: comment.ID, HTML: displayedComment(comment.Content, comment.Markdown, comment.Source, comment.RemoteEmojis), CreatedAt: comment.CreatedAt,
		AvatarSeed: derefOrEmpty(comment.AccountID), AuthorName: comment.PublicName(), Held: comment.IsSpam}
	if comment.Account != nil {
		view.AuthorURL = profilePath(comment.Account)
	}
	return view
}

// sentPrivateCondition selects the private messages a member sent: new
// ones and private replies.
const sentPrivateCondition = "c.account_id = ? AND c.private AND (c.direct_to <> '' OR c.remote_post_id IS NOT NULL)"

// directMessageRecipient is one person a new private message was sent to:
// the account's address, and how it is named (its handle when known).
type directMessageRecipient struct {
	Address, Name string
}

// directMessageRecipientsOf lists whom a new private message was sent
// to, for administrators, each with its own address: linked as one, a
// message to several people linked their addresses run together, which
// led nowhere.
func directMessageRecipientsOf(comment *model.Comment) []directMessageRecipient {
	var recipients []directMessageRecipient
	for _, recipient := range comment.DirectRecipients() {
		mention := knownMention(recipient, "", "", "")
		recipients = append(recipients, directMessageRecipient{Address: recipient, Name: firstNonEmpty(mention.handle, recipient)})
	}
	return recipients
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// composeRecipient is a recipient the form holds: what is sent, and how it
// is shown (a known account by its handle and name).
type composeRecipient struct {
	Value  string `json:"value"`
	Label  string `json:"label"`
	Name   string `json:"name,omitempty"`
	Avatar string `json:"avatar,omitempty"`
}

func newComposeRecipient(actor *model.RemoteActor) composeRecipient {
	avatar := proxiedImageURL(actor.Icon)
	if avatar == "" {
		// Never send a contact identifier to an external avatar service.
		avatar = "/logo.png"
	}
	return composeRecipient{Value: actor.ID, Label: firstNonEmpty(remoteHandle(actor), actor.ID), Name: remoteDisplayName(actor), Avatar: avatar}
}

// composeRecipients shows what was typed: known accounts as themselves,
// anything else as typed.
func composeRecipients(tokens []string) []composeRecipient {
	recipients := make([]composeRecipient, 0, len(tokens))
	for _, token := range tokens {
		if actor := knownRemoteActor(token); actor != nil {
			recipient := newComposeRecipient(actor)
			// Kept as typed, so a later lookup reads the same text.
			recipient.Value = token
			recipients = append(recipients, recipient)
			continue
		}
		recipients = append(recipients, composeRecipient{Value: token, Label: token})
	}
	return recipients
}

// composeRecipientsJSON is the form's recipients for its script.
func composeRecipientsJSON(recipients []composeRecipient) string {
	if len(recipients) == 0 {
		return "[]"
	}
	encoded, err := json.Marshal(recipients)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

// likeEscaper makes typed text literal in a LIKE pattern.
var likeEscaper = strings.NewReplacer(likeEscape, likeEscape+likeEscape, "%", likeEscape+"%", "_", likeEscape+"_")

// likeEscape is the escape character of LIKE patterns.
const likeEscape = string(rune(92))

// maxRecipientSuggestions bounds the suggestions of one search.
const maxRecipientSuggestions = 8

// messageRecipientSuggestions answers the recipient field as it is typed:
// fediverse accounts this site knows, those closest to the member first
// (followed, following them, writing to them), then by name.
func messageRecipientSuggestions(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := requireFederatedMember(writer, httpRequest)
	if err != nil {
		return err
	}
	query := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(queryValue(httpRequest, "q")), "@"))
	suggestions := []composeRecipient{}
	if query == "" || utf8.RuneCountInString(query) > 200 {
		return writeJSON(writer, http.StatusOK, suggestions)
	}
	user, host, _ := strings.Cut(query, "@")
	like := func(text string) string {
		return likeEscaper.Replace(strings.ToLower(text))
	}
	db := solitudes.System.DB
	search := db.Model(&model.RemoteActor{}).Where("inbox <> ''")
	if host != "" {
		search = search.Where("lower(preferred_username) LIKE ? AND lower(split_part(id, '/', 3)) LIKE ?", like(user)+"%", like(host)+"%")
	} else {
		search = search.Where("lower(preferred_username) LIKE ? OR lower(name) LIKE ? OR lower(split_part(id, '/', 3)) LIKE ?",
			like(user)+"%", "%"+like(user)+"%", like(user)+"%")
	}
	var actors []model.RemoteActor
	// The closest first, then by name, in one ordering clause: a second
	// Order call for the name replaced it, and the ranking was ignored.
	// Those who wrote to the member are one set, looked up once: checked
	// for each candidate, every candidate's posts were read again, over
	// 25 ms for a few hundred known accounts. A message held for the
	// member does not count: its sender went to the top of the list.
	//
	// An exact match comes before all: ranked by closeness, typing a full
	// address showed another account first whose address began the same
	// way ("kai" before "kaiser" was not guaranteed).
	closeness := clause.OrderBy{Expression: clause.Expr{SQL: `CASE WHEN lower(preferred_username) = ? AND (? = '' OR lower(split_part(id, '/', 3)) = ?) THEN 0 ELSE 1 END, CASE
		WHEN EXISTS (SELECT 1 FROM followed_sources f WHERE f.account_id = ? AND f.kind='fediverse' AND f.target = remote_actors.id) THEN 0
		WHEN EXISTS (SELECT 1 FROM fediverse_followers r WHERE r.account_id = ? AND NOT r.pending AND r.actor_id = remote_actors.id) THEN 1
		WHEN remote_actors.id IN (SELECT p.author_id FROM remote_post_recipients x JOIN remote_posts p ON p.id = x.post_id WHERE x.account_id = ? AND NOT x.held_as_spam) THEN 2
		ELSE 3 END, lower(name), id`, Vars: []any{strings.ToLower(user), strings.ToLower(host), strings.ToLower(host), account.ID, account.ID, account.ID}}}
	if err := search.Clauses(closeness).Limit(maxRecipientSuggestions * 2).Find(&actors).Error; err != nil {
		return err
	}
	for i := range actors {
		if len(suggestions) >= maxRecipientSuggestions {
			break
		}
		if actors[i].PreferredUsername == "" || personalBlock(account, actors[i].ID) {
			continue
		}
		blocked, err := lookupBlockedActor(actors[i].ID)
		if err != nil {
			return err
		}
		if blocked {
			continue
		}
		suggestions = append(suggestions, newComposeRecipient(&actors[i]))
	}
	writer.Header().Set("Cache-Control", "private, no-store")
	return writeJSON(writer, http.StatusOK, suggestions)
}

// Freeze the same actor and inbox pairs as a new message, including
// held replies which do not have a delivery yet. No network I/O under lock.
func replyRecipients(ctx context.Context, comment *model.Comment) ([]*model.RemoteActor, error) {
	if err := fixPrivateReplyRecipients(comment); err != nil || !comment.Private {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var recipients []*model.RemoteActor
	for _, id := range strings.Fields(comment.DirectTo + " " + comment.PrivateTo) {
		actor, err := cachedRemoteActor(id)
		if err == nil && actor == nil {
			actor, err = remoteActor(ctx, id, false)
		}
		if err != nil {
			return nil, err
		}
		recipients = append(recipients, actor)
	}
	return recipients, nil
}

// Hold off block insertion and actor deletion until both the audience and
// its queue rows exist. Cleanup can then see every send that preceded it.
func lockRecipientBlocks(tx *gorm.DB) (*fediverseBlockList, error) {
	if err := tx.Exec("LOCK TABLE fediverse_blocks IN SHARE MODE").Error; err != nil {
		return nil, err
	}
	return readFediverseBlocks(tx)
}

// Resolution and spam checks can outlast a personal block. Serialize
// both new conversations and replies with changes to the sender's list.
func confirmPrivateRecipients(tx *gorm.DB, accountID string, recipients []*model.RemoteActor) error {
	var owner model.Account
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("blocked_actors").Take(&owner, "id=?", accountID).Error; err != nil {
		return err
	}
	for _, actor := range recipients {
		if personalBlock(&owner, actor.ID) {
			return errChangedMeanwhile
		}
	}
	return confirmMessageRecipients(tx, recipients)
}

func confirmMessageRecipients(tx *gorm.DB, recipients []*model.RemoteActor) error {
	blocks, err := lockRecipientBlocks(tx)
	if err != nil {
		return err
	}
	expected := map[string]string{}
	ids := make([]string, 0, len(recipients))
	for _, a := range recipients {
		if blocks.actor(a.ID) || blocks.url(a.Inbox) {
			return errChangedMeanwhile
		}
		ids = append(ids, a.ID)
		expected[a.ID] = a.Inbox
	}
	var current []model.RemoteActor
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id,inbox").Where("id IN ?", ids).Order("id").Find(&current).Error; err != nil {
		return err
	}
	if len(current) != len(expected) {
		return errChangedMeanwhile
	}
	for _, a := range current {
		if a.Inbox != expected[a.ID] {
			return errChangedMeanwhile
		}
	}
	return nil
}
