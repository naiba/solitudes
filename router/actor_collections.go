package router

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func relationshipCollection(w http.ResponseWriter, r *http.Request, a *model.Account, kind string) error {
	root := actorID(a.ID) + "/" + kind
	db := solitudes.System.DB.WithContext(r.Context())
	q := db.Model(&model.FediverseFollower{}).Where("account_id=? AND NOT pending", a.ID)
	field := "actor_id"
	if kind == "following" {
		q = db.Model(&model.FollowedSource{}).Where("account_id=? AND kind=? AND state=?", a.ID, model.FollowKindFediverse, model.FollowStateActive)
		field = "target"
	}
	var count int64
	if err := q.Count(&count).Error; err != nil {
		return outboxUnavailable(w)
	}
	doc := map[string]any{"id": root, "type": "OrderedCollection", "totalItems": count}
	if a.PublicFollows && isFederated(a) && a.FederationPausedAt == nil {
		link := func(n int) string { return root + "?page=" + strconv.Itoa(n) }
		doc["first"] = link(1)
		if r.URL.Query().Has("page") {
			page, _, ok := listWindow(r)
			if !ok || r.URL.Query().Has("limit") {
				return writeStatus(w, 400)
			}
			ids := []string{}
			if err := q.Order("created_at DESC,"+field).Offset((page-1)*outboxPageSize).Limit(outboxPageSize+1).Pluck(field, &ids).Error; err != nil {
				return outboxUnavailable(w)
			}
			doc = map[string]any{"id": link(page), "type": "OrderedCollectionPage", "partOf": root, "orderedItems": ids[:min(len(ids), outboxPageSize)]}
			if len(ids) > outboxPageSize {
				doc["next"] = link(page + 1)
			}
			if page > 1 {
				doc["prev"] = link(page - 1)
			}
		}
	}
	return writeActivityJSON(w, 200, withContext(doc))
}

// Store stable account IDs so a rename cannot silently change the selection.
// The recommended author's visibility and permission are checked on every read.
func configureRecommendations(r *http.Request, a *model.Account) error {
	a.FeaturedTags = nil
	a.FeaturedAccounts = nil
	db := solitudes.System.DB.WithContext(r.Context())
	for _, v := range strings.Split(formValue(r, "featured_tags"), ",") {
		tag := strings.TrimPrefix(strings.TrimSpace(v), "#")
		if tag == "" || slices.Contains(a.FeaturedTags, tag) {
			continue
		}
		if !validLibraryText(tag, 100) || len(a.FeaturedTags) >= 10 || strings.ContainsAny(tag, "/?#\\") || tag == "." || tag == ".." {
			return newHTTPError(400)
		}
		a.FeaturedTags = append(a.FeaturedTags, tag)
	}
	for _, v := range strings.Split(formValue(r, "featured_accounts"), ",") {
		handle := strings.TrimPrefix(strings.TrimSpace(v), "@")
		if handle == "" {
			continue
		}
		var other model.Account
		err := accountByHandle(db, &other, handle)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(400)
		}
		if err != nil {
			return err
		}
		if other.ID == a.ID || !isFederated(&other) || len(a.FeaturedAccounts) >= 20 {
			return newHTTPError(400)
		}
		if !slices.Contains(a.FeaturedAccounts, other.ID) {
			a.FeaturedAccounts = append(a.FeaturedAccounts, other.ID)
		}
	}
	return nil
}

func recommendationTerms() map[string]any {
	const fep = "https://w3id.org/fep/7aa9#"
	const toot = "http://joinmastodon.org/ns#"
	terms := map[string]any{"Hashtag": "as:Hashtag", "FeaturedCollection": fep + "FeaturedCollection", "FeaturedItem": fep + "FeaturedItem", "FeatureAuthorization": fep + "FeatureAuthorization"}
	for key, ns := range map[string]string{"featured": toot, "featuredTags": toot, "featuredCollections": fep, "featuredObject": fep, "featureAuthorization": fep, "interactionTarget": "https://gotosocial.org/ns#", "interactingObject": "https://gotosocial.org/ns#"} {
		terms[key] = map[string]string{"@id": ns + key, "@type": "@id"}
	}
	return terms
}

