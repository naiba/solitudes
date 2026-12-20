package router

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// activityPubEnabled and webmentionEnabled read the site-wide switches in the
// settings. Both protocols are on unless the administrator turned them off.
func activityPubEnabled() bool {
	return solitudes.System == nil || solitudes.System.Config() == nil || !solitudes.System.Config().Federation.ActivityPubDisabled
}

func webmentionEnabled() bool {
	return solitudes.System == nil || solitudes.System.Config() == nil || !solitudes.System.Config().Federation.WebmentionDisabled
}

// A temporary pause must not look like an actor deletion.
func requireActivityPub(writer http.ResponseWriter, httpRequest *http.Request) error {
	if !activityPubEnabled() {
		writer.Header().Set("Retry-After", "60")
		return newHTTPError(http.StatusServiceUnavailable)
	}
	return nil
}

func requireWebmention(writer http.ResponseWriter, httpRequest *http.Request) error {
	if !webmentionEnabled() {
		return newHTTPError(http.StatusNotFound)
	}
	return nil
}

var errInvalidBlockTarget = errors.New("enter a server name such as example.social or an account address such as https://example.social/users/name")

// parseBlockTarget accepts a server name ("example.social" or its address
// "https://example.social/") or the URL of one remote account. A handle like
// "@name@example.social" is refused: it names an account by a lookup that
// can change, while activities carry the account URL.
func parseBlockTarget(raw string) (kind, target string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", "", errInvalidBlockTarget
	}
	if strings.Contains(raw, "://") {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
			return "", "", errInvalidBlockTarget
		}
		if strings.Trim(parsed.Path, "/") == "" {
			host, err := model.NormalizeBlockTarget(model.FediverseBlockDomain, parsed.Hostname())
			if err != nil {
				return "", "", errInvalidBlockTarget
			}
			return model.FediverseBlockDomain, host, nil
		}
		// Both written as activities name them (see
		// model.NormalizeBlockTarget): the server branch kept a final dot,
		// and "https://spam.example./" blocked nothing. A server name
		// that is not a domain name is refused: saved, it matched nothing
		// and the administrator was not told.
		actor, err := model.NormalizeBlockTarget(model.FediverseBlockActor, raw)
		if err != nil {
			return "", "", errInvalidBlockTarget
		}
		return model.FediverseBlockActor, actor, nil
	}
	if strings.ContainsAny(raw, "/@ ") {
		return "", "", errInvalidBlockTarget
	}
	host, err := model.NormalizeBlockTarget(model.FediverseBlockDomain, raw)
	if err != nil || !strings.Contains(host, ".") {
		return "", "", errInvalidBlockTarget
	}
	return model.FediverseBlockDomain, host, nil
}

// errBlockLookupUnavailable is a block lookup without a database.
var errBlockLookupUnavailable = errors.New("fediverse block lookup: no database")

// A failed block lookup is an error for the caller, never an answer: taken
// as "not blocked" it let blocked servers in, and taken as "blocked" it
// made a cleanup remove every follower, delivery and post it went through.
// Cleanups stop on it; a server knocking at the inbox or the Webmention
// endpoint is answered 503 to try again; a member's request fails.

// lookupBlockedHost reports whether a server, or the server it is a
// subdomain of, is blocked.
func lookupBlockedHost(host string) (bool, error) {
	blocked, err := blockedHostsAmong([]string{host})
	return blocked[host], err
}

type blockedHostLookup func(hosts []string) (map[string]bool, error)

