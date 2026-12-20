package router

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A new tally is an ActivityPub revision, but must not move the article in
// the blog's list of recent edits or invalidate an author's open editor.
func articleActivityTime(a *model.Article) time.Time {
	if p := a.TopicPoll; p != nil && p.LastVote.After(a.UpdatedAt) {
		return p.LastVote
	}
	return a.UpdatedAt
}

type topicPollView struct {
	SignedIn, Voted, Open bool
}

func (q *TemplateQueries) TopicPoll(a model.Article) (topicPollView, error) {
	v := topicPollView{SignedIn: q.account != nil, Open: a.TopicPoll.Open()}
	if v.SignedIn && v.Open {
		var n int64
		if err := q.db.Model(&model.TopicVote{}).Where("article_id=? AND voter=?", a.ID, "local:"+q.account.ID).Count(&n).Error; err != nil {
			return v, err
		}
		v.Voted = n > 0
	}
	return v, nil
}

type topicBallot struct {
	id               string
	generation       int
	choices          []string
	accountID        string
	sender, objectID string
}

func voteOnTopic(w http.ResponseWriter, r *http.Request) error {
	id := formValue(r, "id")
	generation, err := strconv.Atoi(formValue(r, "generation"))
	if uuid.Validate(id) != nil || err != nil || generation < 0 {
		return newHTTPError(400)
	}
	b := topicBallot{id: id, generation: generation, choices: r.PostForm["choice"], accountID: currentAccount(w, r).ID}
	a, err := b.submit()
	if err != nil {
		return err
	}
	return redirectResponse(w, r, topicVoteLocation(r, a), http.StatusSeeOther)
}

// Both kinds of Question accept only a private reply to the author.
// Check the envelope as well as the Note, including blind recipients.
// Delivering a public or misdirected Create to a personal inbox is not consent.
func ballotOwner(activity, note activitypub.Object, sender *model.RemoteActor, recipient *model.Account) (string, bool) {
	if note.Type() != "Note" || activitypub.ID(note["attributedTo"]) != sender.ID || !sameHost(note.String("id"), sender.ID) || validateFetchURL(note.String("id")) != nil || note.IsPublic() || activity.IsPublic() {
		return "", false
	}
	to := localAddresses(note)
	if len(to) != 1 || !strings.HasPrefix(to[0], actorID("")) {
		return "", false
	}
	owner := strings.TrimPrefix(to[0], actorID(""))
	if uuid.Validate(owner) != nil || recipient != nil && recipient.ID != owner || slices.ContainsFunc(localAddresses(activity), func(id string) bool { return id != to[0] }) {
		return "", false
	}
	return owner, true
}

func receiveTopicVote(activity, note activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	target := activitypub.ID(note["inReplyTo"])
	id, generation, ok := splitObjectGeneration(strings.TrimPrefix(target, articleObjectID("")))
	if !ok || uuid.Validate(id) != nil || target != withFederationGeneration(articleObjectID(id), generation) {
		return nil
	}
	owner, ok := ballotOwner(activity, note, sender, recipient)
	if !ok {
		return nil
	}
	b := topicBallot{id: id, generation: generation, accountID: owner, choices: []string{note.String("name")}, sender: sender.ID, objectID: note.String("id")}
	_, err := b.submit()
	// A stale, invalid or misdirected ballot never becomes a comment or DM.
	var invalid *httpError
	if errors.As(err, &invalid) && invalid.Code < 500 {
		return nil
	}
	return err
}

// A Delete may arrive before its private Create. Check the same object
// tombstones and actor blocks as other inbox messages, inside the vote
// transaction. Once counted, this Note cannot be replayed as a new post.
func acceptBallotNote(tx *gorm.DB, sender, objectID string) (bool, error) {
	blocks, err := lockRecipientBlocks(tx)
	if err != nil || blocks.actor(sender) {
		return false, err
	}
	blocked, err := remoteCreateBlocked(tx, sender, objectID, true)
	return !blocked, err
}

