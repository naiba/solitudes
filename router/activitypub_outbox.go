package router

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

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
	if err != nil || len(query["page"]) > 1 || len(query["before"])+len(query["after"]) > 1 {
		return writeStatus(w, http.StatusBadRequest)
	}
	// Count and page only the same author's public articles and short posts.
	posts := solitudes.System.DB.WithContext(r.Context()).Model(&model.Article{}).
		Where("author_id = ? AND visibility = ? AND template_id = ?", account.ID, model.VisibilityPublic, solitudes.ArticleTemplateID)
	if !isFederated(account) {
		// A suspended actor keeps its endpoints but publishes no history.
		posts = posts.Where("FALSE")
	}
	if !query.Has("page") && !query.Has("before") && !query.Has("after") {
		var total int64
		if err := posts.Count(&total).Error; err != nil {
			return outboxUnavailable(w)
		}
		return writeActivityJSON(w, http.StatusOK, withContext(map[string]any{
			"id": root, "type": "OrderedCollection", "totalItems": total, "first": first,
		}))
	}
	if query.Get("page") != "true" {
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
	if backwards {
		posts = posts.Order("created_at ASC, id ASC")
	} else {
		posts = posts.Order("created_at DESC, id DESC")
	}
	var articles []model.Article
	if err := posts.Limit(outboxPageSize + 1).Find(&articles).Error; err != nil {
		return outboxUnavailable(w)
	}
	more := len(articles) > outboxPageSize
	if more {
		articles = articles[:outboxPageSize]
	}
	if backwards {
		slices.Reverse(articles)
	}
	items := make([]map[string]any, 0, len(articles))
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
		items = append(items, articleCreateActivity(articleObject(post)))
	}
	page := map[string]any{
		"id": pageID, "type": "OrderedCollectionPage", "partOf": root, "first": first, "orderedItems": items,
	}
	if len(articles) > 0 {
		if backwards || more {
			page["next"] = first + "&before=" + outboxCursor(&articles[len(articles)-1])
		}
		if query.Has("before") || backwards && more {
			page["prev"] = first + "&after=" + outboxCursor(&articles[0])
		}
	}
	return writeActivityJSON(w, http.StatusOK, withQuoteContext(page))
}

func outboxUnavailable(w http.ResponseWriter) error {
	// A transient read error is not an empty history or a withdrawal.
	w.Header().Set("Retry-After", "60")
	return writeStatus(w, http.StatusServiceUnavailable)
}
