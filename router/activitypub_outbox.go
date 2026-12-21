package router

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

const outboxPageSize = 20

// Create identifies the publication, not the current revision or a delivery
// attempt. Republication after withdrawal already has a new object ID.
func articleCreateActivity(object map[string]any) map[string]any {
	return map[string]any{
		"id":        object["id"].(string) + "/activity",
		"type":      "Create",
		"actor":     object["attributedTo"],
		"published": object["published"],
		"to":        object["to"],
		"cc":        object["cc"],
		"object":    object,
	}
}

// Keyset pagination keeps equal timestamps ordered, even when the post at
// the boundary disappears. A cursor grants no access to the boundary row.
func outboxCursor(post *model.Article) string {
	return strconv.FormatInt(post.CreatedAt.UnixMicro(), 10) + "_" + post.ID
}

func parseOutboxCursor(cursor string) (time.Time, string, bool) {
	stamp, id, ok := strings.Cut(cursor, "_")
	micros, err := strconv.ParseInt(stamp, 10, 64)
	parsed, parseErr := uuid.Parse(id)
	if !ok || err != nil || parseErr != nil || parsed.String() != id || strconv.FormatInt(micros, 10) != stamp {
		return time.Time{}, "", false
	}
	created := time.UnixMicro(micros).UTC()
	return created, id, created.Year() >= 1 && created.Year() <= 9999
}

// The outbox is a public view of current posts. Queue payloads can be old,
// restricted or addressed privately and must never be used as an archive.
func publicOutbox(w http.ResponseWriter, r *http.Request, account *model.Account) error {
	w.Header().Set("Cache-Control", "no-store")
	root := actorID(account.ID) + "/outbox"
	first := root + "?page=true"
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["page"]) > 1 || len(query["before"])+len(query["after"])+len(query["last"]) > 1 {
		return writeStatus(w, http.StatusBadRequest)
	}
	db := solitudes.System.DB.WithContext(r.Context())
	posts := outboxEvents(db, account)
	if !isFederated(account) {
		// A suspended actor keeps its endpoints but publishes no history.
		posts = posts.Where("FALSE")
	}
	if !query.Has("last") && !query.Has("page") && !query.Has("before") && !query.Has("after") {
		var total int64
		if err := posts.Count(&total).Error; err != nil {
			return outboxUnavailable(w)
		}
		return writeActivityJSON(w, http.StatusOK, withContext(map[string]any{
			"id": root, "type": "OrderedCollection", "totalItems": total, "first": first, "last": first + "&last=true",
		}))
	}
	if query.Get("page") != "true" || query.Has("last") && query.Get("last") != "true" {
		return writeStatus(w, http.StatusBadRequest)
	}
	pageID := first
	backwards := query.Has("after")
	if backwards || query.Has("before") {
		direction := "before"
		if backwards {
			direction = "after"
		}
		cursor := query.Get(direction)
		created, id, ok := parseOutboxCursor(cursor)
		if !ok {
			return writeStatus(w, http.StatusBadRequest)
		}
		pageID += "&" + direction + "=" + cursor
		if backwards {
			posts = posts.Where("(created_at,id) > (?,?)", created, id)
		} else {
			posts = posts.Where("(created_at,id) < (?,?)", created, id)
		}
	}
	if query.Has("last") {
		pageID += "&last=true"
		backwards = true
	}
	if backwards {
		posts = posts.Order("created_at ASC, id ASC")
	} else {
		posts = posts.Order("created_at DESC, id DESC")
	}
	var events []outboxEvent
	if err := posts.Limit(outboxPageSize + 1).Find(&events).Error; err != nil {
		return outboxUnavailable(w)
	}
	more := len(events) > outboxPageSize
	if more {
		events = events[:outboxPageSize]
	}
	if backwards {
		slices.Reverse(events)
	}
	var ids []string
	for _, event := range events {
		if event.Kind == "article" {
			ids = append(ids, event.ID)
		}
	}
	var articles []model.Article
	if len(ids) > 0 {
		if err := db.Where("id IN ? AND author_id=? AND visibility='public' AND template_id=?", ids, account.ID, solitudes.ArticleTemplateID).Find(&articles).Error; err != nil {
			return outboxUnavailable(w)
		}
	}
	objects := make(map[string]map[string]any, len(articles))
	items := make([]map[string]any, 0, len(events))
	var blocks *fediverseBlockList
	for i := range articles {
		post := &articles[i]
		// The query is scoped to this author but does not preload Author.
		// A zero account would advertise public approval for manual quotes.
		post.Author = *account
		if len(post.FederationMentions) > 0 {
			if blocks == nil {
				blocks, err = readFediverseBlocks(solitudes.System.DB.WithContext(r.Context()))
				if err != nil {
					return outboxUnavailable(w)
				}
			}
			filterArticleMentions(post, blocks)
		}
		// articleObject filters fragments as anonymous before computing HTML,
		// summary, attachments and mentions, regardless of the viewer's session.
		objects[post.ID] = articleObject(post)
	}
	if err := addInteractionTotals(db, objects); err != nil {
		return outboxUnavailable(w)
	}
	for _, event := range events {
		switch event.Kind {
		case "article":
			if obj := objects[event.ID]; obj != nil {
				items = append(items, articleCreateActivity(obj))
			}
		case "comment":
			c, a, err := federatedComment(event.ID, false)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return outboxUnavailable(w)
			}
			if c.Private || c.DirectTo != "" || c.Account.ID != account.ID {
				continue
			}
			obj, err := commentObject(c, a)
			if err != nil || addCommentCollections(db, c, a, obj) != nil {
				return outboxUnavailable(w)
			}
			items = append(items, articleCreateActivity(obj))
		case "announce":
			share := model.RemoteReaction{ActivityID: event.ActivityID, Kind: model.ReactionAnnounce, AccountID: account.ID, CreatedAt: event.CreatedAt}
			items = append(items, reactionActivity(&share, &model.RemotePost{ObjectID: event.Target, AuthorID: event.Actor}))
		}
	}
	page := map[string]any{
		"id": pageID, "type": "OrderedCollectionPage", "partOf": root, "first": first, "orderedItems": items,
	}
	if len(events) > 0 {
		if backwards && !query.Has("last") || !backwards && more {
			page["next"] = first + "&before=" + events[len(events)-1].cursor()
		}
		if query.Has("before") || backwards && more {
			page["prev"] = first + "&after=" + events[0].cursor()
		}
	}
	return writeActivityJSON(w, http.StatusOK, withQuoteContext(page))
}