func (b topicBallot) submit() (*model.Article, error) {
	var a model.Article
	work := &outgoingWork{}
	err := saveAndSend(work, func(tx *gorm.DB) error {
		if b.sender != "" {
			if allowed, err := acceptBallotNote(tx, b.sender, b.objectID); err != nil || !allowed {
				return err
			}
		}
		// Lock the authenticated account before the publication, in the same
		// order as moderation. A form opened before withdrawal cannot vote
		// after republication, even when the slug and choices are unchanged.
		var account model.Account
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Take(&account, "id=? AND disabled_at IS NULL", b.accountID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(403)
			}
			return err
		}
		if err := tx.Clauses(lockForUpdate).Preload("Author").Take(&a, "id=? AND federation_generation=?", b.id, b.generation).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(404)
			}
			return err
		}
		p := a.TopicPoll
		if !federatesAsArticle(&a) || !a.IsTopic() || p == nil {
			return newHTTPError(404)
		}
		federated := isFederated(&a.Author) && a.Author.FederationPausedAt == nil
		voter := "local:" + account.ID
		var object *string
		if b.sender != "" {
			if !federated || a.Author.ID != account.ID || personalBlock(&account, b.sender) {
				return newHTTPError(403)
			}
			voter, object = b.sender, &b.objectID
		} else if account.EmailVerifiedAt == nil {
			return newHTTPError(403)
		}
		if !p.Open() {
			return nil
		}
		if len(b.choices) == 0 || len(b.choices) > len(p.Choices) || !p.Multiple && len(b.choices) > 1 {
			return newHTTPError(400)
		}
		var previous int64
		if err := tx.Model(&model.TopicVote{}).Where("article_id=? AND voter=?", a.ID, voter).Count(&previous).Error; err != nil {
			return err
		}
		// Members submit one complete ballot. Mastodon sends a separate Note
		// for each selected choice, possibly concurrently or more than once.
		if previous > 0 && (object == nil || !p.Multiple) {
			return nil
		}
		var votes []model.TopicVote
		for _, name := range b.choices {
			index := slices.Index(p.Choices, name)
			if index < 0 || slices.ContainsFunc(votes, func(v model.TopicVote) bool { return v.Choice == index }) {
				return newHTTPError(400)
			}
			votes = append(votes, model.TopicVote{ArticleID: a.ID, Voter: voter, Choice: index, ObjectID: object})
		}
		q := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&votes)
		if q.Error != nil || q.RowsAffected == 0 {
			return q.Error
		}
		if object != nil {
			if err := revokeRemoteCreate(tx, b.sender, b.objectID); err != nil {
				return err
			}
		}
		for _, v := range votes {
			p.Counts[v.Choice]++
		}
		if previous == 0 {
			p.Voters++
		}
		p.LastVote = time.Now().UTC()
		if err := tx.Model(&a).Select("TopicPoll").UpdateColumns(&a).Error; err != nil {
			return err
		}
		if !federated {
			return nil
		}
		return queueTopicTally(tx, work, &a)
	})
	return &a, err
}

// Reuse confirmed mentions. Voting must never rediscover an actor, perform
// network I/O, or wait for a second DB connection while holding the poll.
func queueTopicTally(tx *gorm.DB, work *outgoingWork, a *model.Article) error {
	return queueTopicUpdate(tx, work, a, true)
}

func queueTopicUpdate(tx *gorm.DB, work *outgoingWork, a *model.Article, tally bool) error {
	owner := a.Author.ID
	inboxes, err := readFollowerInboxes(tx, owner, false)
	quoted := quotedRecipient(a)
	if err != nil || len(inboxes) == 0 && len(a.FederationMentions) == 0 && quoted == "" {
		return err
	}
	blocks, err := readFediverseBlocks(tx)
	if err != nil {
		return err
	}
	filterArticleMentions(a, blocks)
	named := map[string]string{}
	if len(a.FederationMentions) > 0 || quoted != "" {
		var ids []string
		if quoted != "" {
			ids = append(ids, quoted)
		}
		for _, id := range a.FederationMentions {
			ids = append(ids, id)
		}
		var actors []model.RemoteActor
		if err := tx.Find(&actors, "id IN ?", ids).Error; err != nil {
			return err
		}
		for i := range actors {
			actor := &actors[i]
			if trustedInboxes(actor) && !blocks.url(actor.Inbox) && !personalBlock(&a.Author, actor.ID) {
				named[actor.ID] = actor.Inbox
				inboxes = append(inboxes, actor.Inbox)
			}
		}
	}
	obj := deliveryArticleObject(a, "Update")
	activity := withQuoteContext(map[string]any{"id": newActivityID(owner), "actor": actorID(owner), "type": "Update", "object": obj, "to": obj["to"], "cc": obj["cc"]})
	pending := pendingDelivery{accountID: owner, inboxes: inboxes, namedInboxes: named, activity: activity}
	d, err := pending.prepareWithBlocks(blocks.blockedHostsAmong)
	if err != nil {
		return err
	}
	if d != nil {
		d.pollTally = tally
		work.deliver(d)
	}
	return nil
}

// Refresh each queued tally in place. Preserve the destination's retry
// budget and failure state. The updated_at check in deliverActivity keeps
// an older in-flight POST from deleting the newer total on completion.
func (p *preparedDelivery) storePollTally(tx *gorm.DB, rows []model.FediverseDelivery) error {
	if len(rows) == 0 {
		return nil
	}
	var waiting []model.FediverseDelivery
	if err := tx.Select("id,inbox").Clauses(lockForUpdate).Order("created_at DESC,id DESC").Find(&waiting, "account_id=? AND object_id=? AND activity='Update Question'", p.accountID, p.objectID).Error; err != nil {
		return err
	}
	existing := map[string]string{}
	for _, row := range waiting {
		if existing[row.Inbox] == "" {
			existing[row.Inbox] = row.ID
		}
	}
	var add []model.FediverseDelivery
	for _, row := range rows {
		if id := existing[row.Inbox]; id != "" {
			if err := tx.Model(&model.FediverseDelivery{}).Where("id=?", id).Updates(map[string]any{"payload": row.Payload, "named_recipients": row.NamedRecipients}).Error; err != nil {
				return err
			}
		} else {
			add = append(add, row)
		}
	}
	if len(add) > 0 {
		if err := tx.CreateInBatches(&add, 500).Error; err != nil {
			return err
		}
	}
	// A failed Create can be retried manually even after the tally was
	// delivered. Refresh it from the same inbox's Update before it goes away.
	return refreshFailedCreates(tx.Where("account_id=? AND object_id=?", p.accountID, p.objectID))
}