// blockedHostsAmong reports which of the servers are blocked, themselves or
// as a subdomain of a blocked server, with one query for all of them. The
// result is keyed by the hosts as given.
func blockedHostsAmong(hosts []string) (map[string]bool, error) {
	candidatesOf := map[string][]string{}
	var targets []string
	listed := map[string]bool{}
	for _, given := range hosts {
		candidates := blockCandidates(given)
		if candidates == nil || candidatesOf[given] != nil {
			continue
		}
		candidatesOf[given] = candidates
		for _, candidate := range candidates {
			if !listed[candidate] {
				listed[candidate] = true
				targets = append(targets, candidate)
			}
		}
	}
	blocked := map[string]bool{}
	if len(targets) == 0 {
		return blocked, nil
	}
	if solitudes.System == nil || solitudes.System.DB == nil {
		return blocked, errBlockLookupUnavailable
	}
	var found []string
	if err := solitudes.System.DB.Model(&model.FediverseBlock{}).
		Where("kind = ? AND target IN ?", model.FediverseBlockDomain, targets).Pluck("target", &found).Error; err != nil {
		return blocked, fmt.Errorf("fediverse block lookup: %w", err)
	}
	blockedTargets := map[string]bool{}
	for _, target := range found {
		blockedTargets[target] = true
	}
	for given, candidates := range candidatesOf {
		for _, candidate := range candidates {
			if blockedTargets[candidate] {
				blocked[given] = true
			}
		}
	}
	return blocked, nil
}

// blockCandidates lists the block targets that cover a server: the server
// and each server it is a subdomain of. nil for an empty host.
func blockCandidates(host string) []string {
	// Named as blocks are (see model.NormalizeBlockHost).
	host, err := model.NormalizeBlockHost(host)
	if err != nil {
		return nil
	}
	candidates := []string{host}
	for parts := strings.Split(host, "."); len(parts) > 2; parts = parts[1:] {
		candidates = append(candidates, strings.Join(parts[1:], "."))
	}
	return candidates
}

// fediverseBlockList holds every block, read once by a cleanup that checks
// thousands of addresses: one query per address made blocking a server take
// ten seconds on a site with 5000 followers. Its checks follow
// lookupBlockedHost, lookupBlockedActor and lookupBlockedURL.
type fediverseBlockList struct {
	domains, actors map[string]bool
	ids             []string
}

func loadFediverseBlockList() (*fediverseBlockList, error) {
	if solitudes.System == nil || solitudes.System.DB == nil {
		return nil, errBlockLookupUnavailable
	}
	return readFediverseBlocks(solitudes.System.DB)
}
func readFediverseBlocks(db *gorm.DB) (*fediverseBlockList, error) {
	var blocks []model.FediverseBlock
	if err := db.Select("id", "kind", "target").Find(&blocks).Error; err != nil {
		return nil, fmt.Errorf("fediverse block lookup: %w", err)
	}
	list := &fediverseBlockList{ids: make([]string, 0, len(blocks)), domains: map[string]bool{}, actors: map[string]bool{}}
	for _, block := range blocks {
		list.ids = append(list.ids, block.ID)
		switch block.Kind {
		case model.FediverseBlockDomain:
			list.domains[block.Target] = true
		case model.FediverseBlockActor:
			list.actors[block.Target] = true
		}
	}
	return list, nil
}

func (l *fediverseBlockList) host(host string) bool {
	for _, candidate := range blockCandidates(host) {
		if l.domains[candidate] {
			return true
		}
	}
	return false
}

func (l *fediverseBlockList) blockedHostsAmong(hosts []string) (map[string]bool, error) {
	blocked := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		if l.host(host) {
			blocked[host] = true
		}
	}
	return blocked, nil
}

func (l *fediverseBlockList) url(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && l.host(parsed.Hostname())
}

func (l *fediverseBlockList) actor(actorURL string) bool {
	parsed, err := url.Parse(actorURL)
	if err != nil || parsed.Host == "" {
		return false
	}
	return l.host(parsed.Hostname()) || l.actors[blockActorKey(actorURL)]
}

// blockActorKey is an actor's address as account blocks are written (see
// model.NormalizeBlockTarget), the address itself when it cannot be.
func blockActorKey(actorURL string) string {
	if normalized, err := model.NormalizeBlockTarget(model.FediverseBlockActor, actorURL); err == nil {
		return normalized
	}
	return actorURL
}

