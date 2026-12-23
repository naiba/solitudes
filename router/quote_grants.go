package router

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func quoteStamp(id string) string { return publicBaseURL() + "/ap/quote-authorizations/" + id }

// Readers cannot set a publishing policy. An automatic identity must never
// silently opt them into the default automatic approval for authors.
func effectiveQuotePolicy(author *model.Account) string {
	if isReaderActor(author) && author.QuotePolicy != "none" {
		return "manual"
	}
	return author.QuotePolicy
}

// Policy is a hint. Each grant is bound to the exact public object generation.
func articleQuotePolicy(obj map[string]any, author model.Account) {
	actor := activitypub.ID(obj["attributedTo"])
	policy := map[string]any{"automaticApproval": []string{activitypub.PublicAudience}}
	switch effectiveQuotePolicy(&author) {
	case "followers":
		policy["automaticApproval"] = []string{actor + "/followers"}
	case "manual":
		policy = map[string]any{"manualApproval": []string{activitypub.PublicAudience}}
	case "none":
		policy["automaticApproval"] = []string{actor}
	}
	obj["interactionPolicy"] = map[string]any{"canQuote": policy}
}

// Define the vocabulary once on the enclosing document. A post embedded in
// a Create or outbox page must match the body of the standalone post.
func withQuoteContext(obj map[string]any) map[string]any {
	obj["@context"] = quoteContext
	return obj
}

var quoteContext = []any{"https://www.w3.org/ns/activitystreams", map[string]any{
	"quote": fepQuoteIRI("quote"), "quoteAuthorization": fepQuoteIRI("quoteAuthorization"), "sensitive": "as:sensitive",
	"Emoji":              "http://joinmastodon.org/ns#Emoji",
	"votersCount":        "http://joinmastodon.org/ns#votersCount",
	"QuoteAuthorization": "https://w3id.org/fep/044f#QuoteAuthorization", "QuoteRequest": "https://w3id.org/fep/044f#QuoteRequest",
	"interactionTarget": quoteIRI("interactionTarget"), "interactingObject": quoteIRI("interactingObject"),
	"interactionPolicy": quoteIRI("interactionPolicy"), "canQuote": quoteIRI("canQuote"), "automaticApproval": quoteIRI("automaticApproval"), "manualApproval": quoteIRI("manualApproval"),
}}

func quoteIRI(name string) map[string]string {
	return map[string]string{"@id": "https://gotosocial.org/ns#" + name, "@type": "@id"}
}

func quotedArticle(db *gorm.DB, ref string, lock bool) (*model.Article, error) {
	rest, ok := strings.CutPrefix(ref, articleObjectID(""))
	id, gen, valid := splitObjectGeneration(rest)
	if !ok || !valid || uuid.Validate(id) != nil {
		return nil, gorm.ErrRecordNotFound
	}
	if lock {
		db = db.Clauses(clause.Locking{Strength: "SHARE"})
	}
	var article model.Article
	if err := db.Preload("Author").Take(&article, "id=? AND federation_generation=? AND visibility='public' AND template_id=?", id, gen, solitudes.ArticleTemplateID).Error; err != nil {
		return nil, err
	}
	if !isFederated(&article.Author) || article.Author.FederationPausedAt != nil || articleObjectIDOf(&article) != ref {
		return nil, gorm.ErrRecordNotFound
	}
	return &article, nil
}

