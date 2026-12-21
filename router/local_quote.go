package router

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/content"
)

func localQuoteMode(db *gorm.DB, a *model.Article, viewer *model.Account) (string, error) {
	if a.DisableComment || !canShare(a, viewer) {
		return "", nil
	}
	if viewer.ID == a.Author.ID {
		return "public", nil
	}
	switch a.Author.QuotePolicy {
	case "public", "manual":
		return a.Author.QuotePolicy, nil
	case "followers":
		var n int64
		if err := db.Model(&model.FediverseFollower{}).Where("account_id=? AND actor_id=? AND NOT pending", a.Author.ID, actorID(viewer.ID)).Count(&n).Error; err != nil {
			return "", err
		}
		if n > 0 {
			return "public", nil
		}
	}
	return "", nil
}

func quoteLocalArticle(w http.ResponseWriter, r *http.Request, account *model.Account, id string, generation int) error {
	if !isFederated(account) {
		return newHTTPError(403)
	}
	body := strings.TrimSpace(formValue(r, "body"))
	if body == "" || !validLibraryText(body, 5000) {
		return newHTTPError(400)
	}
	db := solitudes.System.DB.WithContext(r.Context())
	ref := withFederationGeneration(articleObjectID(id), generation)
	a, err := quotedArticle(db, ref, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return newHTTPError(404)
	}
	if err != nil {
		return err
	}
	mode, err := localQuoteMode(db, a, account)
	if err != nil {
		return err
	}
	if mode == "" {
		return newHTTPError(403)
	}
	quote := model.OutgoingQuote{Quote: ref, QuoteAuthor: actorID(a.Author.ID)}
	if mode == "public" {
		quote.QuoteAuthorization = quoteStamp(uuid.NewString())
	}
	return saveArticle(w, r, account, publishArticle{Content: body, ObjectType: model.ObjectNote, Template: solitudes.ArticleTemplateID, Visibility: model.VisibilityPublic}, &quote)
}

// Recheck consent under the publication lock. The prepared Note must never
// carry a stamp for a different generation, owner or approval policy.
func createLocalGrant(tx *gorm.DB, owner *model.Account, a *model.Article) error {
	target, err := quotedArticle(tx, a.Quote, true)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return newHTTPError(409)
	}
	if err != nil {
		return err
	}
	mode, err := localQuoteMode(tx, target, owner)
	if err != nil {
		return err
	}
	if mode == "" || actorID(target.Author.ID) != a.QuoteAuthor || (mode == "manual") != (a.QuoteAuthorization == "") {
		return newHTTPError(409)
	}
	quote, actor := articleObjectIDOf(a), actorID(owner.ID)
	g := model.QuoteGrant{AccountID: target.Author.ID, Actor: actor, Quote: quote, Target: a.Quote, RequestID: quote + "/quote", QuoteKey: remoteObjectKey(actor, quote), RequestKey: remoteObjectKey(actor, quote+"/quote"), State: "approved", Public: true}
	if mode == "manual" {
		g.State = "pending"
		g.Excerpt = content.Excerpt(a.ContentFor(nil, nil), 500)
	} else {
		g.ID = strings.TrimPrefix(a.QuoteAuthorization, quoteStamp(""))
	}
	return tx.Create(&g).Error
}

func decideLocalQuote(tx *gorm.DB, work *outgoingWork, g *model.QuoteGrant) error {
	q, err := loadQuote(tx, g.Quote, true)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if actorID(q.owner) != g.Actor || q.Quote != g.Target || q.QuoteAuthor != actorID(g.AccountID) {
		return nil
	}
	stamp := ""
	if g.State == "approved" {
		stamp = quoteStamp(g.ID)
	}
	return q.decide(tx, work, stamp)
}

func localQuotedPost(db *gorm.DB, quote model.OutgoingQuote) (*remotePostView, error) {
	g, err := activeQuoteGrant(db, strings.TrimPrefix(quote.QuoteAuthorization, quoteStamp("")))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if g.Target != quote.Quote || quoteStamp(g.ID) != quote.QuoteAuthorization || actorID(g.AccountID) != quote.QuoteAuthor {
		return nil, nil
	}
	a, err := quotedArticle(db, quote.Quote, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := model.RemotePost{Title: a.Title, AuthorName: a.Author.Nickname, AuthorURL: profilePath(&a.Author), URL: articlePathOf(a)}
	return &remotePostView{localQuote: true, Post: p, Text: content.Excerpt(a.ContentFor(nil, nil), 500)}, nil
}

// Accepting a request alone is not evidence of publication. Only the
// authenticated author's public object with its own stamp counts. A later
// restriction or removal wins over a replay of the original Create.
func observePublicQuote(activity activitypub.Object, sender *model.RemoteActor) error {
	obj := activity.Embedded("object")
	id := obj.String("id")
	if !followedObjectTypes[obj.Type()] || !sameHost(sender.ID, id) || activitypub.ID(obj["attributedTo"]) != sender.ID {
		return nil
	}
	_, quote := obj["quote"]
	_, stamp := obj["quoteAuthorization"]
	_, body := obj["content"]
	if !quote && !stamp && (activity.Type() == "Create" || !body && !obj.HasAudience()) {
		return nil
	}
	revision := remoteRevision(obj)
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var g model.QuoteGrant
		err := tx.Clauses(lockForUpdate).Where("quote_key=? AND state='approved'", remoteObjectKey(sender.ID, id)).Limit(1).Find(&g).Error
		if err != nil {
			return err
		}
		if g.ID == "" || g.Actor != sender.ID || g.Quote != id {
			return nil
		}
		listed := activitypub.Object{"to": obj["to"]}.IsPublic()
		if !body && !quote && !stamp && listed {
			return nil
		}
		visible := listed && activitypub.ID(obj["quote"]) == g.Target && activitypub.ID(obj["quoteAuthorization"]) == quoteStamp(g.ID)
		if staleRevision(g.PublicRevision, revision) {
			// A restriction without a clock must still hide the link. Keep
			// the watermark so replaying the old Create cannot reopen it.
			if visible || revision != nil && revision.Before(*g.PublicRevision) {
				return nil
			}
			revision = g.PublicRevision
		}
		return tx.Model(&g).UpdateColumns(map[string]any{"public": visible, "public_revision": revision}).Error
	})
}
