package router

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

type interactionMember struct {
	ID    string `json:"id"`
	Label string `json:"display_name"`
	URL   string `json:"url"`
	Link  string `json:"-"`
}

// Page the union rather than two independently capped lists. Directory
// privacy affects membership, never the number of public reactions.
func reactionPage(db *gorm.DB, id string, comment bool, kind string, offset, limit int) ([]interactionMember, bool, error) {
	var rows []struct {
		ID, Label, URL string
		Username       *string
		Local          bool
	}
	local := "article_likes"
	if kind == "repost" {
		local = "article_actions"
	}
	query := "SELECT a.id::text AS id,a.nickname AS label,'' AS url,a.username,true AS local,r.created_at,r.id AS event FROM " + local + " r JOIN accounts a ON a.id=r.account_id WHERE r.article_id=? AND a.disabled_at IS NULL AND NOT a.directory_hidden"
	if kind == "repost" {
		query += " AND r.kind='announce'"
	}
	query += ` UNION ALL SELECT coalesce(nullif(remote_actor_id,''),id::text),author_name,coalesce(nullif(author_url,''),nullif(url,''),nullif(remote_actor_id,''),source),NULL,false,created_at,id
 FROM webmentions WHERE article_id=? AND type=? AND ` + visibleArticleReaction
	args := []any{id, id, kind}
	if comment {
		if kind == "repost" {
			kind = model.ReactionAnnounce
		}
		query = `SELECT DISTINCT ON (coalesce(a.id::text,r.remote_actor_id)) coalesce(a.id::text,r.remote_actor_id) AS id,coalesce(a.nickname,r.author_name) AS label,r.remote_actor_id AS url,a.username,r.account_id IS NOT NULL AS local,r.created_at,r.id AS event
 FROM comment_reactions r LEFT JOIN accounts a ON a.id=r.account_id WHERE r.comment_id=? AND r.kind=? AND NOT r.held_while_closed AND (r.account_id IS NULL OR (a.disabled_at IS NULL AND NOT a.directory_hidden)) ORDER BY coalesce(a.id::text,r.remote_actor_id),r.created_at,r.id`
		args = []any{id, kind}
	}
	err := db.Raw("SELECT * FROM ("+query+") members ORDER BY created_at DESC,event DESC OFFSET ? LIMIT ?", append(args, offset, limit+1)...).Scan(&rows).Error
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > limit
	members := make([]interactionMember, 0, min(len(rows), limit))
	for _, r := range rows[:min(len(rows), limit)] {
		m := interactionMember{ID: r.ID, Label: r.Label, URL: webURLOrEmpty(r.URL)}
		if r.Local {
			m.Link = profilePath(&model.Account{ID: r.ID, Username: r.Username})
			m.URL = publicBaseURL() + m.Link
		} else {
			m.Link = externalLink(m.URL)
		}
		if m.Label == "" {
			m.Label = m.URL
		}
		members = append(members, m)
	}
	return members, more, nil
}

func listWindow(r *http.Request) (int, int, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["page"]) > 1 || len(q["limit"]) > 1 {
		return 0, 0, false
	}
	page, limit := 1, outboxPageSize
	if q.Has("page") {
		page, err = strconv.Atoi(q.Get("page"))
		if err != nil || page < 1 || page > 1000000 {
			return 0, 0, false
		}
	}
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 80 {
			return 0, 0, false
		}
	}
	return page, limit, true
}

// This read-only status projection uses local UUIDs. Never serialize a
// database account or include the viewer's saves, reports or muted threads.
func publicStatus(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	id, list := routeParam(r, "id"), routeParam(r, "list")
	page, limit, ok := listWindow(r)
	if !ok {
		return writeStatus(w, 400)
	}
	// Always use the canonical key for lookups, aggregation and page links.
	parsed, err := uuid.Parse(id)
	if err != nil {
		return writeStatus(w, 404)
	}
	id = parsed.String()
	offset := (page - 1) * limit
	db := solitudes.System.DB.WithContext(r.Context())
	var a model.Article
	err = db.Preload("Author").Where("id=? AND visibility='public' AND template_id=?", id, solitudes.ArticleTemplateID).Take(&a).Error
	var c *model.Comment
	var parent *model.Article
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c, parent, err = federatedComment(id, false)
		if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && (c.Private || c.DirectTo != "") {
			return writeStatus(w, 404)
		}
	}
	if err != nil {
		return outboxUnavailable(w)
	}
	var quotes articleLikes
	if (list == "" || list == "quotes") && c == nil && isFederated(&a.Author) && a.Author.FederationPausedAt == nil {
		if err = quotes.quotePage(db, &a, offset, limit); err != nil {
			return outboxUnavailable(w)
		}
	}
	if (list == "" || list == "quotes") && c != nil && parent != nil && publicCommentTarget(parent, c, c.Account) {
		ref := publishedCommentID(c, parent)
		if err = readQuotePages(db, map[string]*model.Account{ref: c.Account}, map[string]*articleLikes{ref: &quotes}, offset, limit); err != nil {
			return outboxUnavailable(w)
		}
	}
	if list == "" {
		obj := map[string]any{"id": articleObjectIDOf(&a)}
		replies := publicReplyRows(db)
		if c == nil {
			err = addInteractionTotals(db, map[string]map[string]any{id: obj})
			replies = replies.Where("comments.article_id=? AND reply_to IS NULL", id)
		} else {
			obj["id"] = publishedCommentID(c, parent)
			err = addCommentCollections(db, c, parent, obj)
			replies = replies.Where("comments.reply_to=?", id)
		}
		var count int64
		if err != nil || obj["likes"] == nil || replies.Count(&count).Error != nil {
			return outboxUnavailable(w)
		}
		return writeJSON(w, 200, map[string]any{"id": id, "uri": obj["id"], "replies_count": count, "favourites_count": obj["likes"].(map[string]any)["totalItems"], "reblogs_count": obj["shares"].(map[string]any)["totalItems"], "quotes_count": quotes.QuoteCount})
	}
	var members []interactionMember
	var more bool
	switch list {
	case "quotes":
		members, more = quotes.Quotes, quotes.QuoteCount > offset+limit
	case "favourited_by", "reblogged_by":
		kind := "like"
		if list == "reblogged_by" {
			kind = "repost"
		}
		members, more, err = reactionPage(db, id, c != nil, kind, offset, limit)
		if err != nil {
			return outboxUnavailable(w)
		}
	default:
		return writeStatus(w, 404)
	}
	if members == nil {
		members = []interactionMember{}
	}
	links := func(page int, rel string) {
		w.Header().Add("Link", "<"+publicBaseURL()+"/api/v1/statuses/"+id+"/"+list+"?page="+strconv.Itoa(page)+"&limit="+strconv.Itoa(limit)+">; rel=\""+rel+"\"")
	}
	if more {
		links(page+1, "next")
	}
	if page > 1 {
		links(page-1, "prev")
	}
	return writeJSON(w, 200, members)
}
