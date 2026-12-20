package router

import (
	"encoding/json"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

type quoteRules struct {
	Automatic []string `json:"automatic,omitempty"`
	Manual    []string `json:"manual,omitempty"`
}

// Keep only audiences that can authorize a local actor. An absent policy
// gives no permission; an explicit empty one means the author declined.
func remoteQuotePolicy(obj activitypub.Object, author *model.RemoteActor) string {
	policy := obj.Embedded("interactionPolicy").Embedded("canQuote")
	if policy == nil {
		return ""
	}
	followers := firstNonEmpty(author.Followers, author.ID+"/followers")
	following := firstNonEmpty(author.Following, author.ID+"/following")
	audience := func(key string) []string {
		var permitted []string
		for _, id := range activitypub.IDs(policy[key]) {
			switch {
			case isPublicAudience(id):
				return []string{activitypub.PublicAudience}
			case id == followers:
				permitted = append(permitted, "followers")
			case id == following:
				permitted = append(permitted, "following")
			case strings.HasPrefix(id, actorID("")) && len(id) <= len(actorID(""))+36:
				permitted = append(permitted, id)
			}
			if len(permitted) > 64 {
				return nil
			}
		}
		return permitted
	}
	b, _ := json.Marshal(quoteRules{Automatic: audience("automaticApproval"), Manual: audience("manualApproval")})
	return string(b)
}

// The author's followers and following collections point in opposite
// directions. Only accepted relationships count in either collection.
type quoteRelationships struct {
	followedAuthors        []string
	authorsFollowingMember []string
}

func quoteMode(p *model.RemotePost, account string, rel quoteRelationships) string {
	if !quotable(p) {
		return ""
	}
	var policy quoteRules
	if json.Unmarshal([]byte(p.QuotePolicy), &policy) != nil {
		return "unknown"
	}
	allowed := func(ids []string) bool {
		return slices.Contains(ids, activitypub.PublicAudience) || slices.Contains(ids, actorID(account)) ||
			slices.Contains(ids, "followers") && slices.Contains(rel.followedAuthors, p.AuthorID) ||
			slices.Contains(ids, "following") && slices.Contains(rel.authorsFollowingMember, p.AuthorID)
	}
	if allowed(policy.Automatic) {
		return "automatic"
	}
	if allowed(policy.Manual) {
		return "manual"
	}
	return "denied"
}

func setQuoteModes(db *gorm.DB, account string, views []remotePostView) error {
	var authors, reverse []string
	var rel quoteRelationships
	for i := range views {
		p := &views[i].Post
		if strings.Contains(p.QuotePolicy, `"followers"`) {
			authors = append(authors, p.AuthorID)
		}
		if strings.Contains(p.QuotePolicy, `"following"`) {
			reverse = append(reverse, p.AuthorID)
		}
	}
	if len(authors) > 0 {
		if err := db.Model(&model.FollowedSource{}).Where("account_id=? AND target IN ? AND kind=? AND state=?", account, authors, model.FollowKindFediverse, model.FollowStateActive).Pluck("target", &rel.followedAuthors).Error; err != nil {
			return err
		}
	}
	if len(reverse) > 0 {
		if err := db.Model(&model.FediverseFollower{}).Where("account_id=? AND actor_id IN ? AND NOT pending", account, reverse).Pluck("actor_id", &rel.authorsFollowingMember).Error; err != nil {
			return err
		}
	}
	for i := range views {
		v := &views[i]
		v.QuoteMode = quoteMode(&v.Post, account, rel)
	}
	return nil
}

// Check once before discovery and again under the post and follow locks.
// A pending follow, a boost, or a revoked subscription grants no rights.
func checkQuote(db *gorm.DB, owner *model.Account, id string, expected *model.OutgoingQuote) (*model.RemotePost, error) {
	var p *model.RemotePost
	var err error
	if expected == nil {
		p, err = remotePostFor(db, owner, id)
	} else {
		p, err = lockReplyPost(db, owner, id, false)
	}
	if err != nil {
		return nil, err
	}
	if expected != nil && (expected.Quote != p.ObjectID || expected.QuoteAuthor != p.AuthorID) {
		return nil, newHTTPError(409)
	}
	if expected != nil {
		db = db.Clauses(clause.Locking{Strength: "SHARE"}).Session(&gorm.Session{})
	}
	views := []remotePostView{{Post: *p}}
	if err := setQuoteModes(db, owner.ID, views); err != nil {
		return nil, err
	}
	mode := views[0].QuoteMode
	if mode != "automatic" && mode != "manual" {
		return nil, newHTTPError(403)
	}
	return p, nil
}