// lookupBlockedActor reports whether a remote actor, or its server, is
// blocked. Its own lookup failing once counted as not blocked.
func lookupBlockedActor(actorURL string) (bool, error) {
	parsed, err := url.Parse(actorURL)
	if err != nil || parsed.Host == "" {
		return false, nil
	}
	if blocked, err := lookupBlockedHost(parsed.Hostname()); err != nil || blocked {
		return blocked, err
	}
	if solitudes.System == nil || solitudes.System.DB == nil {
		return false, errBlockLookupUnavailable
	}
	var count int64
	if err := solitudes.System.DB.Model(&model.FediverseBlock{}).
		Where("kind = ? AND target = ?", model.FediverseBlockActor, blockActorKey(actorURL)).Count(&count).Error; err != nil {
		return false, fmt.Errorf("fediverse block lookup: %w", err)
	}
	return count > 0, nil
}

// unblockedActors keeps, in order, the actors that are not blocked. A
// private message or reply names its recipients in "to" and mentions
// them; a blocked account left there was only spared its own inbox: the
// other recipients' server, told it was mentioned, passed the message
// on, and it could fetch the text with its own signature.
func unblockedActors(actors []string) ([]string, error) {
	if len(actors) == 0 {
		return actors, nil
	}
	blocks, err := loadFediverseBlockList()
	if err != nil {
		return nil, err
	}
	kept := make([]string, 0, len(actors))
	for _, actor := range actors {
		if !blocks.actor(actor) {
			kept = append(kept, actor)
		}
	}
	return kept, nil
}

// lookupBlockedURL reports whether a URL lives on a blocked server, for
// inboxes and Webmention sources.
func lookupBlockedURL(raw string) (bool, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false, nil
	}
	return lookupBlockedHost(parsed.Hostname())
}

