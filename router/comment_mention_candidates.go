package router

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

type commentMentionCandidate struct {
	Handle string `json:"handle"`
	Name   string `json:"name"`
	Avatar string `json:"avatar"`
	Role   string `json:"role"`
}

type commentMentionResults struct {
	Candidates []commentMentionCandidate `json:"candidates"`
	Remote     bool                      `json:"remote"`
}

// A reader can reply under their own identity only on a federated author's
// public article. Pausing either actor prevents new remote mentions.
func canMentionRemoteInArticle(account *model.Account, article *model.Article) bool {
	return article != nil && !article.DisableComment && federatesAsArticle(article) &&
		article.AuthorID != nil && article.Author.ID != "" && *article.AuthorID == article.Author.ID &&
		isFederated(&article.Author) && article.Author.FederationPausedAt == nil &&
		hasFederatedIdentity(account) && account.ID != "" && account.FederationPausedAt == nil &&
		!personalBlock(account, actorID(article.Author.ID)) && !personalBlock(&article.Author, actorID(account.ID))
}

func commentMentionArticle(db *gorm.DB, account *model.Account, slug string) (*model.Article, error) {
	if slug == "" || !utf8.ValidString(slug) || strings.ContainsRune(slug, 0) {
		return nil, newHTTPError(http.StatusBadRequest)
	}
	var article model.Article
	err := db.Select("id,version,author_id,visibility,template_id,disable_comment").
		Preload("Author", func(q *gorm.DB) *gorm.DB {
			return q.Select("id,username,role,disabled_at,federation_paused_at,blocked_actors")
		}).Order("created_at DESC").Take(&article, "slug = ?", slug).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, newHTTPError(http.StatusNotFound)
	}
	if err != nil {
		return nil, err
	}
	if err := checkCommentable(account, &commentForm{Version: article.Version}, &article); err != nil {
		return nil, err
	}
	return &article, nil
}

// Allow a full handle, including a DNS name and port. Never silently chop a
// long address into a different, valid one.
const maxCommentMentionLength = 1 + 64 + 1 + 253 + 1 + 5

// Publication drafts may contain restricted fragments. Only the term under
// the caret is searched, never sent off-site or used to discover an actor.
func publicationMentionCandidates(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	account, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	if account.FederationPausedAt != nil {
		return newHTTPError(http.StatusForbidden)
	}
	query := strings.ToLower(strings.TrimSpace(queryValue(r, "q")))
	if !validMentionQuery(query) {
		return newHTTPError(http.StatusBadRequest)
	}
	result := commentMentionResults{Remote: true, Candidates: []commentMentionCandidate{}}
	err = result.search(solitudes.System.DB.WithContext(r.Context()), account, nil, query, uuid.Nil)
	if r.Context().Err() == context.Canceled {
		return nil
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, result)
}

func validMentionQuery(query string) bool {
	return utf8.ValidString(query) && !strings.ContainsRune(query, 0) && utf8.RuneCountInString(query) <= maxCommentMentionLength
}

func commentMentionCandidates(w http.ResponseWriter, r *http.Request) error {
	if r.Context().Err() == context.Canceled {
		return nil
	}
	w.Header().Set("Cache-Control", "private, no-store")
	account := currentAccount(w, r)
	if account == nil {
		return newHTTPError(http.StatusUnauthorized)
	}
	result := commentMentionResults{Candidates: []commentMentionCandidate{}}
	err := result.load(r, account)
	// Typing and Escape abort pending requests. Only suppress client cancellation,
	// not storage errors or the independent remote discovery timeout.
	if r.Context().Err() == context.Canceled {
		return nil
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, result)
}

func (result *commentMentionResults) load(r *http.Request, account *model.Account) error {
	var input struct {
		Slug   string `json:"slug"`
		Handle string `json:"handle"`
	}
	resolve := r.Method == http.MethodPost
	if resolve {
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" || json.Unmarshal(requestBody(r), &input) != nil {
			return newHTTPError(http.StatusBadRequest)
		}
	} else {
		input.Slug = queryValue(r, "slug")
	}
	db := solitudes.System.DB.WithContext(r.Context())
	article, err := commentMentionArticle(db, account, input.Slug)
	if err != nil {
		return err
	}
	result.Remote = canMentionRemoteInArticle(account, article)
	if resolve {
		if !result.Remote {
			return newHTTPError(http.StatusForbidden)
		}
		candidate, err := resolveCommentMention(r.Context(), db, account, article, input.Slug, input.Handle)
		if err != nil {
			return err
		}
		if candidate != nil {
			result.Candidates = append(result.Candidates, *candidate)
		}
	} else {
		query := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(queryValue(r, "q")), "@"))
		if !validMentionQuery(query) {
			return newHTTPError(http.StatusBadRequest)
		}
		// A stale, foreign or malformed reply ID is not an access grant.
		reply, _ := uuid.Parse(queryValue(r, "reply_to"))
		return result.search(db, account, article, strings.ToLower(query), reply)
	}
	return nil
}