func receiveQuoteRequest(ctx context.Context, a activitypub.Object, sender *model.RemoteActor, recipient *model.Account) error {
	target, request, quote := activitypub.ID(a["object"]), a.String("id"), activitypub.ID(a["instrument"])
	if !trustedInboxes(sender) || !sameHost(sender.ID, request) || !sameHost(sender.ID, quote) || validateFetchURL(request) != nil || validateFetchURL(quote) != nil {
		return rejectActivity("invalid quote request")
	}
	db := solitudes.System.DB
	article, err := readLocalSubject(db, target, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if recipient != nil && recipient.ID != article.Author.ID || article.blocks(sender.ID) || article.comment != nil && article.article.DisableComment {
		return nil
	}
	post := a.Embedded("instrument")
	if post == nil {
		post, _, err = signedFetch(ctx, quote)
		if err != nil {
			if retryDocumentFetch(err) {
				return err
			}
			return rejectActivity("quote unavailable")
		}
	}
	if post.String("id") != quote || activitypub.ID(post["attributedTo"]) != sender.ID || activitypub.ID(post["quote"]) != target || !followedObjectTypes[post.Type()] {
		return rejectActivity("quote instrument does not match its author or target")
	}
	grant := model.QuoteGrant{AccountID: article.Author.ID, RequestKey: remoteObjectKey(sender.ID, request), QuoteKey: remoteObjectKey(sender.ID, quote), RequestID: request, Actor: sender.ID, Inbox: sender.Inbox, Quote: quote, Target: target, State: "pending", Excerpt: activitypub.HTMLToText(post.String("content"), 500)}
	work := &outgoingWork{}
	return saveAndSend(work, func(tx *gorm.DB) error {
		if err := lockRemoteObject(tx, sender.ID, quote); err != nil {
			return err
		}
		if gone, err := deletedActor(tx, sender.ID); err != nil || gone {
			return err
		}
		if conflict, err := remoteCreateConflict(tx, sender.ID, quote, !post.IsPublic()); err != nil || conflict {
			return err
		}
		var owner model.Account
		if err := tx.Clauses(lockForUpdate).Take(&owner, "id=?", grant.AccountID).Error; err != nil {
			return err
		}
		current, err := readLocalSubject(tx, target, true)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.Author.ID != owner.ID || current.blocks(sender.ID) || current.comment != nil && current.article.DisableComment {
			return nil
		}
		blocks, err := readFediverseBlocks(tx)
		if err != nil || blocks.actor(sender.ID) {
			return err
		}
		switch effectiveQuotePolicy(&owner) {
		case "public":
			grant.State = "approved"
		case "followers":
			var n int64
			if err := tx.Model(&model.FediverseFollower{}).Where("account_id=? AND actor_id=? AND NOT pending", owner.ID, sender.ID).Count(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				grant.State = "approved"
			} else {
				grant.State = "rejected"
			}
		case "manual":
		default:
			grant.State = "rejected"
		}
		if grant.State != "pending" {
			grant.Excerpt = ""
		}
		grant.ArticleVersion = current.articleVersion()
		q := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&grant)
		if q.Error != nil || q.RowsAffected == 0 || grant.State == "pending" {
			return q.Error
		}
		return queueQuoteDecision(tx, work, &grant)
	})
}

func queueQuoteDecision(tx *gorm.DB, work *outgoingWork, g *model.QuoteGrant) error {
	if strings.HasPrefix(g.Quote, articleObjectID("")) {
		return decideLocalQuote(tx, work, g)
	}
	stamp := quoteStamp(g.ID)
	// Delete and Accept share a queue key so a withdrawal can cancel a
	// failed or pending approval even when its POST has already started.
	if err := tx.Where("account_id=? AND object_id=?", g.AccountID, stamp).Delete(&model.FediverseDelivery{}).Error; err != nil {
		return err
	}
	a := map[string]any{"@context": quoteContext, "id": newActivityID(g.AccountID), "actor": actorID(g.AccountID), "to": []string{g.Actor}, "object": map[string]any{"id": g.RequestID, "type": "QuoteRequest", "actor": g.Actor, "object": g.Target, "instrument": g.Quote}}
	switch g.State {
	case "approved":
		a["type"], a["result"] = "Accept", stamp
	case "rejected":
		a["type"] = "Reject"
	case "revoked":
		a["type"] = "Delete"
		a["object"] = map[string]any{"id": stamp, "type": "Tombstone"}
	default:
		return nil
	}
	blocks, err := readFediverseBlocks(tx)
	if err != nil {
		return err
	}
	if blocks.actor(g.Actor) || blocks.url(g.Inbox) {
		return nil
	}
	d, err := prepareDeliveryWithBlocks(g.AccountID, []string{g.Inbox}, a, func([]string) (map[string]bool, error) { return nil, nil })
	if err != nil || d == nil {
		return err
	}
	d.objectID = stamp
	for i := range d.rows {
		d.rows[i].ObjectID = stamp
		d.rows[i].NamedRecipients = []string{g.Actor}
	}
	work.deliver(d)
	return nil
}

// A former publisher may still own article grants. Only their current,
// publicly addressable reader replies are manageable with reader rights.
func ownedQuoteGrants(db *gorm.DB, a *model.Account) *gorm.DB {
	scope := db.Model(&model.QuoteGrant{}).Where("account_id=?", a.ID)
	if isReaderActor(a) {
		targets := publicCommentRows(db).Joins("JOIN articles a ON a.id=comments.article_id").
			Where("comments.account_id=? AND comments.reader_reply AND comments.source='' AND NOT comments.local_only AND a.visibility='public' AND a.template_id=?", a.ID, solitudes.ArticleTemplateID).
			Select("?||"+commentObjectSuffix, commentObjectID(""))
		scope = scope.Where("target IN (?)", targets)
	}
	return scope
}

