package router

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

type remotePollOption struct {
	Name  string
	Votes *int64
}
type remotePoll struct {
	Options  []remotePollOption
	Multiple bool
	Closed   bool
	EndsAt   *time.Time
	Voters   *int64
	Voted    bool `json:"-"`
}

func (p remotePoll) Open() bool {
	return !p.Closed && (p.EndsAt == nil || time.Now().Before(*p.EndsAt))
}
func (p remotePoll) accepts(names []string) bool {
	if !p.Open() || len(names) == 0 || len(names) > len(p.Options) || !p.Multiple && len(names) > 1 {
		return false
	}
	for i, name := range names {
		if slices.Contains(names[:i], name) || !slices.ContainsFunc(p.Options, func(o remotePollOption) bool { return o.Name == name }) {
			return false
		}
	}
	return true
}
func (v *remotePostView) markVoted(reactions map[string]bool) {
	if v.Poll != nil {
		v.Poll.Voted = reactions["vote"]
	}
}
func decodePoll(raw string) *remotePoll {
	var p remotePoll
	if raw == "" || json.Unmarshal([]byte(raw), &p) != nil || len(p.Options) < 2 {
		return nil
	}
	return &p
}
func pollCount(value any) *int64 {
	var count int64
	data, err := json.Marshal(value)
	if value == nil || err != nil || json.Unmarshal(data, &count) != nil || count < 0 {
		return nil
	}
	return &count
}
func encodePoll(doc activitypub.Object) string {
	if doc.Type() != "Question" {
		return ""
	}
	raw, _ := updatedPoll("", doc)
	return raw
}
func updatedPoll(old string, doc activitypub.Object) (string, bool) {
	one, hasOne := doc["oneOf"]
	many, hasMany := doc["anyOf"]
	p := decodePoll(old)
	if p == nil {
		if !hasOne && !hasMany || doc.Type() != "Question" {
			return "", false
		}
		p = &remotePoll{}
	}
	if hasOne || hasMany {
		if hasOne && hasMany {
			return "", false
		}
		if hasMany {
			one = many
		}
		options, ok := one.([]any)
		if !ok || len(options) < 2 || len(options) > maxPollChoices {
			return "", false
		}
		seen := map[string]bool{}
		p.Options = nil
		p.Multiple = hasMany
		for _, v := range options {
			o := activitypub.Object{"option": v}.Embedded("option")
			name := o.String("name")
			if o.Type() != "Note" || strings.TrimSpace(name) == "" || !validLibraryText(name, 500) || seen[name] {
				return "", false
			}
			seen[name] = true
			p.Options = append(p.Options, remotePollOption{name, pollCount(o.Embedded("replies")["totalItems"])})
		}
	}
	if v, ok := doc["votersCount"]; ok {
		p.Voters = pollCount(v)
	}
	if _, ok := doc["endTime"]; ok {
		end, err := time.Parse(time.RFC3339, doc.String("endTime"))
		if err != nil {
			p.Closed = true
		} else {
			p.EndsAt = &end
		}
	}
	if closed, present := doc["closed"]; present && closed != nil && closed != false {
		p.Closed = true
	}
	data, err := json.Marshal(p)
	return string(data), err == nil && string(data) != old
}

// Choices are the literal option names. A forged form or late retry must
// not send a vote on an expired, changed or inaccessible question.
func castRemoteBallot(r *http.Request, owner *model.Account, id string) error {
	if uuid.Validate(id) != nil {
		return newHTTPError(404)
	}
	names := r.PostForm["choice"]
	if len(names) == 0 || len(names) > maxPollChoices {
		return newHTTPError(400)
	}
	db := solitudes.System.DB
	fromLink := isReaderActor(owner)
	post, err := ballotPost(db, owner, id, fromLink, false)
	if err != nil {
		return err
	}
	if poll := decodePoll(post.Poll); post.Kind != model.FollowKindFediverse || poll == nil || !poll.accepts(names) {
		return newHTTPError(409)
	}
	author, err := interactionAuthor(r.Context(), post.AuthorID)
	if err != nil {
		return err
	}
	work := &outgoingWork{}
	for _, name := range names {
		if !validLibraryText(name, 500) {
			return newHTTPError(400)
		}
		actor := actorID(owner.ID)
		to := []string{post.AuthorID}
		note := map[string]any{"id": newActivityID(owner.ID) + "/vote", "type": "Note", "attributedTo": actor, "name": name, "inReplyTo": post.ObjectID, "to": to, "published": time.Now().UTC().Format(time.RFC3339)}
		d, err := prepareDelivery(owner.ID, []string{author.Inbox}, withContext(map[string]any{"id": newActivityID(owner.ID), "type": "Create", "object": note, "to": to, "actor": actor}))
		if err != nil {
			return err
		}
		if d == nil {
			return newHTTPError(403)
		}
		d.kind, d.objectID = "Vote", post.ObjectID
		d.rows[0].Activity, d.rows[0].ObjectID, d.rows[0].ParentObjectID = "Vote", post.ObjectID, ""
		d.rows[0].NamedRecipients = []string{author.ID}
		work.deliver(d)
	}
	return saveAndSend(work, func(tx *gorm.DB) error {
		if err := reserveInteraction(tx, owner, len(names), fromLink); err != nil {
			return err
		}
		current, err := ballotPost(tx, owner, id, fromLink, true)
		if err != nil {
			return err
		}
		poll := decodePoll(current.Poll)
		if current.AuthorID != author.ID || current.Kind != "fediverse" || post.ObjectID != current.ObjectID || poll == nil || !poll.accepts(names) {
			return newHTTPError(409)
		}
		q := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.RemoteBallot{PostID: id, AccountID: owner.ID, FromLink: fromLink})
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return newHTTPError(409)
		}
		return nil
	})
}

func (r *deliveryRefusals) refuseVote(d *model.FediverseDelivery, a activitypub.Object) (bool, error) {
	db := solitudes.System.DB
	obj := a.Embedded("object")
	if len(d.NamedRecipients) != 1 || a.IsPublic() || obj.IsPublic() || obj.String("inReplyTo") != d.ObjectID || r.blocks.actor(d.NamedRecipients[0]) {
		return true, nil
	}
	var id string
	var fromLink bool
	err := db.Table("remote_ballots v").Joins("JOIN remote_posts p ON p.id=v.post_id JOIN remote_actors b ON b.id=p.author_id").Where("v.account_id=? AND p.object_id=? AND p.author_id=? AND b.inbox=? AND p.deleted_at IS NULL", d.AccountID, d.ObjectID, d.NamedRecipients[0], d.Inbox).Select("v.post_id,v.from_link").Row().Scan(&id, &fromLink)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	p, err := ballotPost(db, &model.Account{ID: d.AccountID}, id, fromLink, false)
	if isMissingLibraryPost(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	poll := decodePoll(p.Poll)
	return poll == nil || !poll.accepts([]string{obj.String("name")}), nil
}