func outboxUnavailable(w http.ResponseWriter) error {
	// A transient read error is not an empty history or a withdrawal.
	w.Header().Set("Retry-After", "60")
	return writeStatus(w, http.StatusServiceUnavailable)
}

type outboxEvent struct {
	ID, Kind, ActivityID, Target, Actor string
	CreatedAt                           time.Time
}

func (e outboxEvent) cursor() string {
	return outboxCursor(&model.Article{ID: e.ID, CreatedAt: e.CreatedAt})
}

// Paginate after the union. The relation contains only public activity
// identities. Its membership is re-evaluated on every page, including last.
func outboxEvents(db *gorm.DB, account *model.Account) *gorm.DB {
	articles := db.Model(&model.Article{}).Select("id,created_at,'article' AS kind,'' AS activity_id,'' AS target,'' AS actor").
		Where("author_id=? AND visibility='public' AND template_id=?", account.ID, solitudes.ArticleTemplateID)
	replies := publicReplyRows(db).Select("comments.id,comments.created_at,'comment','','',''").
		Joins("LEFT JOIN articles p ON p.id=comments.article_id LEFT JOIN remote_posts rp ON rp.id=comments.remote_post_id").
		Where("comments.source='' AND comments.account_id=?", account.ID).
		Where("(p.visibility='public' AND p.template_id=?) OR (rp.visibility='public' AND NOT "+hiddenPostBranch("comments.remote_post_id")+")", solitudes.ArticleTemplateID)
	shares := db.Table("article_actions s").Select("s.id,s.created_at,'announce',s.activity_id,s.target,?||p.author_id::text", actorID("")).
		Joins("JOIN articles p ON p.id=s.article_id JOIN accounts a ON a.id=p.author_id").
		Where("s.account_id=? AND s.kind='announce' AND s.activity_id<>'' AND p.visibility='public' AND p.template_id=?", account.ID, solitudes.ArticleTemplateID).
		Where("a.disabled_at IS NULL AND a.federation_paused_at IS NULL AND a.role IN ('editor','admin') AND coalesce(a.username,'')<>''").
		Where("s.target=?||p.id::text||CASE WHEN p.federation_generation=0 THEN '' ELSE '/g'||p.federation_generation::text END", articleObjectID(""))
	commentShares := publicReplyRows(db).Select("s.id,s.created_at,'announce',s.source,s.target,?||comments.account_id::text", actorID("")).
		Joins("JOIN comment_reactions s ON s.comment_id=comments.id JOIN articles a ON a.id=comments.article_id JOIN accounts owner ON owner.id=a.author_id JOIN accounts writer ON writer.id=comments.account_id JOIN accounts sharer ON sharer.id=s.account_id").
		Where("s.account_id=? AND s.kind='announce' AND s.source<>'' AND NOT s.held_while_closed AND comments.source='' AND comments.remote_post_id IS NULL", account.ID).
		Where("a.visibility='public' AND a.template_id=? AND owner.disabled_at IS NULL AND owner.federation_paused_at IS NULL AND owner.role IN ('editor','admin') AND coalesce(owner.username,'')<>'' AND writer.federation_paused_at IS NULL", solitudes.ArticleTemplateID).
		Where("NOT coalesce(?=ANY(owner.blocked_actors),false) AND NOT coalesce(?=ANY(writer.blocked_actors),false)", actorID(account.ID), actorID(account.ID)).
		Where("NOT coalesce((?||owner.id::text)=ANY(sharer.blocked_actors),false) AND NOT coalesce((?||writer.id::text)=ANY(sharer.blocked_actors),false)", actorID(""), actorID("")).
		Where("s.target=?||"+commentObjectSuffix, commentObjectID(""))
	remote := db.Table("remote_reactions s").Select("s.id,s.created_at,'announce',s.activity_id,p.object_id,p.author_id").
		Joins("JOIN remote_posts p ON p.id=s.post_id").
		Where("s.account_id=? AND s.kind='announce' AND s.activity_id<>'' AND p.visibility='public' AND p.deleted_at IS NULL AND p.kind=?", account.ID, model.FollowKindFediverse).
		Where("NOT " + hiddenPostBranch("p.id"))
	return db.Model(&model.Article{}).Table("(? UNION ALL ? UNION ALL ? UNION ALL ? UNION ALL ?) AS articles", articles, replies, shares, commentShares, remote).Select("*")
}
