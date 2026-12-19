package router

import (
	"errors"
	"net/http"
	"strings"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func featuredPosts(w http.ResponseWriter, r *http.Request, account *model.Account) error {
	items := []string{}
	if isFederated(account) {
		var posts []model.Article
		if err := solitudes.System.DB.WithContext(r.Context()).Select("id,federation_generation").Where("author_id=? AND pinned AND visibility='public' AND template_id=?", account.ID, solitudes.ArticleTemplateID).Order("created_at DESC,id DESC").Find(&posts).Error; err != nil {
			return outboxUnavailable(w)
		}
		for i := range posts {
			items = append(items, articleObjectIDOf(&posts[i]))
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	return writeActivityJSON(w, 200, withContext(map[string]any{"id": actorID(account.ID) + "/featured", "type": "OrderedCollection", "totalItems": len(items), "orderedItems": items}))
}

// Only objects retrievable by an anonymous ActivityPub client belong in the
// collection. Thread counts must not reveal private messages or held replies.
func publicReplies(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	id, generation := routeParam(r, "id"), routeParam(r, "generation")
	var article *model.Article
	var parent *model.Comment
	var err error
	var root string
	status := 200
	q := publicCommentRows(solitudes.System.DB.WithContext(r.Context()))
	if strings.HasPrefix(r.URL.Path, "/ap/articles/") {
		article, err = publicFederatedArticle(id)
		if err == nil {
			status = generationStatus(generation, article)
			root = articleObjectIDOf(article)
		}
		q = q.Where("comments.article_id=? AND comments.reply_to IS NULL", id)
	} else {
		parent, article, err = federatedComment(id, false)
		if err == nil {
			if parent.Private || parent.DirectTo != "" {
				return writeStatus(w, 404)
			}
			status = generationStatus(generation, article, parent)
			root = publishedCommentID(parent, article)
		}
		q = q.Where("comments.reply_to=?", id)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return writeStatus(w, 404)
	}
	if err != nil {
		return outboxUnavailable(w)
	}
	if status != 200 {
		return writeStatus(w, status)
	}
	root += "/replies"
	q = q.Where(`(comments.source='activitypub' AND comments.remote_id IS NOT NULL AND comments.remote_id<>'') OR
 (comments.source='' AND NOT comments.local_only AND comments.direct_to='' AND EXISTS(SELECT 1 FROM accounts a
 WHERE a.id=comments.account_id AND a.disabled_at IS NULL AND coalesce(a.username,'')<>''
 AND (a.role IN ('admin','editor') OR (comments.reader_reply AND comments.article_id IS NOT NULL AND a.role='user'
 AND a.reader_identity AND a.email_verified_at IS NOT NULL AND a.federation_paused_at IS NULL))))`)
	var total int64
	if err := q.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return outboxUnavailable(w)
	}
	result := map[string]any{"id": root, "type": "OrderedCollection", "totalItems": total}
	if r.URL.Query().Has("before") {
		cursor := r.URL.Query().Get("before")
		t, uid, ok := parseOutboxCursor(cursor)
		if !ok {
			return writeStatus(w, 400)
		}
		q = q.Where("(comments.created_at,comments.id)<(?,?)", t, uid)
		result = map[string]any{"id": root + "?before=" + cursor, "type": "OrderedCollectionPage", "partOf": root}
	}
	var rows []model.Comment
	if err := q.Order("comments.created_at DESC, comments.id DESC").Limit(outboxPageSize + 1).Find(&rows).Error; err != nil {
		return outboxUnavailable(w)
	}
	items := []string{}
	for i := range rows {
		c := &rows[i]
		if i == outboxPageSize {
			last := rows[i-1]
			result["next"] = root + "?before=" + outboxCursor(&model.Article{ID: last.ID, CreatedAt: last.CreatedAt})
			break
		}
		if c.Source == "activitypub" {
			items = append(items, *c.RemoteID)
		} else {
			items = append(items, publishedCommentID(c, article))
		}
	}
	result["orderedItems"] = items
	return writeActivityJSON(w, 200, withContext(result))
}