func decideQuote(a *model.Account, id, action string) error {
	if action == "quote_policy" {
		switch id {
		case "public", "manual", "none", "followers":
		default:
			return newHTTPError(400)
		}
		return solitudes.System.DB.Model(a).UpdateColumn("quote_policy", id).Error
	}
	if uuid.Validate(id) != nil {
		return newHTTPError(400)
	}
	work := &outgoingWork{}
	return saveAndSend(work, func(tx *gorm.DB) error {
		var owner model.Account
		if err := tx.Clauses(lockForUpdate).Take(&owner, "id=?", a.ID).Error; err != nil {
			return err
		}
		var g model.QuoteGrant
		if !isFederated(&owner) && !isReaderActor(&owner) {
			return newHTTPError(403)
		}
		err := ownedQuoteGrants(tx, &owner).Take(&g, "id=?", id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(404)
		}
		if err != nil {
			return err
		}
		from, to := "pending", "rejected"
		switch action {
		case "quote_revoke":
			from, to = "approved", "revoked"
		case "quote_approve":
			article, err := readLocalSubject(tx, g.Target, true)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(409)
			}
			if err != nil {
				return err
			}
			if article.blocks(g.Actor) || article.Author.ID != owner.ID || article.comment != nil && article.article.DisableComment {
				return newHTTPError(409)
			}
			to = "approved"
		}
		q := tx.Model(&g).Where("state=?", from).Updates(map[string]any{"state": to, "excerpt": ""})
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected == 0 {
			return newHTTPError(409)
		}
		return queueQuoteDecision(tx, work, &g)
	})
}

// Expire only the old generation's grants. A republication never revives
// approval, even when the URL slug is unchanged.
func expireQuoteGrants(tx *gorm.DB, work *outgoingWork, query string, args ...any) error {
	var grants []model.QuoteGrant
	if err := tx.Clauses(lockForUpdate).Where("state IN ('pending','approved')").Where(query, args...).Order("id").Find(&grants).Error; err != nil {
		return err
	}
	for i := range grants {
		g := &grants[i]
		next := "revoked"
		if g.State == "pending" {
			next = "rejected"
		}
		if err := tx.Model(g).Updates(map[string]any{"state": next, "excerpt": ""}).Error; err != nil {
			return err
		}
		if err := queueQuoteDecision(tx, work, g); err != nil {
			return err
		}
	}
	return nil
}

func activeQuoteGrant(db *gorm.DB, id string) (*model.QuoteGrant, error) {
	if uuid.Validate(id) != nil {
		return nil, gorm.ErrRecordNotFound
	}
	var g model.QuoteGrant
	if err := db.Take(&g, "id=? AND state='approved'", id).Error; err != nil {
		return nil, err
	}
	// A new block takes effect immediately, even while cleanup is pending.
	blocks, err := readFediverseBlocks(db)
	if err != nil {
		return nil, err
	}
	if blocks.actor(g.Actor) {
		return nil, gorm.ErrRecordNotFound
	}
	article, err := readLocalSubject(db, g.Target, false)
	if err != nil {
		return nil, err
	}
	if article.Author.ID != g.AccountID || article.blocks(g.Actor) {
		return nil, gorm.ErrRecordNotFound
	}
	return &g, nil
}

func quoteAuthorization(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	g, err := activeQuoteGrant(solitudes.System.DB.WithContext(r.Context()), routeParam(r, "id"))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return writeStatus(w, 404)
	}
	if err != nil {
		return outboxUnavailable(w)
	}
	// A stamp names both objects without embedding either one's contents.
	return writeActivityJSON(w, 200, map[string]any{"@context": quoteContext, "type": "QuoteAuthorization", "id": quoteStamp(g.ID), "attributedTo": actorID(g.AccountID), "interactingObject": g.Quote, "interactionTarget": g.Target})
}

// When a quote or its author vanishes, discard queued decisions without
// sending another activity back to the deleted object.
func removeQuoteSource(actor, target string) error {
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var grants []model.QuoteGrant
		q := tx.Clauses(lockForUpdate).Where("actor=?", actor)
		if target != "" {
			q = q.Where("quote=?", target)
		}
		if err := q.Order("id").Find(&grants).Error; err != nil {
			return err
		}
		for _, g := range grants {
			if err := tx.Where("account_id=? AND object_id=?", g.AccountID, quoteStamp(g.ID)).Delete(&model.FediverseDelivery{}).Error; err != nil {
				return err
			}
			if err := tx.Delete(&g).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