// Add personal exclusions to this request's snapshot so discoverMention
// can reject a blocked actor as soon as WebFinger returns its ID.
func commentMentionBlocks(db *gorm.DB, account, author *model.Account) (*fediverseBlockList, error) {
	blocks, err := readFediverseBlocks(db)
	if err != nil {
		return nil, err
	}
	for _, ids := range [][]string{account.BlockedActors, account.MutedActors, author.BlockedActors} {
		for _, id := range ids {
			blocks.actors[blockActorKey(id)] = true
		}
	}
	return blocks, nil
}

func validCommentMentionHandle(handle string, blocks *fediverseBlockList) bool {
	if handle == "" || len(handle) > maxCommentMentionLength || articleHandle.FindString(handle) != handle {
		return false
	}
	_, port, _ := strings.Cut(handle, ":")
	return len(port) <= 5 && allowedMention(handle, blocks)
}

func remoteCommentCandidate(actor *model.RemoteActor, handle string, blocks *fediverseBlockList) *commentMentionCandidate {
	if !validCommentMentionHandle(handle, blocks) || !allowedMentionActor(actor.ID, blocks) || validateFetchURL(actor.ID) != nil || !trustedInboxes(actor) {
		return nil
	}
	contact := newComposeRecipient(actor)
	return &commentMentionCandidate{Handle: handle, Name: contact.Name, Avatar: contact.Avatar}
}

func resolveCommentMention(ctx context.Context, db *gorm.DB, account *model.Account, article *model.Article, slug, handle string) (*commentMentionCandidate, error) {
	blocks, err := commentMentionBlocks(db, account, &article.Author)
	if err != nil {
		return nil, err
	}
	if !validCommentMentionHandle(handle, blocks) {
		return nil, newHTTPError(http.StatusBadRequest)
	}
	if !allowFollowLookup(account.ID, time.Now()) {
		return nil, newHTTPError(http.StatusTooManyRequests)
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	handle = strings.ToLower(handle)
	actor, fetchErr, err := discoverMention(ctx, &model.ArticleMentionRetry{Handle: handle}, blocks)
	if err != nil {
		return nil, err
	}
	if retryDocumentFetch(fetchErr) {
		return nil, newHTTPError(http.StatusServiceUnavailable)
	}
	if actor == nil {
		return nil, nil
	}
	// A lookup can outlive a block, a demotion or a change of article. Do
	// not hold database locks across the network or publish a stale result.
	var current model.Account
	err = db.Take(&current, "id=? AND disabled_at IS NULL AND email_verified_at IS NOT NULL", account.ID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, newHTTPError(http.StatusForbidden)
	}
	if err != nil {
		return nil, err
	}
	latest, err := commentMentionArticle(db, &current, slug)
	if err != nil {
		return nil, err
	}
	if latest.ID != article.ID || !canMentionRemoteInArticle(&current, latest) {
		return nil, newHTTPError(http.StatusForbidden)
	}
	blocks, err = commentMentionBlocks(db, &current, &latest.Author)
	if err != nil {
		return nil, err
	}
	// A delegated WebFinger host need not be the actor document's host.
	candidate := remoteCommentCandidate(actor, handle, blocks)
	if candidate == nil {
		return nil, nil
	}
	// The verified actor, not the typed address, determines its relationship.
	err = db.Raw(articleDiscussion+`SELECT CASE
		WHEN EXISTS (SELECT 1 FROM visible_comments v JOIN comments c ON c.id = v.id
		             WHERE c.source = 'activitypub' AND c.account_id IS NULL AND c.remote_author_url = ?) THEN 'participant'
		WHEN ? AND EXISTS (SELECT 1 FROM followed_sources WHERE account_id = ? AND target = ?
		                   AND kind = 'fediverse' AND state = 'active') THEN 'following'
		ELSE '' END`, latest.ID, actor.ID, isFederated(&current), current.ID, actor.ID).Row().Scan(&candidate.Role)
	return candidate, err
}
