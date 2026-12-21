package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/usercontent"
)

// A preview grants neither a subscription origin nor access to an audience.
// Only a member's accepted actor follows can be used as fetch targets.
func sourceHistory(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	id := routeParam(r, "id")
	if uuid.Validate(id) != nil {
		return writeStatus(w, 404)
	}
	db := solitudes.System.DB.WithContext(r.Context())
	var src model.FollowedSource
	q := db.Where("id=? AND account_id=? AND state=? AND kind=?", id, a.ID, model.FollowStateActive, model.FollowKindFediverse)
	if err := q.Take(&src).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		return writeStatus(w, 404)
	} else if err != nil {
		return err
	}
	blocks, err := readFediverseBlocks(db)
	if err != nil {
		return err
	}
	if personalBlock(a, src.Target) || blocks.actor(src.Target) || slices.Contains(a.MutedActors, src.Target) {
		return writeStatus(w, 404)
	}
	if !allowFollowLookup(a.ID, time.Now()) {
		return writeStatus(w, 429)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	reader := newCollectionReader(ctx, src.Target, 16)
	actor := reader.fetch(src.Target)
	data := viewData{"tab": "sources", "source": src, "federated": true}
	if !isActorDocument(actor) || actor["suspended"] == true {
		data["incomplete"] = true
		return followingRender(w, r, "admin/public_preview", followingTr(r).T("source_history"), data)
	}
	seen := map[string]bool{}
	author := model.RemoteActor{ID: src.Target, PreferredUsername: actor.String("preferredUsername"), Name: src.Name}
	for _, key := range []string{"featured", "outbox"} {
		var candidates []*model.RemotePost
		for _, item := range reader.items(actor[key], 40) {
			obj := reader.resolve(item)
			if obj.Type() == "Create" {
				if activitypub.ID(obj["actor"]) != src.Target || obj.HasAudience() && audienceOf(obj, &author) != model.AudiencePublic {
					continue
				}
				obj = reader.resolve(obj["object"])
			}
			if activitypub.ID(obj["attributedTo"]) != src.Target || !obj.IsPublic() || audienceOf(obj, &author) != model.AudiencePublic {
				continue
			}
			post, ok := readRemotePost(obj, &author)
			if !ok || seen[post.ObjectID] || blocks.url(post.ObjectID) {
				continue
			}
			candidates = append(candidates, post)
		}
		hidden, err := hiddenHistoryObjects(db, author.ID, candidates)
		if err != nil {
			return err
		}
		var entries []interactionMember
		for _, post := range candidates {
			if seen[post.ObjectID] || hidden[post.ObjectID] {
				continue
			}
			seen[post.ObjectID] = true
			title := firstNonEmpty(post.Summary, post.Title)
			if title == "" && !post.Sensitive {
				title = usercontent.RemoteText(post.Content)
			}
			address := firstNonEmpty(post.URL, post.ObjectID)
			if blocks.url(address) {
				continue
			}
			entries = append(entries, interactionMember{Label: firstNonEmpty(activitypub.HTMLToText(title, 180), address), Link: externalLink(address)})
			if len(entries) >= 20 {
				reader.incomplete = true
				break
			}
		}
		data[key] = entries
	}
	var active int64
	if err := db.Model(&model.FollowedSource{}).Joins("JOIN accounts owner ON owner.id=followed_sources.account_id").
		Where("followed_sources.id=? AND account_id=? AND target=? AND state=? AND kind=? AND NOT coalesce(target=ANY(owner.blocked_actors),false)", id, a.ID, src.Target, model.FollowStateActive, model.FollowKindFediverse).Count(&active).Error; err != nil {
		return err
	}
	if active == 0 {
		return writeStatus(w, 404)
	}
	data["incomplete"] = reader.incomplete
	return followingRender(w, r, "admin/public_preview", followingTr(r).T("source_history"), data)
}

