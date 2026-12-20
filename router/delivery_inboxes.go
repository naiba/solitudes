package router

import (
	"encoding/json"
	"github.com/google/uuid"
	"slices"
	"strings"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Discovery precedes the save transaction. Lock the current actor and
// follow rows until enqueue commits, so a concurrent refresh either sees
// these deliveries or supplies their new destinations. Only previously
// accepted origins are eligible, and private Notes never gain recipients.
func (p *preparedDelivery) currentRows(tx *gorm.DB) ([]model.FediverseDelivery, error) {
	if p == nil || len(p.rows) == 0 {
		return nil, nil
	}
	broadcast := p.resolveFollowers
	var ids []string
	for _, row := range p.rows {
		ids = append(ids, row.NamedRecipients...)
	}
	if !broadcast && len(ids) == 0 {
		return p.rows, nil
	}
	current := map[string]string{}
	if len(ids) != 0 {
		var actors []model.RemoteActor
		if err := tx.Select("id,inbox").Where("id IN ?", ids).Order("id").Clauses(clause.Locking{Strength: "SHARE"}).Find(&actors).Error; err != nil {
			return nil, err
		}
		for i := range actors {
			if trustedInboxes(&actors[i]) {
				current[actors[i].ID] = actors[i].Inbox
			}
		}
	}
	var rows []model.FediverseDelivery
	byInbox := map[string]int{}
	add := func(row model.FediverseDelivery, inbox, actor string) {
		i, exists := byInbox[inbox]
		if !exists {
			i = len(rows)
			byInbox[inbox] = i
			row.Inbox, row.NamedRecipients = inbox, nil
			rows = append(rows, row)
		}
		if actor != "" {
			rows[i].NamedRecipients = append(rows[i].NamedRecipients, actor)
		}
	}
	origin := func(inbox string) string { return inboxScheme(inbox) + "://" + queueHost(inbox) }
	origins := map[string]model.FediverseDelivery{}
	for _, row := range p.rows {
		origins[origin(row.Inbox)] = row
		for _, id := range row.NamedRecipients {
			add(row, firstNonEmpty(current[id], row.Inbox), id)
		}
	}
	if broadcast {
		inboxes, err := readFollowerInboxes(tx, broadcastOwner(p.activity, p.accountID), true)
		if err != nil {
			return nil, err
		}
		if p.previousMentions != nil {
			// Use the same locked follower list for the delivery kind and
			// the broadcast below, before locking outstanding copies.
			if err := p.createForNewMentions(rows, inboxes); err != nil {
				return nil, err
			}
		}
		for _, inbox := range inboxes {
			if row, ok := origins[origin(inbox)]; ok && validateFetchURL(inbox) == nil {
				add(row, inbox, "")
			}
		}
	}
	return rows, nil
}

// Followers receive one broadcast per shared inbox. Named copies use the
// personal address even when the same actor also follows the author.
func broadcastInbox(actor, personal, shared string) string {
	if sameHost(actor, shared) {
		return shared
	}
	return personal
}

// Move only outstanding copies in the transaction changing the destination.
// Waiting for a parent edit to rebuild them loses a broadcast as soon as the
// worker checks the old inbox and finds nobody there.
func refreshDeliveryInboxes(tx *gorm.DB, previous, actor model.RemoteActor) error {
	var follows []model.FediverseFollower
	if err := tx.Where("actor_id=? AND (inbox IS DISTINCT FROM ? OR shared_inbox IS DISTINCT FROM ?)", actor.ID, actor.Inbox, actor.SharedInbox).Order("account_id").Clauses(lockForUpdate).Find(&follows).Error; err != nil {
		return err
	}
	if len(follows) == 0 && (previous.ID == "" || previous.Inbox == actor.Inbox) {
		return nil
	}
	destinations := []string{actor.Inbox, previous.Inbox}
	newBroadcast := broadcastInbox(actor.ID, actor.Inbox, actor.SharedInbox)
	destinations = append(destinations, newBroadcast)
	oldBroadcast := map[string]string{}
	for _, f := range follows {
		if f.Pending {
			continue
		}
		old := broadcastInbox(actor.ID, f.Inbox, f.SharedInbox)
		oldBroadcast[f.AccountID] = old
		destinations = append(destinations, old)
	}
	slices.Sort(destinations)
	destinations = slices.Compact(destinations)
	if len(follows) > 0 {
		if err := tx.Model(&model.FediverseFollower{}).Where("actor_id=?", actor.ID).Updates(map[string]any{"inbox": actor.Inbox, "shared_inbox": actor.SharedInbox}).Error; err != nil {
			return err
		}
	}
	var rows []model.FediverseDelivery
	if err := tx.Where("inbox IN ?", destinations).Order("created_at,id").Clauses(lockForUpdate).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	// A shared address can still be needed by other followers of this author.
	var users []model.FediverseFollower
	if err := tx.Where("inbox IN ? OR shared_inbox IN ?", destinations, destinations).Find(&users).Error; err != nil {
		return err
	}

	current := map[followerRoute]bool{}
	for _, f := range users {
		if f.Pending {
			continue
		}
		current[followerRoute{f.AccountID, broadcastInbox(f.ActorID, f.Inbox, f.SharedInbox)}] = true
	}
	type identity struct{ account, object, activity, id string }
	groups := map[identity][]model.FediverseDelivery{}
	for _, row := range rows {
		// A forwarded delivery is tied to one follow, even when the remote
		// server also advertises a shared inbox. Do not merge its grant.
		if strings.HasPrefix(row.Activity, "Forward ") {
			if slices.Contains(row.NamedRecipients, actor.ID) && row.Inbox != actor.Inbox {
				if err := tx.Model(&row).Update("inbox", actor.Inbox).Error; err != nil {
					return err
				}
			}
			continue
		}
		var envelope struct{ ID string }
		if json.Unmarshal([]byte(row.Payload), &envelope) != nil || envelope.ID == "" {
			continue
		}
		key := identity{row.AccountID, row.ObjectID, row.Activity, envelope.ID}
		groups[key] = append(groups[key], row)
	}
	// Groups are unordered. Finish rebuilding all parents before
	// evaluating dependencies of children moving in the same refresh.
	created := map[string]bool{}
	for key, group := range groups {
		var a activitypub.Object
		if json.Unmarshal([]byte(group[0].Payload), &a) != nil {
			continue
		}
		owner := broadcastOwner(a, key.account)
		if err := movePendingCopies(tx, group, actor, owner, isFollowerActivity(a, owner), oldBroadcast[owner], newBroadcast, current, created); err != nil {
			return err
		}
	}
	for object := range created {
		if err := replaceDiscardedCreate(tx, object); err != nil {
			return err
		}
	}
	for object, hasParent := range created {
		if hasParent {
			if err := model.CheckDeliveryParents(tx, object); err != nil {
				return err
			}
		}
	}
	return nil
}

type followerRoute struct{ account, inbox string }

func movePendingCopies(tx *gorm.DB, group []model.FediverseDelivery, actor model.RemoteActor, owner string, broadcast bool, oldBroadcast, newBroadcast string, current map[followerRoute]bool, created map[string]bool) error {
	// Keep an existing destination row (and its retry budget) when two
	// routes converge. A split inherits the original order, hold and failure.
	byInbox := map[string]*model.FediverseDelivery{}
	for i := range group {
		byInbox[group[i].Inbox] = &group[i]
	}
	for i := range group {
		row := &group[i]
		named := row.Inbox != actor.Inbox && slices.Contains(row.NamedRecipients, actor.ID)
		fanout := broadcast && oldBroadcast == row.Inbox && row.Inbox != newBroadcast
		if !named && !fanout {
			continue
		}
		if named {
			row.NamedRecipients = slices.DeleteFunc(row.NamedRecipients, func(id string) bool { return id == actor.ID })
		}
		move := func(dest string, personal bool) error {
			target := byInbox[dest]
			if target == nil {
				copy := *row
				copy.ID, copy.Inbox, copy.UpdatedAt, copy.NamedRecipients = "", dest, time.Time{}, nil
				if personal {
					copy.NamedRecipients = []string{actor.ID}
				}
				byInbox[dest] = &copy
				if err := tx.Create(&copy).Error; err != nil {
					return err
				}
				if strings.HasPrefix(copy.Activity, "Create ") && copy.ObjectID != "" {
					created[copy.ObjectID] = created[copy.ObjectID] || copy.ParentObjectID != ""
				}
				return nil
			}
			if personal && !slices.Contains(target.NamedRecipients, actor.ID) {
				target.NamedRecipients = append(target.NamedRecipients, actor.ID)
			}
			return tx.Model(target).Update("named_recipients", target.NamedRecipients).Error
		}
		if named {
			if err := move(actor.Inbox, true); err != nil {
				return err
			}
		}
		if fanout && (!named || newBroadcast != actor.Inbox) {
			if err := move(newBroadcast, false); err != nil {
				return err
			}
		}
		if len(row.NamedRecipients) > 0 || broadcast && current[followerRoute{owner, row.Inbox}] {
			if err := tx.Model(row).Update("named_recipients", row.NamedRecipients).Error; err != nil {
				return err
			}
		} else {
			delete(byInbox, row.Inbox)
			if err := tx.Delete(row).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// Withdrawals and suspension notices use the broadcast routes too, even
// though delivery does not require the original follow to remain active.
// Only locally composed public article replies use a follower collection
// other than the signing actor's. Refresh and retry must follow the same
// collection as the initial enqueue, including after role changes.
func broadcastOwner(a activitypub.Object, sender string) string {
	if a.IsPublic() && strings.HasPrefix(activitypub.ID(a["object"]), commentObjectID("")) && activitypub.ID(a["actor"]) == actorID(sender) {
		for address := range deliveryAddressees(a) {
			id := strings.TrimSuffix(strings.TrimPrefix(address, actorID("")), "/followers")
			if len(id) == 36 && uuid.Validate(id) == nil && address == actorID(id)+"/followers" {
				return id
			}
		}
	}
	return sender
}

func isFollowerActivity(a activitypub.Object, account string) bool {
	// Short posts record each original Follow. Moving an inbox must not
	// turn their fixed destinations into a new follower broadcast.
	if strings.HasPrefix(activitypub.ID(a["object"]), statusObjectID("")) {
		return false
	}
	return a.Type() == "Update" && a.Embedded("object").Type() == "Person" || deliveryAddressees(a)[actorID(account)+"/followers"]
}

// Consume receipts after cancelling pending Creates in the same transaction.
// This also covers attempts still awaiting a response, even if a promotion
// has already replaced the original queue row.
func (p *preparedDelivery) withdrawDeliveredNotes(tx *gorm.DB, rows []model.FediverseDelivery) ([]model.FediverseDelivery, error) {
	var receipts []model.DeliveredNote
	if err := tx.Where("account_id=? AND object_id=?", p.accountID, p.objectID).Clauses(clause.Returning{}).Delete(&receipts).Error; err != nil {
		return nil, err
	}
	if len(receipts) == 0 {
		return rows, nil
	}
	var ids []string
	for _, receipt := range receipts {
		ids = append(ids, receipt.Recipients...)
	}
	var actors []model.RemoteActor
	if err := tx.Select("id,inbox").Where("id IN ?", ids).Order("id").Clauses(clause.Locking{Strength: "SHARE"}).Find(&actors).Error; err != nil {
		return nil, err
	}
	blocks, err := readFediverseBlocks(tx)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(p.activity)
	if err != nil {
		return nil, err
	}
	byInbox := map[string]int{}
	for i, row := range rows {
		byInbox[row.Inbox] = i
	}
	name, _ := activitypub.DeliveryKey(p.activity)
	for _, actor := range actors {
		// Receipts grant no exception to a block, and never pin an old inbox.
		if blocks.actor(actor.ID) || !trustedInboxes(&actor) {
			continue
		}
		i, ok := byInbox[actor.Inbox]
		if !ok {
			i = len(rows)
			byInbox[actor.Inbox] = i
			rows = append(rows, model.FediverseDelivery{AccountID: p.accountID, ObjectID: p.objectID, Inbox: actor.Inbox, Activity: name, Payload: string(payload), NextAttemptAt: time.Now()})
		}
		if !slices.Contains(rows[i].NamedRecipients, actor.ID) {
			rows[i].NamedRecipients = append(rows[i].NamedRecipients, actor.ID)
		}
	}
	return rows, nil
}

// Edits can change personal routes independently of follower broadcasts.
// Revoke outstanding copies (including failed ones) in the save transaction.
// In-flight copies already have withdrawal receipts for the old audience.
func (p *preparedDelivery) reconcileArticleMentions(tx *gorm.DB, rows []model.FediverseDelivery) error {
	current := make(map[string]model.FediverseDelivery, len(rows))
	for _, row := range rows {
		current[row.Inbox] = row
	}
	var outstanding []model.FediverseDelivery
	if err := tx.Where("account_id=? AND object_id=? AND split_part(activity,' ',1) IN ('Create','Update') AND cardinality(named_recipients)>0", p.accountID, p.objectID).Clauses(lockForUpdate).Order("created_at,id").Find(&outstanding).Error; err != nil {
		return err
	}
	for _, old := range outstanding {
		route, keep := current[old.Inbox]
		if !keep {
			if err := tx.Delete(&old).Error; err != nil {
				return err
			}
		} else if !slices.Equal(old.NamedRecipients, route.NamedRecipients) {
			if err := tx.Model(&old).Update("named_recipients", route.NamedRecipients).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// A newly addressed server may discard an Update for an unknown object.
// Send a Create to new personal destinations with a distinct activity ID.
func (p *preparedDelivery) createForNewMentions(rows []model.FediverseDelivery, followers []string) error {
	// A quote is attached at publication. Its author already has a Create
	// even though there is no handle in previousMentions.
	known := map[string]bool{p.quoteAuthor: true}
	for _, actor := range p.previousMentions {
		known[actor] = true
	}
	var payload []byte
	for i, row := range rows {
		if len(row.NamedRecipients) == 0 || slices.Contains(followers, row.Inbox) || slices.ContainsFunc(row.NamedRecipients, func(id string) bool { return known[id] }) {
			continue
		}
		if payload == nil {
			var create activitypub.Object
			if err := json.Unmarshal([]byte(row.Payload), &create); err != nil {
				return err
			}
			create["type"], create["id"] = "Create", newActivityID(p.accountID)
			var err error
			payload, err = json.Marshal(create)
			if err != nil {
				return err
			}
		}
		rows[i].Activity = "Create " + strings.TrimPrefix(row.Activity, "Update ")
		rows[i].Payload = string(payload)
	}
	return nil
}
