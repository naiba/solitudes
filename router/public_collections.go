package router

import (
	"errors"
	"net/http"
	"net/url"
	"path"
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
	kind := path.Base(r.URL.Path)
	id, generation := routeParam(r, "id"), routeParam(r, "generation")
	var article *model.Article
	var parent *model.Comment
	var err error
	var root string
	status := 200
	db := solitudes.System.DB.WithContext(r.Context())
	var q *gorm.DB
	if strings.HasPrefix(r.URL.Path, "/ap/articles/") {
		article, err = publicFederatedArticle(id)
		if err == nil {
			status = generationStatus(generation, article)
			root = articleObjectIDOf(article)
		}
		q = publicArticleReplyRows(db, id, kind == "context")
	} else {
		parent, article, err = federatedComment(id, false)
		if err == nil {
			if parent.Private || parent.DirectTo != "" {
				return writeStatus(w, 404)
			}
			status = generationStatus(generation, article, parent)
			root = publishedCommentID(parent, article)
		}
		q = publicReplyRows(db).Where("comments.reply_to=?", id)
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
	if kind == "likes" || kind == "shares" {
		obj := map[string]any{"id": root}
		if parent == nil {
			// PostgreSQL normalizes UUIDs, including uppercase request paths.
			err = addInteractionTotals(db, map[string]map[string]any{article.ID: obj})
		} else {
			err = addCommentCollections(db, parent, article, obj)
		}
		if err != nil || obj[kind] == nil {
			return outboxUnavailable(w)
		}
		return writeActivityJSON(w, 200, withContext(obj[kind].(map[string]any)))
	}
	if kind == "context" && parent != nil {
		return writeStatus(w, 404)
	}
	root += "/" + kind
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["before"]) > 1 {
		return writeStatus(w, 400)
	}
	var total int64
	if err := q.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return outboxUnavailable(w)
	}
	result := map[string]any{"id": root, "type": "OrderedCollection", "totalItems": total}
	if query.Has("before") {
		cursor := query.Get("before")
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
	if kind == "context" {
		// Include the root once. A direct replies page and the conversation
		// share moderation checks, but only the latter includes descendants.
		if !query.Has("before") {
			page := map[string]any{"type": "CollectionPage", "partOf": root, "items": append([]string{articleObjectIDOf(article)}, items...)}
			if next := result["next"]; next != nil {
				page["next"] = next
			}
			result = map[string]any{"id": root, "type": "Collection", "attributedTo": actorID(article.Author.ID), "totalItems": total + 1, "first": page}
		} else {
			result["type"] = "CollectionPage"
			result["items"] = items
		}
	} else {
		result["orderedItems"] = items
	}
	return writeActivityJSON(w, 200, withContext(result))
}

// Match commentPublisher for a public comment and its immediate parent.
const localCommentPublisher = `NOT comments.local_only AND EXISTS (
 SELECT 1 FROM accounts a WHERE a.id=comments.account_id AND a.disabled_at IS NULL AND coalesce(a.username,'')<>''
 AND (a.role IN ('admin','editor') OR (comments.reader_reply AND a.role='user' AND a.reader_identity AND a.email_verified_at IS NOT NULL))
 AND (NOT comments.reader_reply OR (comments.article_id IS NOT NULL AND comments.remote_post_id IS NULL AND a.federation_paused_at IS NULL))
)`

const publicReplyIdentity = `comments.direct_to='' AND (
 (comments.source='activitypub' AND comments.remote_id IS NOT NULL AND comments.remote_id<>'')
 OR (comments.source='' AND ` + localCommentPublisher + `))`

func publicReplyRows(db *gorm.DB) *gorm.DB {
	return publicCommentRows(db).Where(publicReplyIdentity)
}

func publicArticleReplyRows(db *gorm.DB, articleID string, includeDescendants bool) *gorm.DB {
	// Establish visibility before resolving the published target. A hidden
	// ancestor hides the branch even if it has no federated identity.
	q := db.Model(&model.Comment{}).Where("comments.article_id=?", articleID).
		Where(`comments.id IN (WITH RECURSIVE discussion_articles AS (SELECT id FROM articles WHERE id=?),
 `+model.VisibleArticleCommentsCTE+` SELECT id FROM visible_comments)`, articleID).
		Where(publicReplyIdentity)
	if includeDescendants {
		return q
	}
	// commentObject falls back to the article when the parent has neither
	// a remote ID nor a local publisher. Never retarget a remote server's Note.
	return q.Where(`comments.reply_to IS NULL OR (comments.source='' AND comments.reply_to IN (
 SELECT comments.id FROM comments WHERE comments.article_id=? AND comments.remote_id IS NULL
 AND NOT (`+localCommentPublisher+`)))`, articleID)
}