// A historical page can predate a withdrawal or moderation. Check the
// whole bounded page together, including inbox-only replies with a hidden
// ancestor and comments whose parent publication is now restricted.
func hiddenHistoryObjects(db *gorm.DB, author string, posts []*model.RemotePost) (map[string]bool, error) {
	if len(posts) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(posts))
	keyToID := map[string]string{}
	var keys []string
	for _, p := range posts {
		ids = append(ids, p.ObjectID)
		for _, id := range []string{p.ObjectID, "post:" + p.ObjectID} {
			k := remoteObjectKey(author, id)
			keys = append(keys, k)
			keyToID[k] = p.ObjectID
		}
	}
	visible := publicCommentRows(db).Select("comments.id").
		Joins("LEFT JOIN articles a ON a.id=comments.article_id LEFT JOIN remote_posts parent ON parent.id=comments.remote_post_id").
		Where("comments.remote_id IN ? AND comments.direct_to=''", ids).
		Where("a.visibility='public' OR (parent.visibility='public' AND parent.deleted_at IS NULL AND NOT " + hiddenPostBranch("parent.id") + ")")
	var objects []string
	if err := db.Raw(`SELECT p.object_id FROM remote_posts p WHERE p.object_id IN ? AND (p.visibility<>'public' OR p.deleted_at IS NOT NULL OR `+hiddenPostBranch("p.id")+`)
		UNION ALL SELECT c.remote_id FROM comments c WHERE c.remote_id IN ? AND c.id NOT IN (?)
		UNION ALL SELECT key FROM remote_object_revocations WHERE key IN ?`, ids, ids, visible, keys).Scan(&objects).Error; err != nil {
		return nil, err
	}
	hidden := map[string]bool{}
	for _, id := range objects {
		if target, ok := keyToID[id]; ok {
			id = target
		}
		hidden[id] = true
	}
	return hidden, nil
}

func (c *collectionReader) resolve(value any) activitypub.Object {
	if doc, ok := value.(map[string]any); ok && doc["type"] != nil && doc["type"] != "Link" {
		return doc
	}
	return c.fetch(activitypub.ID(value))
}

type originalMetric struct {
	Title   string
	Total   *int64
	Stale   bool
	Members []interactionMember
}

// Mastodon publishes aggregate ActivityPub collections. Some instances
// additionally allow anonymous REST lookups. Verify the canonical URI and
// public audience before using the local status number or any account list.
func (c *collectionReader) restJSON(address string, dest any) bool {
	if c.remaining <= 0 || !sameHost(c.origin, address) || validateFetchURL(address) != nil {
		return false
	}
	c.remaining--
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, address, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", fediverseUserAgent())
	client := guardedFetch(remoteReadClient(c.ctx), false)
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return false
	}
	return json.NewDecoder(io.LimitReader(res.Body, maxActivityBytes)).Decode(dest) == nil
}

func (c *collectionReader) statusAPI(doc activitypub.Object) string {
	u, err := url.Parse(doc.String("id"))
	if err != nil || path.Base(path.Dir(u.Path)) != "statuses" {
		return ""
	}
	id := path.Base(u.Path)
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != id {
		return ""
	}
	base := u.Scheme + "://" + u.Host + "/api/v1/statuses/" + id
	var status activitypub.Object
	if !c.restJSON(base, &status) || status.String("uri") != doc.String("id") || status.String("id") != id || status.String("visibility") != "public" {
		return ""
	}
	for name, key := range map[string]string{"likes": "favourites_count", "shares": "reblogs_count", "replies": "replies_count", "quotes": "quotes_count"} {
		if collectionCount(doc, name) != nil || status[key] == nil {
			continue
		}
		coll := doc.Embedded(name)
		if !publicCollection(c.origin, coll) {
			coll = activitypub.Object{"type": "Collection"}
		}
		coll["totalItems"] = status[key]
		doc[name] = map[string]any(coll)
	}
	return base
}

