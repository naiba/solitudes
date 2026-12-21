package router

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

type remoteMetric struct {
	key, column string
	total       **int64
	observed    **time.Time
}

func remoteInteractionCounts(p *model.RemotePost) []remoteMetric {
	return []remoteMetric{
		{"likes", "like_count", &p.LikeCount, &p.LikeCountAt},
		{"shares", "share_count", &p.ShareCount, &p.ShareCountAt},
		{"replies", "reply_count", &p.ReplyCount, &p.ReplyCountAt},
		{"quotes", "quote_count", &p.QuoteCount, &p.QuoteCountAt},
	}
}

func observeCounts(p *model.RemotePost, doc activitypub.Object, at time.Time) {
	for _, m := range remoteInteractionCounts(p) {
		if n := collectionCount(doc, m.key); n != nil {
			*m.total = n
			*m.observed = &at
		}
	}
}

func staleCounts(p *model.RemotePost, now time.Time) bool {
	for _, m := range remoteInteractionCounts(p) {
		if *m.total != nil && (*m.observed == nil || now.Sub(**m.observed) >= threadFetchCooldown) {
			return true
		}
	}
	return false
}

// A slow lookup for the same revision must not overwrite a later lookup.
// Omitted fields keep their own observation times, including known zeroes.
func applyCounts(stored, p *model.RemotePost, changes map[string]any, clocks map[string]*time.Time) {
	prev := remoteInteractionCounts(stored)
	rev := p.RemoteUpdatedAt
	older := func(t *time.Time) bool { return t != nil && (rev == nil || rev.Before(*t)) }
	for i, m := range remoteInteractionCounts(p) {
		if *m.total == nil || older(stored.RemoteUpdatedAt) || older(clocks[m.column]) {
			continue
		}
		if at := *prev[i].observed; at != nil && *m.observed != nil && at.After(**m.observed) {
			continue
		}
		changes[m.column] = **m.total
		if *m.observed != nil {
			changes[m.column+"_at"] = **m.observed
		}
		if rev != nil {
			clocks[m.column] = rev
		}
	}
}

func storeObservedCounts(db *gorm.DB, p *model.RemotePost, doc activitypub.Object, started time.Time) error {
	if doc.String("id") != p.ObjectID || activitypub.ID(doc["attributedTo"]) != p.AuthorID || !doc.IsPublic() {
		return nil
	}
	incoming := model.RemotePost{RemoteUpdatedAt: remoteRevision(doc)}
	observeCounts(&incoming, doc, started)
	if incoming.LikeCount == nil && incoming.ShareCount == nil && incoming.ReplyCount == nil && incoming.QuoteCount == nil {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var stored model.RemotePost
		err := tx.Clauses(lockForUpdate).Take(&stored, "id=? AND object_id=? AND author_id=? AND visibility='public' AND deleted_at IS NULL", p.ID, p.ObjectID, p.AuthorID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		changes := map[string]any{}
		clocks := maps.Clone(stored.DisplayRevisions)
		if clocks == nil {
			clocks = map[string]*time.Time{"initial": stored.RemoteUpdatedAt}
		}
		applyCounts(&stored, &incoming, changes, clocks)
		if len(changes) == 0 {
			return nil
		}
		if incoming.RemoteUpdatedAt != nil {
			data, err := json.Marshal(clocks)
			if err != nil {
				return err
			}
			changes["display_revisions"] = string(data)
		}
		return tx.Model(&stored).Updates(changes).Error
	})
}

// Collection links are supplied by another server. Keep the origin, request
// budget and visited set fixed even for nested pages and individual items.
type collectionReader struct {
	ctx        context.Context
	origin     string
	remaining  int
	seen       map[string]bool
	incomplete bool
}

func newCollectionReader(ctx context.Context, origin string, budget int) *collectionReader {
	return &collectionReader{ctx: ctx, origin: origin, remaining: budget, seen: map[string]bool{}}
}

func (c *collectionReader) fetch(id string) activitypub.Object {
	if id == "" || c.seen[id] {
		return nil
	}
	if c.remaining <= 0 || c.ctx.Err() != nil || !sameHost(c.origin, id) || validateFetchURL(id) != nil {
		c.incomplete = true
		return nil
	}
	c.remaining--
	c.seen[id] = true
	doc, _, err := signedFetch(c.ctx, id)
	if err != nil || doc.String("id") != id {
		c.incomplete = true
		return nil
	}
	return doc
}

func publicCollection(origin string, doc activitypub.Object) bool {
	if doc == nil || doc.HasAudience() && !doc.IsPublic() {
		return false
	}
	if id := activitypub.ID(doc); id != "" && !sameHost(origin, id) {
		return false
	}
	switch doc.Type() {
	case "Collection", "OrderedCollection", "CollectionPage", "OrderedCollectionPage":
		return true
	}
	return false
}

func (c *collectionReader) collection(value any) activitypub.Object {
	var doc activitypub.Object
	if embedded, ok := value.(map[string]any); ok {
		doc = embedded
	} else if obj, ok := value.(activitypub.Object); ok {
		doc = obj
	}
	id := activitypub.ID(value)
	if id != "" && !sameHost(c.origin, id) || doc.HasAudience() && !doc.IsPublic() {
		c.incomplete = true
		return nil
	}
	// An object with just a type and an ID can be a reference. Do not
	// follow an arbitrary non-collection object carrying the same fields.
	if doc == nil || doc.Type() == "Link" || len(doc) == 1 ||
		(id != "" && publicCollection(c.origin, doc) && doc["totalItems"] == nil && doc["first"] == nil && doc["items"] == nil && doc["orderedItems"] == nil) {
		doc = c.fetch(id)
	}
	if !publicCollection(c.origin, doc) {
		c.incomplete = true
		return nil
	}
	return doc
}

func (c *collectionReader) totals(doc activitypub.Object) {
	for _, m := range remoteInteractionCounts(&model.RemotePost{}) {
		if value := doc[m.key]; value != nil && collectionCount(doc, m.key) == nil {
			if coll := c.collection(value); coll != nil {
				doc[m.key] = map[string]any(coll)
			}
		}
	}
}

func (c *collectionReader) items(value any, limit int) []any {
	root := activitypub.ID(value)
	var items []any
	for i := 0; value != nil && i < 4; i++ {
		page := c.collection(value)
		if page == nil {
			break
		}
		// A summary can link to a richer collection. Resolve it only when
		// members were requested, never during a count-only refresh.
		if i == 0 && root != "" && !c.seen[root] && page["items"] == nil && page["orderedItems"] == nil && page["first"] == nil && page["next"] == nil {
			if n, ok := page["totalItems"].(float64); ok && n > 0 {
				page = c.collection(root)
				if page == nil {
					break
				}
			}
		}
		if parent := activitypub.ID(page["partOf"]); parent != "" && parent != root {
			c.incomplete = true
			break
		}
		list, ok := page["orderedItems"].([]any)
		if !ok {
			list, _ = page["items"].([]any)
		}
		for _, entry := range list {
			if len(items) == limit {
				c.incomplete = true
				return items
			}
			items = append(items, entry)
		}
		value = page["next"]
		if i == 0 && value == nil && len(items) == 0 {
			value = page["first"]
		}
	}
	if value != nil {
		c.incomplete = true
	}
	return items
}