func featuredAuthors(db *gorm.DB, a *model.Account) ([]model.Account, error) {
	var authors []model.Account
	if len(a.FeaturedAccounts) == 0 || !isFederated(a) || a.FederationPausedAt != nil {
		return nil, nil
	}
	// A saved recommendation must not bypass the reader directory's visibility rules.
	err := eligibleReaders(db).Where("id IN ? AND allow_featuring AND federation_paused_at IS NULL AND role IN ('admin','editor') AND coalesce(username,'')<>''", []string(a.FeaturedAccounts)).Order("id").Find(&authors).Error
	return authors, err
}

func featuredItem(root string, m *model.Account) map[string]any {
	id := root + "/" + m.ID
	return map[string]any{"id": id, "type": "FeaturedItem", "featuredObject": actorID(m.ID), "featureAuthorization": id + "/authorization"}
}

func featureReference(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	a, err := actorAccountByID(routeParam(r, "id"))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return writeStatus(w, 404)
	}
	if err != nil {
		return outboxUnavailable(w)
	}
	members, err := featuredAuthors(solitudes.System.DB.WithContext(r.Context()), a)
	if err != nil {
		return outboxUnavailable(w)
	}
	root := actorID(a.ID) + "/recommendations"
	for i := range members {
		if members[i].ID != routeParam(r, "member") {
			continue
		}
		doc := featuredItem(root, &members[i])
		if strings.HasSuffix(r.URL.Path, "/authorization") {
			doc = map[string]any{"id": doc["featureAuthorization"], "type": "FeatureAuthorization", "interactionTarget": doc["featuredObject"], "interactingObject": root}
		}
		doc["@context"] = []any{"https://www.w3.org/ns/activitystreams", recommendationTerms()}
		return writeActivityJSON(w, 200, doc)
	}
	return writeStatus(w, 404)
}

func recommendations(w http.ResponseWriter, r *http.Request, a *model.Account, kind string) error {
	if !isFederated(a) || a.FederationPausedAt != nil {
		return writeStatus(w, 404)
	}
	base := actorID(a.ID)
	db := solitudes.System.DB.WithContext(r.Context())
	doc := map[string]any{"id": base + "/" + kind, "type": "Collection"}
	items := []any{}
	if kind == "featuredTags" {
		// Tags vanish immediately with the last public post carrying them.
		if len(a.FeaturedTags) > 0 {
			var tags []string
			if err := db.Raw("SELECT DISTINCT tag FROM articles CROSS JOIN LATERAL unnest(tags) tag WHERE author_id=? AND template_id=? AND visibility='public' AND tag IN ? ORDER BY tag", a.ID, solitudes.ArticleTemplateID, []string(a.FeaturedTags)).Scan(&tags).Error; err != nil {
				return outboxUnavailable(w)
			}
			for _, tag := range tags {
				items = append(items, map[string]any{"type": "Hashtag", "name": "#" + strings.ReplaceAll(tag, " ", ""), "href": publicBaseURL() + "/tags/" + url.PathEscape(tag) + "/"})
			}
		}
		doc["items"], doc["totalItems"] = items, len(items)
	} else {
		members, err := featuredAuthors(db, a)
		if err != nil {
			return outboxUnavailable(w)
		}
		root := base + "/recommendations"
		if len(members) > 0 {
			for i := range members {
				items = append(items, featuredItem(root, &members[i]))
			}
			collection := map[string]any{"type": "FeaturedCollection", "id": root, "name": a.Nickname, "url": profileURL(a), "attributedTo": base, "updated": a.UpdatedAt.UTC().Format(time.RFC3339), "totalItems": len(items), "orderedItems": items}
			if kind == "recommendations" {
				doc = collection
			} else {
				doc["totalItems"] = 1
				doc["first"] = map[string]any{"type": "CollectionPage", "partOf": doc["id"], "items": []any{collection}}
			}
		} else if kind == "recommendations" {
			return writeStatus(w, 404)
		} else {
			doc["totalItems"] = 0
			doc["items"] = items
		}
	}
	doc["@context"] = []any{"https://www.w3.org/ns/activitystreams", recommendationTerms()}
	return writeActivityJSON(w, 200, doc)
}