// applyFediverseBlock removes what a newly blocked server or actor already
// has here: its follows and the deliveries queued for it. Its comments stay
// for the administrator to review in the comment list. A failed lookup
// stops it: nothing is removed on a guess.
//
// A blocked account on a server that is not blocked loses its follows as
// an administrator removes a follower (removeFollower): with a Reject its
// server takes. Removed here alone, its server still counted the follow,
// and continued to distribute public posts to the account. Nothing at
// all goes to a blocked server.
//
// A row whose removal the database refuses as data (class 22) is passed
// over and logged: refused at every try, it made every later cleanup, and
// so every new block, fail for good.
func applyFediverseBlock(block *model.FediverseBlock) error {
	db := solitudes.System.DB
	blocks, err := loadFediverseBlockList()
	if err != nil {
		return err
	}
	skip := func(what string, err error) error {
		if refusedAsData(err) {
			log.Printf("fediverse block cleanup: %s passed over: %v", what, err)
			return nil
		}
		return err
	}
	// Decided while the blocked accounts' follows still say whom a post
	// to the followers reaches (see deliveryRefusals); deleted below.
	refused, err := blocks.deliveryRefusals()
	if err != nil {
		return err
	}
	var deliveries []model.FediverseDelivery
	// Votes and quote decisions need the object key. Forwarded copies also
	// need the exact Follow ID. Omitting either cancels unrelated deliveries.
	if err := db.Select("id", "account_id", "inbox", "activity", "payload", "updated_at", "named_recipients", "object_id", "forward_follow_id").Find(&deliveries).Error; err != nil {
		return err
	}
	var refusedRows []model.FediverseDelivery
	for i := range deliveries {
		before := deliveries[i].Payload
		refuse, err := refused.refuses(&deliveries[i])
		if errors.Is(err, errInboxMoved) {
			continue
		}
		// A damaged payload cannot be delivered, but it must not
		// prevent revocation for every other account.
		var mismatch *json.UnmarshalTypeError
		if err != nil && (!json.Valid([]byte(before)) || errors.As(err, &mismatch)) {
			if err := db.Model(&deliveries[i]).Where("updated_at=?", deliveries[i].UpdatedAt).Updates(map[string]any{"failed": true, "last_error": "Invalid activity payload"}).Error; err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if refuse {
			refusedRows = append(refusedRows, deliveries[i])
		} else if before != deliveries[i].Payload {
			if err := db.Model(&deliveries[i]).Where("updated_at=?", deliveries[i].UpdatedAt).Update("payload", deliveries[i].Payload).Error; err != nil {
				return err
			}
		}
	}
	var followers []model.FediverseFollower
	if err := db.Select("account_id", "actor_id").Find(&followers).Error; err != nil {
		return err
	}
	for _, follower := range followers {
		if !blocks.actor(follower.ActorID) {
			continue
		}
		if blocks.url(follower.ActorID) {
			if err := db.Where("account_id = ? AND actor_id = ?", follower.AccountID, follower.ActorID).Delete(&model.FediverseFollower{}).Error; err != nil {
				if err := skip("follower "+follower.ActorID, err); err != nil {
					return err
				}
			}
			continue
		}
		// Reuse this pass's domain checks for each personal Reject. The
		// delivery worker still checks for newer blocks before sending.
		err := untilUnchanged(func() error {
			return removeFollowerOnce(follower.AccountID, follower.ActorID, nil, blocks.blockedHostsAmong)
		})
		var gone *httpError
		if err != nil && !(errors.As(err, &gone) && gone.Code == http.StatusNotFound) {
			if err := skip("follower "+follower.ActorID, err); err != nil {
				return err
			}
		}
	}
	// A concurrent actor refresh may have reassigned this copy.
	for _, row := range refusedRows {
		if err := db.Where("id=? AND updated_at=?", row.ID, row.UpdatedAt).Delete(&model.FediverseDelivery{}).Error; err != nil {
			if err := skip("delivery "+row.ID, err); err != nil {
				return err
			}
		}
	}
	if err := forgetPrivateRecipients(db, blocks.actor); err != nil {
		return err
	}
	// Keep terminal decisions so unblocking and replaying the same request
	// cannot reissue an old authorization.
	var actors []string
	if err := db.Model(&model.QuoteGrant{}).Where("state IN ('pending','approved')").Distinct("actor").Pluck("actor", &actors).Error; err != nil {
		return err
	}
	for _, actor := range actors {
		if blocks.actor(actor) {
			work := &outgoingWork{}
			if err := saveAndSend(work, func(tx *gorm.DB) error { return expireQuoteGrants(tx, work, "actor=?", actor) }); err != nil {
				return err
			}
		}
	}
	// Existing outbound quotes must not recover when a block is lifted.
	var sources []string
	if err := db.Raw("SELECT quote_author FROM federated_statuses WHERE quote_author<>'' AND NOT rejected UNION SELECT outgoing_quote_author FROM articles WHERE outgoing_quote_author<>'' AND NOT outgoing_rejected").Scan(&sources).Error; err != nil {
		return err
	}
	for _, actor := range sources {
		if blocks.actor(actor) {
			if err := revokeQuotes(actor, ""); err != nil {
				return err
			}
		}
	}
	return removeBlockedFollows(blocks)
}

// A block or account deletion permanently removes that recipient from
// the saved audience. Otherwise withdrawing a group Note can require a
// fresh lookup of a deleted actor and fail for every remaining recipient.
func forgetPrivateRecipients(db *gorm.DB, remove func(string) bool) error {
	var messages []model.Comment
	if err := db.Select("id,direct_to,private_to").Where("private AND (direct_to<>'' OR private_to<>'')").Find(&messages).Error; err != nil {
		return err
	}
	for _, cm := range messages {
		for field, list := range map[string]string{"direct_to": cm.DirectTo, "private_to": cm.PrivateTo} {
			// Reapply the filter if a concurrent removal changed another recipient.
			for list != "" {
				var kept []string
				for _, id := range strings.Fields(list) {
					if !remove(id) {
						kept = append(kept, id)
					}
				}
				next := strings.Join(kept, " ")
				if next == "" {
					// An empty field means the audience was never recorded and
					// must not turn a direct message into a public comment.
					const noRemainingRecipients = " "
					next = noRemainingRecipients
				}
				if next == list {
					break
				}
				result := db.Model(&cm).Where(field+"=?", list).Update(field, next)
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected > 0 {
					break
				}
				var latest model.Comment
				err := db.Select(field).Take(&latest, "id=?", cm.ID).Error
				if errors.Is(err, gorm.ErrRecordNotFound) {
					break
				}
				if err != nil {
					return err
				}
				list = latest.DirectTo
				if field == "private_to" {
					list = latest.PrivateTo
				}
			}
		}
	}
	return nil
}

// deliveryRefusals is what may not be delivered under the blocks:
// anything to a blocked server, and anything but a Reject (which ends a
// blocked account's follow, see applyFediverseBlock) whose audience is
// blocked accounts only.
//
// A live broadcast requires a current follower or named recipient at
// this inbox. Private Notes additionally require the saved grant and
// current ownership. For other activities, including withdrawals, an
// unknown inbox alone is not evidence of a blocked recipient.
//
// What reaches a blocked account is not secret in most cases (articles,
// comments and short posts are public, see articleObject); private
// messages and private replies are, and they leave blocked accounts out
// of their recipients (see unblockedActors).
type deliveryRefusals struct {
	blocks *fediverseBlockList
	// inboxes are where blocked accounts receive (personal and shared):
	// only deliveries to one of them can reach a blocked account.
	inboxes map[string]bool
}

// inboxUser is an account known to receive at an inbox: from the cache of
// remote actors, or as a follower of followed (an account of this site).
type inboxUser struct {
	Actor, Followed string
}

func (l *fediverseBlockList) deliveryRefusals() (*deliveryRefusals, error) {
	refusals := &deliveryRefusals{blocks: l, inboxes: map[string]bool{}}
	var targets []string
	for target := range l.actors {
		targets = append(targets, target)
	}
	if len(targets) == 0 {
		return refusals, nil
	}
	var inboxes []string
	if err := solitudes.System.DB.Raw(`SELECT inbox FROM remote_actors WHERE id IN @targets
		UNION SELECT shared_inbox FROM remote_actors WHERE id IN @targets
		UNION SELECT inbox FROM fediverse_followers WHERE actor_id IN @targets
		UNION SELECT shared_inbox FROM fediverse_followers WHERE actor_id IN @targets`,
		sql.Named("targets", targets)).Scan(&inboxes).Error; err != nil {
		return nil, fmt.Errorf("fediverse block lookup: %w", err)
	}
	for _, inbox := range inboxes {
		if inbox != "" {
			refusals.inboxes[inbox] = true
		}
	}
	return refusals, nil
}

// refuses reports whether a delivery (read with its payload and account)
// may not go out; an error when who receives at its inbox could not be
// read.
func (r *deliveryRefusals) refuses(delivery *model.FediverseDelivery) (bool, error) {
	if r.blocks.url(delivery.Inbox) {
		return true, nil
	}
	var activity activitypub.Object
	if err := json.Unmarshal([]byte(delivery.Payload), &activity); err != nil {
		return false, err
	}
	if strings.HasPrefix(delivery.Activity, "Forward ") {
		return r.refuseForward(delivery, activity)
	}
	if activity.Type() == "Accept" && activity.Embedded("object").Type() == "QuoteRequest" {
		g, err := activeQuoteGrant(solitudes.System.DB, strings.TrimPrefix(delivery.ObjectID, quoteStamp("")))
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return g.AccountID != delivery.AccountID || r.blocks.actor(g.Actor) || !sameHost(g.Actor, delivery.Inbox) || activitypub.ID(activity["result"]) != quoteStamp(g.ID), nil
	}
	if activity.Type() == "QuoteRequest" {
		return r.refuseQuoteRequest(delivery, activity)
	}
	if delivery.Activity == "Vote" {
		return r.refuseVote(delivery, activity)
	}
	// A Reject can reach a blocked follower but only on its own server.
	if activity.Type() == "Reject" {
		follower := activitypub.ID(activity.Embedded("object")["actor"])
		return follower != "" && !sameHost(follower, delivery.Inbox), nil
	}
	if activity.Type() == "Accept" && activity.Embedded("object").Type() == "Follow" {
		follow := activity.Embedded("object")
		actor := activitypub.ID(follow["actor"])
		if r.blocks.actor(actor) || !sameHost(actor, delivery.Inbox) {
			return true, nil
		}
		var count int64
		err := solitudes.System.DB.Model(&model.FediverseFollower{}).Where("NOT pending AND actor_id=? AND account_id=? AND follow_id=?", actor, delivery.AccountID, follow.String("id")).Count(&count).Error
		return count == 0, err
	}
	if strings.HasPrefix(delivery.ObjectID, statusObjectID("")) && activity.Type() != "Delete" {
		return r.refuseStatus(delivery, activity)
	}
	// A queued broadcast is no longer authorized by an ended follow.
	// Withdrawals still need to reach former followers.
	named := deliveryAddressees(activity)
	// A silent quote recipient is absent from the public cc list.
	// allowQueuedDelivery has already checked the current article and
	// removed former recipients before the POST.
	if strings.HasPrefix(delivery.ObjectID, articleObjectID("")) && activitypub.ID(activity.Embedded("object")["quote"]) != "" {
		for _, id := range delivery.NamedRecipients {
			named[id] = true
		}
	}
	owner := broadcastOwner(activity, delivery.AccountID)
	followers := named[actorID(owner)+"/followers"] && (activity.Type() == "Create" || activity.Type() == "Update" || activity.Type() == "Announce" || activity.Type() == "Move" || activity.Type() == "Add" || activity.Type() == "Remove")
	// Profile broadcasts name Public only. Suspension notices still go out.
	if obj := activity.Embedded("object"); activity.Type() == "Update" && obj.Type() == "Person" && obj["suspended"] != true {
		followers = true
	}
	if !followers && !r.inboxes[delivery.Inbox] {
		return r.filterPrivateAudience(delivery, activity)
	}
	users, err := r.usersOf(delivery.Inbox)
	if err != nil {
		return false, err
	}

	audience := map[string]bool{}
	for _, user := range users {
		if named[user.Actor] || followers && user.Followed == owner {
			audience[user.Actor] = true
		}
	}
	if len(audience) == 0 && followers {
		return true, nil
	}
	if len(audience) == 0 {
		for _, user := range users {
			audience[user.Actor] = true
		}
	}
	if len(audience) == 0 {
		// The inbox may have lost its owner since the block snapshot.
		// Private copies always require a current, authorized recipient.
		return r.filterPrivateAudience(delivery, activity)
	}
	for actor := range audience {
		if !r.blocks.actor(actor) {
			return r.filterPrivateAudience(delivery, activity)
		}
	}
	return true, nil
}

var errInboxMoved = errors.New("private inbox ownership changed")

// A private Note queued before a block still names the blocked person in
// every copy. Narrow the original audience even at another member's inbox.
// Rebuild only the generated mention prefix, never expand a conversation.
func (r *deliveryRefusals) filterPrivateAudience(d *model.FediverseDelivery, a activitypub.Object) (bool, error) {
	obj := a.Embedded("object")
	if (a.Type() != "Create" && a.Type() != "Update") || obj.Type() != "Note" || a.IsPublic() || obj.IsPublic() {
		return false, nil
	}
	id, _, ok := splitObjectGeneration(strings.TrimPrefix(obj.String("id"), commentObjectID("")))
	if !ok {
		return true, nil
	}
	var cm model.Comment
	err := solitudes.System.DB.Take(&cm, "id = ? AND account_id = ? AND private AND NOT is_spam", id, d.AccountID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// An unblock cannot restore a recipient removed from the saved message.
	// An old queued copy is not proof of the original authorized audience.
	var owner model.Account
	if err := solitudes.System.DB.Select("blocked_actors").Take(&owner, "id=?", d.AccountID).Error; err != nil {
		return true, err
	}
	recorded := cm.DirectTo
	if recorded == "" {
		recorded = cm.PrivateTo
	}
	allowed := map[string]bool{}
	for _, actor := range strings.Fields(recorded) {
		allowed[actor] = true
	}
	original := activitypub.IDs(obj["to"])
	var kept, owners []string
	for _, actor := range original {
		if !r.blocks.actor(actor) && !personalBlock(&owner, actor) && allowed[actor] {
			kept = append(kept, actor)
			// Every group copy names the whole audience in its payload. Only
			// recipients assigned to this copy can authorize its destination.
			if sameHost(actor, d.Inbox) && (len(d.NamedRecipients) == 0 || slices.Contains(d.NamedRecipients, actor)) {
				owners = append(owners, actor)
			}
		}
	}
	if len(owners) == 0 {
		return true, nil
	}
	// A cached address could point off-site. Only a still-addressed actor
	// on the destination host can authorize this particular copy.
	var count int64
	if err := solitudes.System.DB.Model(&model.RemoteActor{}).Where("id IN ? AND (inbox=? OR shared_inbox=?)", owners, d.Inbox, d.Inbox).Count(&count).Error; err != nil {
		return true, err
	}
	if count == 0 {
		// Only an unambiguous, still-authorized owner may supply a replacement
		// destination. Never send it in this pass under the old queue identity.
		if len(owners) == 1 {
			var actor model.RemoteActor
			err := solitudes.System.DB.Take(&actor, "id=?", owners[0]).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return true, err
			}
			if err == nil && trustedInboxes(&actor) {
				d.Inbox = actor.Inbox
			}
		}
		return true, errInboxMoved
	}
	if len(kept) == len(original) {
		return false, nil
	}
	var mentions []fediverseMention
	for _, actor := range kept {
		mentions = append(mentions, knownMention(actor, "", "", ""))
	}
	obj["content"], obj["tag"] = withMentions(fediverseCommentContent(&cm), mentions)
	a["to"], obj["to"] = kept, kept
	payload, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	d.Payload = string(payload)
	return false, nil
}

// Follows can end between two deliveries to the same inbox in a pass.
func (r *deliveryRefusals) usersOf(inbox string) ([]inboxUser, error) {
	var users []inboxUser
	if err := solitudes.System.DB.Raw(`SELECT id AS actor, '' AS followed FROM remote_actors WHERE inbox = @inbox OR shared_inbox = @inbox
		UNION SELECT actor_id, account_id::text FROM fediverse_followers WHERE NOT pending AND (inbox = @inbox OR shared_inbox = @inbox)`,
		sql.Named("inbox", inbox)).Scan(&users).Error; err != nil {
		return nil, fmt.Errorf("fediverse block lookup: %w", err)
	}
	return users, nil
}

// deliveryAddressees are the addresses an activity names: its to, cc, bto,
// bcc and audience, those of the object it carries, and the account a
// Follow (or its Undo) is about.
func deliveryAddressees(activity map[string]any) map[string]bool {
	named := map[string]bool{}
	collect := func(object map[string]any) {
		for _, field := range []string{"to", "cc", "bto", "bcc", "audience"} {
			for _, address := range activitypub.IDs(object[field]) {
				named[address] = true
			}
		}
	}
	collect(activity)
	if object, ok := activity["object"].(map[string]any); ok {
		collect(object)
		if object["type"] == "Follow" {
			named[activitypub.ID(object["object"])] = true
		}
	}
	if activity["type"] == "Follow" {
		named[activitypub.ID(activity["object"])] = true
	}
	return named
}

// cleanUpAfterBlocks runs the cleanup of the blocks not cleaned up yet
// (see FediverseBlock.CleanedAt) and marks them cleaned. The cleanup
// covers every block at once, and running it again is harmless. It runs
// when a block is saved or submitted again, and every hour (see
// maintainRemoteContent).
func cleanUpAfterBlocks() error {
	db := solitudes.System.DB
	var pending []string
	if err := db.Model(&model.FediverseBlock{}).Where("cleaned_at IS NULL").Pluck("id", &pending).Error; err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	if err := applyFediverseBlock(nil); err != nil {
		return err
	}
	return db.Model(&model.FediverseBlock{}).Where("id IN ?", pending).Update("cleaned_at", time.Now()).Error
}