func (c *collectionReader) members(doc activitypub.Object, key, api string, allowed func(string) bool) []interactionMember {
	var result []interactionMember
	seen := map[string]bool{}
	add := func(id, name string) {
		if seen[id] || !allowed(id) {
			return
		}
		seen[id] = true
		result = append(result, interactionMember{Label: firstNonEmpty(name, id), Link: externalLink(id)})
	}
	for _, raw := range c.items(doc[key], 40) {
		obj := c.resolve(raw)
		if obj == nil || obj.HasAudience() && !obj.IsPublic() {
			continue
		}
		switch key {
		case "likes", "shares":
			expected := "Like"
			if key == "shares" {
				expected = "Announce"
			}
			if obj.Type() == expected && activitypub.ID(obj["object"]) == doc.String("id") && obj.IsPublic() {
				add(activitypub.ID(obj["actor"]), "")
			} else if isActorDocument(obj) {
				add(obj.String("id"), obj.String("name"))
			}
		case "quotes":
			if obj.IsPublic() && activitypub.ID(obj["quote"]) == doc.String("id") {
				add(obj.String("id"), obj.String("name"))
			}
		}
	}
	if api == "" || len(result) > 0 {
		return result
	}
	suffix := map[string]string{"likes": "favourited_by", "shares": "reblogged_by", "quotes": "quotes"}[key]
	if suffix == "" {
		return result
	}
	if n := collectionCount(doc, key); n != nil && *n == 0 {
		return result
	}
	var rows []activitypub.Object
	if !c.restJSON(api+"/"+suffix+"?limit=40", &rows) {
		c.incomplete = true
		return result
	}
	for _, row := range rows[:min(40, len(rows))] {
		if key == "quotes" {
			if row.String("visibility") != "public" || !allowed(row.Embedded("account").String("url")) {
				continue
			}
			add(firstNonEmpty(row.String("url"), row.String("uri")), "")
		} else {
			if uri := row.String("uri"); uri != "" && !allowed(uri) {
				continue
			}
			add(row.String("url"), firstNonEmpty(row.String("display_name"), row.String("acct")))
		}
	}
	if len(rows) >= 40 {
		c.incomplete = true
	}
	return result
}

func originalInteractions(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	db := solitudes.System.DB.WithContext(r.Context())
	post, err := remotePostFor(db, a, routeParam(r, "id"))
	if err != nil {
		return err
	}
	if post.DeletedAt != nil || post.Visibility != model.AudiencePublic || post.Kind != model.FollowKindFediverse || !sameHost(post.ObjectID, post.AuthorID) {
		return writeStatus(w, 404)
	}
	blocks, err := readFediverseBlocks(db)
	if err != nil {
		return err
	}
	if blocks.actor(post.AuthorID) {
		return writeStatus(w, 404)
	}
	started := time.Now().UTC()
	if !allowFollowLookup(a.ID, started) {
		return writeStatus(w, 429)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	reader := newCollectionReader(ctx, post.ObjectID, 16)
	doc := reader.fetch(post.ObjectID)
	members := map[string][]interactionMember{}
	if doc != nil {
		if activitypub.ID(doc["attributedTo"]) != post.AuthorID || !followedObjectTypes[doc.Type()] || audienceOf(doc, &model.RemoteActor{ID: post.AuthorID}) != model.AudiencePublic {
			return writeStatus(w, 404)
		}
		reader.totals(doc)
		api := reader.statusAPI(doc)
		if err := storeObservedCounts(db, post, doc, started); err != nil {
			return err
		}
		for _, key := range []string{"likes", "shares", "quotes"} {
			members[key] = reader.members(doc, key, api, func(id string) bool {
				return validateFetchURL(id) == nil && !blocks.actor(id) && !personalBlock(a, id) && !slices.Contains(a.MutedActors, id)
			})
		}
	}
	current, err := remotePostFor(db, a, post.ID)
	if err != nil {
		return err
	}
	if current.ObjectID != post.ObjectID || current.AuthorID != post.AuthorID || current.Visibility != model.AudiencePublic || current.DeletedAt != nil {
		return writeStatus(w, 404)
	}
	data := viewData{"tab": "timeline", "federated": true, "original": current, "incomplete": reader.incomplete}
	var totals []originalMetric
	for _, m := range remoteInteractionCounts(current) {
		old := *m.total != nil && (*m.observed == nil || (*m.observed).Before(started.Truncate(time.Microsecond)))
		totals = append(totals, originalMetric{Title: "original_" + m.key, Total: *m.total, Stale: old, Members: members[m.key]})
	}
	known, err := replyCounts(db, a.ID, []string{current.ID})
	if err != nil {
		return err
	}
	data["metrics"], data["known"] = totals, known[current.ID]
	return followingRender(w, r, "admin/public_preview", followingTr(r).T("original_interactions"), data)
}
