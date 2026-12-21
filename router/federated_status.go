package router

import (
	"errors"
	"html"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/content"
)

func statusObjectID(id string) string { return publicBaseURL() + "/ap/statuses/" + id }

func newStatus(r *http.Request, owner *model.Account) (*model.FederatedStatus, error) {
	p := &model.FederatedStatus{ID: uuid.NewString(), AccountID: owner.ID, Audience: formValue(r, "audience"), Body: strings.TrimSpace(formValue(r, "body")), Warning: strings.TrimSpace(formValue(r, "cw")), CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	p.UpdatedAt = p.CreatedAt
	if p.Body == "" || !utf8.ValidString(p.Body) || strings.ContainsRune(p.Body, 0) || utf8.RuneCountInString(p.Body) > 5000 || !validLibraryText(p.Warning, 300) {
		return nil, newHTTPError(400)
	}
	// Public quotes use the blog publisher. Restricted posts have no local
	// reader grants, so never copy access-controlled Markdown into delivery.
	if strings.Contains(p.Body, "access:") && p.Audience != model.AudiencePublic {
		filtered, err := content.Filter(p.Body, nil, nil)
		if err != nil || filtered != p.Body {
			return nil, newHTTPError(400, "access blocks require blog publication")
		}
	}
	if err := content.ValidateSpoilers(p.Body); err != nil {
		return nil, newHTTPError(400, err.Error())
	}
	p.Markdown = formValue(r, "format") == "markdown" || content.WithoutSpoilers(p.Body) != p.Body
	if p.Markdown && !editorContentAllowed("", p.Body) {
		return nil, newHTTPError(400, "unsafe status Markdown")
	}
	publicQuote := p.Audience == model.AudiencePublic && formValue(r, "quote") != "" && p.Warning == ""
	if !publicQuote && p.Audience != model.AudienceFollowers && p.Audience != model.AudienceUnlisted {
		return nil, newHTTPError(400)
	}
	// Only administrators can publish artwork into the instance catalog.
	if r.PostForm.Has("emoji") || r.PostForm.Has("icon") {
		return nil, newHTTPError(400)
	}
	if choices := strings.TrimSpace(formValue(r, "choices")); choices != "" {
		poll, err := newPoll(choices, formValue(r, "poll_duration"), formValue(r, "poll_unit"), formValue(r, "multiple") == "1", p.CreatedAt)
		if err != nil {
			return nil, err
		}
		p.Poll = *poll
	}
	if q := formValue(r, "quote"); q != "" {
		if uuid.Validate(q) != nil || p.HasChoices() {
			return nil, newHTTPError(400)
		}
		target, err := checkQuote(solitudes.System.DB, owner, q, nil)
		if err != nil {
			return nil, err
		}
		p.QuotePublished = true
		p.Quote, p.QuoteAuthor = target.ObjectID, target.AuthorID
	}
	return p, nil
}

// ActivityStreams sets no option count. Bound both local and received
// Questions so a multi-select ballot cannot fan out without a limit.
const maxPollChoices = 32

// Mastodon compares elapsed seconds with ActiveSupport's 1.month (one
// twelfth of a Gregorian year). A calendar month can be shorter or longer.
const maxPollDuration = 2629746 * time.Second

func pollDuration(value, unit string) (time.Duration, error) {
	var step time.Duration
	switch unit {
	case "unlimited":
		return 0, nil
	case "month":
		return maxPollDuration, nil
	case "minutes":
		step = time.Minute
	case "hours":
		step = time.Hour
	case "days":
		step = 24 * time.Hour
	default:
		return 0, newHTTPError(400, "invalid poll duration unit")
	}
	// Reject overflow before multiplying. Only the explicit unlimited
	// setting may produce a poll without an end time.
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > int(maxPollDuration/step) || time.Duration(n)*step < 5*time.Minute {
		return 0, newHTTPError(400, "choose a duration from 5 minutes to 1 month or no deadline")
	}
	return time.Duration(n) * step, nil
}

func validPollChoice(choice string) bool {
	if choice == "" || !utf8.ValidString(choice) || strings.ContainsAny(choice, "\r\n\x00") {
		return false
	}
	// Keep the original option text as the ballot identifier. A composed
	// emoji or accented letter counts as one grapheme, even across runes.
	clusters := graphemes.FromString(choice)
	for count := 0; clusters.Next(); count++ {
		if count >= 50 {
			return false
		}
	}
	return true
}

func newPoll(options, duration, unit string, multiple bool, start time.Time) (*model.Poll, error) {
	const invalidPoll = "use 2–32 distinct options of up to 50 characters each"
	length, err := pollDuration(duration, unit)
	if err != nil {
		return nil, err
	}
	p := &model.Poll{Multiple: multiple}
	if length > 0 {
		end := start.Add(length)
		p.EndsAt = &end
	}
	for v := range strings.SplitSeq(options, "\n") {
		v = strings.TrimSpace(v)
		if !validPollChoice(v) || slices.Contains(p.Choices, v) || len(p.Choices) >= maxPollChoices {
			return nil, newHTTPError(400, invalidPoll)
		}
		p.Choices = append(p.Choices, v)
		p.Counts = append(p.Counts, 0)
	}
	if !p.HasChoices() {
		return nil, newHTTPError(400, invalidPoll)
	}
	return p, nil
}

func addPollToObject(obj map[string]any, p *model.Poll) {
	if !p.HasChoices() {
		return
	}
	var options []any
	mode := "oneOf"
	if p.Multiple {
		mode = "anyOf"
	}
	for i, name := range p.Choices {
		options = append(options, map[string]any{"type": "Note", "name": name, "replies": map[string]any{"type": "Collection", "totalItems": p.Counts[i]}})
	}
	obj["type"], obj[mode], obj["votersCount"] = "Question", options, p.Voters
	if p.EndsAt != nil {
		// Dropping fractional seconds here shortens the interval from published.
		obj["endTime"] = p.EndsAt.UTC().Format(time.RFC3339Nano)
		if !p.Open() {
			obj["closed"] = obj["endTime"]
		}
	}
}

func quotable(target *model.RemotePost) bool {
	return target.Kind == model.FollowKindFediverse && (target.Visibility == model.AudiencePublic || target.Visibility == model.AudienceUnlisted) && target.DeletedAt == nil && sameHost(target.AuthorID, target.ObjectID) && validateFetchURL(target.ObjectID) == nil
}

func fepQuoteIRI(name string) map[string]string {
	return map[string]string{"@id": "https://w3id.org/fep/044f#" + name, "@type": "@id"}
}

// A pending post advertises the relationship, but only an authorized
// quote gets a fallback link for clients without native quote support.
func addQuote(obj map[string]any, q model.OutgoingQuote) {
	if q.Quote == "" {
		return
	}
	if q.Rejected {
		obj["quote"], obj["quoteAuthorization"] = map[string]any{"type": "Tombstone"}, nil
		return
	}
	obj["quote"] = q.Quote
	if q.QuoteAuthorization != "" {
		link := html.EscapeString(q.Quote)
		obj["content"] = obj["content"].(string) + `<span class="quote-inline">RE: <a href="` + link + `">` + link + `</a></span>`
		obj["quoteAuthorization"] = q.QuoteAuthorization
	}
}

func statusDocument(p *model.FederatedStatus) map[string]any {
	actor, id := actorID(p.AccountID), statusObjectID(p.ID)
	content, spoiler := statusHTML(p, "")
	warning := warningSummary(p.Warning, spoiler)
	obj := map[string]any{"id": id, "type": "Note", "attributedTo": actor, "to": []string{actor + "/followers"}, "cc": []string{}, "published": p.CreatedAt.UTC().Format(time.RFC3339Nano), "summary": warning, "sensitive": warning != "", "content": content}
	if p.QuoteAuthor != "" && !p.Rejected {
		obj["to"] = []string{actor + "/followers", p.QuoteAuthor}
	}
	if p.Audience == model.AudienceUnlisted {
		obj["cc"] = []string{activitypub.PublicAudience}
	}
	if p.UpdatedAt.After(p.CreatedAt) {
		obj["updated"] = p.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	addEmojiTags(obj)
	addQuote(obj, p.OutgoingQuote)
	addPollToObject(obj, &p.Poll)
	return obj
}

// A new Follow by the same actor is a new grant. Never reconstruct the
// audience of an old post from the author's current followers alone.
func currentStatusRecipients(db *gorm.DB, p *model.FederatedStatus) *gorm.DB {
	followers := db.Table("status_recipients r").Select("r.actor_id, f.inbox").
		Joins("JOIN fediverse_followers f ON f.account_id=? AND f.actor_id=r.actor_id AND f.follow_id=r.follow_id AND NOT f.pending", p.AccountID).
		Joins("JOIN accounts a ON a.id=f.account_id").
		Where("r.status_id=? AND NOT coalesce(f.actor_id=ANY(a.blocked_actors),false)", p.ID)
	if p.QuoteAuthor == "" || p.Rejected {
		return db.Table("(?) AS r", followers)
	}
	// Like a silent mention, the original author's grant covers just this
	// post. Read it from the live row for signed GETs and queued deliveries.
	author := db.Table("federated_statuses s").Select("b.id AS actor_id, b.inbox").
		Joins("JOIN remote_actors b ON b.id=s.quote_author JOIN accounts a ON a.id=s.account_id").
		Where("s.id=? AND NOT s.rejected AND NOT coalesce(b.id=ANY(a.blocked_actors),false)", p.ID)
	return db.Table("(? UNION ?) AS r", followers, author)
}

func statusAvailable(db *gorm.DB, id string) (*model.FederatedStatus, error) {
	var p model.FederatedStatus
	if uuid.Validate(id) != nil {
		return nil, gorm.ErrRecordNotFound
	}
	if err := db.Preload("Account").Take(&p, "id=? AND (quote_published OR (NOT rejected AND (quote='' OR quote_authorization<>'')))", id).Error; err != nil {
		return nil, err
	}
	if !isFederated(p.Account) || p.Account.FederationPausedAt != nil {
		return nil, gorm.ErrRecordNotFound
	}
	return &p, nil
}

func fediverseStatus(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	db := solitudes.System.DB.WithContext(r.Context())
	p, err := statusAvailable(db, routeParam(r, "id"))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return writeStatus(w, 404)
	}
	if err != nil {
		return outboxUnavailable(w)
	}
	if p.Audience != model.AudienceUnlisted {
		var allowed []string
		if err := currentStatusRecipients(db, p).Pluck("r.actor_id", &allowed).Error; err != nil {
			return outboxUnavailable(w)
		}
		signer, err := signedRequesterAmong(r, allowed)
		if err != nil {
			return outboxUnavailable(w)
		}
		if signer == nil {
			return writeStatus(w, 404)
		}
		// Key refresh can take a network round trip. Recheck the grant afterwards.
		p, err = statusAvailable(db, p.ID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return writeStatus(w, 404)
		}
		if err != nil {
			return outboxUnavailable(w)
		}
		var n int64
		if err := currentStatusRecipients(db, p).Where("r.actor_id=?", signer.ID).Count(&n).Error; err != nil {
			return outboxUnavailable(w)
		}
		if n == 0 {
			return writeStatus(w, 404)
		}
	}
	return writeActivityJSON(w, 200, withQuoteContext(statusDocument(p)))
}

func queueStatus(tx *gorm.DB, work *outgoingWork, p *model.FederatedStatus, kind string) error {
	var recipients []model.StatusRecipient
	if kind == "Delete" {
		// Even former followers may have an in-flight Create. Keep the original
		// route through withdrawal and never include old text in a Delete.
		if p.QuotePublished || !p.AwaitingApproval() {
			if err := tx.Find(&recipients, "status_id=?", p.ID).Error; err != nil {
				return err
			}
		}
		// The quoted author may have seen a request without following us.
		// A cancellation must also overtake an in-flight approval request.
		if p.QuoteAuthor != "" && !slices.ContainsFunc(recipients, func(r model.StatusRecipient) bool { return r.ActorID == p.QuoteAuthor }) {
			var author model.RemoteActor
			err := tx.Take(&author, "id=?", p.QuoteAuthor).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if err == nil && trustedInboxes(&author) {
				recipients = append(recipients, model.StatusRecipient{ActorID: author.ID, Inbox: author.Inbox})
			}
		}
	} else if err := currentStatusRecipients(tx, p).Select("r.actor_id,r.inbox").Scan(&recipients).Error; err != nil {
		return err
	}
	blocks, err := readFediverseBlocks(tx)
	if err != nil {
		return err
	}
	inboxes := []string{}
	owners := map[string][]string{}
	for _, r := range recipients {
		if !sameHost(r.ActorID, r.Inbox) || blocks.actor(r.ActorID) || blocks.url(r.Inbox) {
			continue
		}
		inboxes = append(inboxes, r.Inbox)
		owners[r.Inbox] = append(owners[r.Inbox], r.ActorID)
	}
	obj := statusDocument(p)
	a := withQuoteContext(map[string]any{"id": newActivityID(p.AccountID), "actor": actorID(p.AccountID), "type": kind, "to": obj["to"], "cc": obj["cc"], "object": obj})
	if kind == "Delete" {
		a["object"] = map[string]any{"id": statusObjectID(p.ID), "type": "Tombstone"}
		if !p.QuotePublished && p.AwaitingApproval() {
			// No follower has seen this draft. Do not announce its existence.
			a["to"], a["cc"] = []string{p.QuoteAuthor}, []string{}
		} else if p.QuoteAuthor != "" {
			a["to"] = []string{actorID(p.AccountID) + "/followers", p.QuoteAuthor}
		}
	}
	d, err := prepareDeliveryWithBlocks(p.AccountID, inboxes, a, func([]string) (map[string]bool, error) { return nil, nil })
	if err != nil {
		return err
	}
	if d != nil {
		// Votes and manual closure both replace a pending tally. Deleting
		// and re-enqueuing would give a failing inbox a fresh retry budget.
		d.pollTally = kind == "Update" && p.HasChoices()
		for i := range d.rows {
			d.rows[i].NamedRecipients = owners[d.rows[i].Inbox]
		}
		work.deliver(d)
	}
	return nil
}

func prepareQuoteRequest(r *http.Request, owner *model.Account, q model.OutgoingQuote, obj map[string]any) (*preparedDelivery, error) {
	author, err := interactionAuthor(r.Context(), q.QuoteAuthor)
	if err != nil {
		return nil, err
	}
	id := activitypub.ID(obj)
	req, err := prepareDelivery(owner.ID, []string{author.Inbox}, withQuoteContext(map[string]any{"type": "QuoteRequest", "id": id + "/quote", "actor": actorID(owner.ID), "to": []string{author.ID}, "object": q.Quote, "instrument": obj}))
	if err != nil {
		return nil, err
	}
	if req == nil {
		return nil, newHTTPError(403)
	}
	req.objectID = id
	req.rows[0].NamedRecipients = []string{author.ID}
	req.rows[0].ObjectID = id
	return req, nil
}

func publishPublicQuote(w http.ResponseWriter, r *http.Request, owner *model.Account) error {
	p, err := newStatus(r, owner)
	if err != nil {
		return err
	}
	if !owner.Role.CanPublish() || p.Quote == "" {
		return newHTTPError(403)
	}
	// The public post has one canonical Note identity, including feeds,
	// the outbox, moderation, editor and withdrawal.
	return saveArticle(w, r, owner, publishArticle{Content: p.Body, ObjectType: model.ObjectNote, Template: solitudes.ArticleTemplateID, Visibility: model.VisibilityPublic}, &p.OutgoingQuote)
}

func publishStatus(r *http.Request, owner *model.Account) error {
	p, err := newStatus(r, owner)
	if err != nil {
		return err
	}
	work := &outgoingWork{}
	if p.Quote != "" {
		req, err := prepareQuoteRequest(r, owner, p.OutgoingQuote, statusDocument(p))
		if err != nil {
			return err
		}
		work.deliver(req)
	}
	return saveAndSend(work, func(tx *gorm.DB) error {
		if err := reserveOutgoing(tx, owner, 1); err != nil {
			return err
		}
		if p.Quote != "" {
			if _, err := checkQuote(tx, owner, formValue(r, "quote"), &p.OutgoingQuote); err != nil {
				return err
			}
		}
		if err := tx.Create(p).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO status_recipients(status_id,actor_id,follow_id,inbox)
   SELECT ?,f.actor_id,f.follow_id,f.inbox FROM fediverse_followers f JOIN accounts a ON a.id=f.account_id
   WHERE f.account_id=? AND NOT f.pending AND NOT coalesce(f.actor_id=ANY(a.blocked_actors),false) ORDER BY f.actor_id FOR SHARE OF f`, p.ID, owner.ID).Error; err != nil {
			return err
		}
		return queueStatus(tx, work, p, "Create")
	})
}

func changeOwnedStatus(owner *model.Account, id string, change func(*gorm.DB, *outgoingWork, *model.FederatedStatus) error) error {
	if uuid.Validate(id) != nil {
		return newHTTPError(404)
	}
	work := &outgoingWork{}
	return saveAndSend(work, func(tx *gorm.DB) error {
		var p model.FederatedStatus
		if err := tx.Clauses(lockForUpdate).Take(&p, "id=? AND account_id=?", id, owner.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(404)
			}
			return err
		}
		return change(tx, work, &p)
	})
}

// The same row lock serializes closing, withdrawing and counting a last
// ballot. Publish the final tally only to the still-authorized audience.
func closeStatusPoll(tx *gorm.DB, work *outgoingWork, p *model.FederatedStatus) error {
	if !p.HasChoices() || p.EndsAt != nil {
		return newHTTPError(409)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	p.EndsAt, p.UpdatedAt = &now, now
	if err := tx.Model(p).Select("EndsAt", "UpdatedAt").UpdateColumns(p).Error; err != nil {
		return err
	}
	return queueStatus(tx, work, p, "Update")
}

func removeStatus(tx *gorm.DB, work *outgoingWork, p *model.FederatedStatus) error {
	if err := tx.Where("account_id=? AND object_id=? AND activity='QuoteRequest'", p.AccountID, statusObjectID(p.ID)).Delete(&model.FediverseDelivery{}).Error; err != nil {
		return err
	}
	if p.QuotePublished || !p.Rejected {
		if err := queueStatus(tx, work, p, "Delete"); err != nil {
			return err
		}
	}
	return tx.Delete(p).Error
}

func voteOnStatus(activity, note activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	id := strings.TrimPrefix(activitypub.ID(note["inReplyTo"]), statusObjectID(""))
	owner, ok := ballotOwner(activity, note, sender, recipient)
	if !ok || uuid.Validate(id) != nil {
		return nil
	}
	work := &outgoingWork{}
	return saveAndSend(work, func(tx *gorm.DB) error {
		if allowed, err := acceptBallotNote(tx, sender.ID, note.String("id")); err != nil || !allowed {
			return err
		}
		p, err := statusAvailable(tx.Clauses(lockForUpdate), id)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !p.Open() || personalBlock(p.Account, sender.ID) || owner != p.AccountID {
			return nil
		}
		choice := slices.Index(p.Choices, note.String("name"))
		if choice < 0 {
			return nil
		}
		if p.Audience == model.AudienceFollowers {
			var n int64
			if err := currentStatusRecipients(tx, p).Where("r.actor_id=?", sender.ID).Count(&n).Error; err != nil || n == 0 {
				return err
			}
		}
		// A multiple-choice ballot arrives as one Note per option. The status
		// lock serializes the first-vote check with concurrent Notes and retries.
		var previous int64
		if err := tx.Model(&model.PollVote{}).Where("status_id=? AND actor_id=?", id, sender.ID).Count(&previous).Error; err != nil {
			return err
		}
		if previous > 0 && !p.Multiple {
			return nil
		}
		vote := model.PollVote{StatusID: id, ObjectID: note.String("id"), ActorID: sender.ID, Choice: choice}
		q := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&vote)
		if q.Error != nil || q.RowsAffected == 0 {
			return q.Error
		}
		if err := revokeRemoteCreate(tx, sender.ID, vote.ObjectID); err != nil {
			return err
		}
		p.Counts[choice]++
		if previous == 0 {
			p.Voters++
		}
		if err := tx.Model(p).Updates(map[string]any{"counts": p.Counts, "voters": p.Voters}).Error; err != nil {
			return err
		}
		return queueStatus(tx, work, p, "Update")
	})
}

func (r *deliveryRefusals) refuseStatus(d *model.FediverseDelivery, a activitypub.Object) (bool, error) {
	id := strings.TrimPrefix(d.ObjectID, statusObjectID(""))
	if uuid.Validate(id) != nil || len(d.NamedRecipients) == 0 {
		return true, nil
	}
	db := solitudes.System.DB
	p, err := statusAvailable(db, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if p.AccountID != d.AccountID || activitypub.ID(a["object"]) != d.ObjectID || (p.Audience == model.AudienceFollowers && a.IsPublic()) {
		return true, nil
	}
	var actors []string
	if err := currentStatusRecipients(db, p).Joins("JOIN remote_actors b ON b.id=r.actor_id AND b.inbox=r.inbox").Where("r.inbox=? AND r.actor_id IN ?", d.Inbox, []string(d.NamedRecipients)).Pluck("r.actor_id", &actors).Error; err != nil {
		return false, err
	}
	for _, id := range actors {
		if sameHost(id, d.Inbox) && !r.blocks.actor(id) {
			return false, nil
		}
	}
	return true, nil
}
