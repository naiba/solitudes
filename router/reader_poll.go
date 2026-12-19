package router

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func readerPollPath(id string) string { return "/account?poll=" + id + "#reader-poll" }

func readerPollError(r *http.Request, err error) error {
	var e *httpError
	switch {
	case errors.Is(err, errOutgoingLimit):
		return newHTTPError(429, translatedOr(r, "reader_interaction_limit", "Please try again later."))
	case errors.As(err, &e) && (e.Code == 400 || e.Code == 404 || e.Code == 409):
		return newHTTPError(e.Code, translatedOr(r, "reader_poll_unavailable", "Check the public poll link and your selection."))
	}
	return err
}

func openReaderPoll(w http.ResponseWriter, r *http.Request) error {
	a := currentAccount(w, r)
	if !isReaderActor(a) {
		return newHTTPError(403)
	}
	raw := strings.TrimSpace(formValue(r, "url"))
	if len(raw) > 2048 || validateFetchURL(raw) != nil || sameHost(raw, publicBaseURL()) {
		return newHTTPError(400)
	}
	if !allowFollowLookup(a.ID, time.Now()) {
		return readerPollError(r, errOutgoingLimit)
	}
	if blocked, err := lookupBlockedURL(raw); err != nil {
		return err
	} else if blocked {
		return newHTTPError(403)
	}
	id, err := fetchPublicQuestion(r, a, raw)
	if err != nil {
		return readerPollError(r, err)
	}
	db := solitudes.System.DB.WithContext(r.Context())
	grant := model.ReaderPollAccess{AccountID: a.ID, PostID: id}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&grant).Error; err != nil {
		return err
	}
	if _, err := ballotPost(db, a, id, true, false); err != nil {
		return readerPollError(r, err)
	}
	return redirectResponse(w, r, readerPollPath(id), http.StatusSeeOther)
}

func fetchPublicQuestion(r *http.Request, a *model.Account, raw string) (string, error) {
	// A human-facing permalink can differ from the object ID. Only the
	// canonical document at the same origin can authorize a vote.
	fetch := func(link string) (activitypub.Object, error) {
		doc, _, err := signedFetch(r.Context(), link)
		if err != nil && retryDocumentFetch(err) {
			return nil, newHTTPError(503)
		}
		if err != nil || doc.Type() != "Question" || !doc.IsPublic() {
			return nil, newHTTPError(404)
		}
		return doc, nil
	}
	doc, err := fetch(raw)
	if err != nil {
		return "", err
	}
	id := doc.String("id")
	if id != raw {
		if validateFetchURL(id) != nil || !sameHost(id, raw) {
			return "", newHTTPError(404)
		}
		doc, err = fetch(id)
		if err != nil {
			return "", err
		}
		if doc.String("id") != id {
			return "", newHTTPError(404)
		}
	}
	owner := activitypub.ID(doc["attributedTo"])
	if !sameHost(owner, id) || personalBlock(a, owner) || encodePoll(doc) == "" {
		return "", newHTTPError(404)
	}
	author, err := interactionAuthor(r.Context(), owner)
	if err != nil {
		return "", err
	}
	post, ok := remotePostFromObject(doc, author)
	if !ok {
		return "", newHTTPError(404)
	}
	saved, err := saveOriginPost(post, doc, author)
	if err != nil {
		return "", err
	}
	if saved == "" {
		return "", newHTTPError(404)
	}
	return saved, nil
}

// Preview, submit and delivery retries use the same grant. Never let a
// guessed UUID or a later visibility change authorize a private ballot.
func ballotPost(db *gorm.DB, a *model.Account, id string, fromLink, lock bool) (*model.RemotePost, error) {
	if !fromLink {
		if lock {
			return lockReplyPost(db, a, id, false)
		}
		return remotePostFor(db, a, id)
	}
	if uuid.Validate(id) != nil {
		return nil, newHTTPError(404)
	}
	q := db
	if lock {
		q = db.Clauses(clause.Locking{Strength: "SHARE"})
	}
	var post model.RemotePost
	err := q.Where("id=? AND kind='fediverse' AND deleted_at IS NULL AND visibility IN ('public','unlisted') AND poll<>''", id).
		Where(`EXISTS(SELECT 1 FROM reader_poll_accesses g JOIN accounts a ON a.id=g.account_id
		      WHERE g.post_id=remote_posts.id AND g.account_id=?
		        AND NOT coalesce(remote_posts.author_id=ANY(a.blocked_actors),false))`, a.ID).
		Where("NOT " + hiddenPostBranch("remote_posts.id")).Take(&post).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, newHTTPError(404)
	}
	if err != nil {
		return nil, err
	}
	// A lookup through the global pool here would require a second
	// connection while the transaction holds the only available one.
	if lock {
		blocks, err := lockRecipientBlocks(db)
		if err != nil {
			return nil, err
		}
		if blocks.actor(post.AuthorID) {
			return nil, newHTTPError(404)
		}
	} else if blocked, err := lookupBlockedActor(post.AuthorID); err != nil {
		return nil, err
	} else if blocked {
		return nil, newHTTPError(404)
	}
	return &post, nil
}

func readerQuestion(r *http.Request, a *model.Account, id string) (*remotePostView, error) {
	db := solitudes.System.DB.WithContext(r.Context())
	post, err := ballotPost(db, a, id, true, false)
	if err != nil {
		return nil, err
	}
	view := newRemotePostView(*post)
	if view.Poll == nil {
		return nil, newHTTPError(404)
	}
	var votes int64
	if err := db.Model(&model.RemoteBallot{}).Where("post_id=? AND account_id=?", post.ID, a.ID).Count(&votes).Error; err != nil {
		return nil, err
	}
	view.Poll.Voted = votes > 0
	return &view, nil
}
