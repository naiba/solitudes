package router

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

const fediverseAdminPageSize = 30

// adminFollowerView is one remote follower with the cached profile of its
// actor, when this site has fetched it.
type adminFollowerView struct {
	AccountID         string
	ActorID           string
	Inbox             string
	CreatedAt         time.Time
	Nickname          string
	Username          *string
	PreferredUsername string
	Name              string
	URL               string
	Icon              string
}

// Handle is the @name@server address readers know the follower by, or the
// actor URL when the profile was never fetched.
func (f adminFollowerView) Handle() string {
	parsed, err := url.Parse(f.ActorID)
	if err != nil || parsed.Hostname() == "" || f.PreferredUsername == "" {
		return f.ActorID
	}
	return "@" + f.PreferredUsername + "@" + parsed.Hostname()
}

// ProfileURL is the follower's page for people, falling back to the actor id.
func (f adminFollowerView) ProfileURL() string {
	if f.URL != "" {
		return f.URL
	}
	return f.ActorID
}

type followedAuthor struct {
	ID        string
	Nickname  string
	Username  *string
	Followers int64
}

func renderFediverseAdmin(writer http.ResponseWriter, httpRequest *http.Request, template, tab string, data viewData) error {
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	data["title"] = tr.T("manage_fediverse")
	data["tab"] = tab
	data["activitypub_enabled"] = activityPubEnabled()
	data["noindex"] = true
	writer.Header().Set("Cache-Control", "private, no-store")
	return renderPage(writer, httpRequest, http.StatusOK, template, injectSiteData(writer, httpRequest, data))
}

// fediverseFollowersPage lists who follows the site's authors from other
// servers, optionally for one author.
func fediverseFollowersPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	author := queryValue(httpRequest, "author")
	if author != "" {
		if _, err := uuid.Parse(author); err != nil {
			return newHTTPError(http.StatusBadRequest)
		}
	}
	db := solitudes.System.DB
	// Pending requests belong to the author's approval list. Keep both
	// the admin totals and their detail rows consistent with the actor.
	var authors []followedAuthor
	if err := db.Table("fediverse_followers AS f").Where("NOT f.pending").Select("a.id, a.nickname, a.username, count(*) AS followers").
		Joins("JOIN accounts AS a ON a.id = f.account_id").Group("a.id, a.nickname, a.username").
		Order("followers DESC, a.nickname, a.id").Scan(&authors).Error; err != nil {
		return err
	}
	query := db.Table("fediverse_followers AS f").Where("NOT f.pending").Joins("JOIN accounts AS a ON a.id = f.account_id").
		Joins("LEFT JOIN remote_actors AS r ON r.id = f.actor_id")
	if author != "" {
		query = query.Where("f.account_id = ?", author)
	}
	var total int64
	if err := query.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return err
	}
	var followers []adminFollowerView
	if err := query.Session(&gorm.Session{}).
		Select("f.account_id, f.actor_id, f.inbox, f.created_at, a.nickname, a.username, COALESCE(r.preferred_username, '') AS preferred_username, COALESCE(r.name, '') AS name, COALESCE(r.url, '') AS url, COALESCE(r.icon, '') AS icon").
		Order("f.created_at DESC, f.actor_id").Limit(fediverseAdminPageSize).Offset((page - 1) * fediverseAdminPageSize).
		Scan(&followers).Error; err != nil {
		return err
	}
	return renderFediverseAdmin(writer, httpRequest, "admin/fediverse_followers", "followers", viewData{
		"followers": followers, "authors": authors, "author": author, "total": total,
		"navigation": countedNavigation(writer, httpRequest, "page", page, total, fediverseAdminPageSize, ""),
	})
}

// removeFediverseFollower drops a follower and tells its server with a
// Reject of the follow, so the remote side stops showing it as following.
func removeFediverseFollower(writer http.ResponseWriter, httpRequest *http.Request) error {
	accountID, actor := formValue(httpRequest, "account_id"), formValue(httpRequest, "actor_id")
	if _, err := uuid.Parse(accountID); err != nil || actor == "" {
		return newHTTPError(http.StatusBadRequest)
	}
	if err := removeFollower(accountID, actor, auditModeration(writer, httpRequest, "fediverse.follower.remove", accountID, auditHost(actor))); err != nil {
		return err
	}
	return writeStatus(writer, http.StatusNoContent)
}

// removeFollower drops one follower of a local account and sends the
// Reject; record, when not nil, is the moderation's audit record, written
// with the removal (see moderationRecord).
func removeFollower(accountID, actor string, record moderationRecord) error {
	return untilUnchanged(func() error { return removeFollowerOnce(accountID, actor, record, blockedHostsAmong, nil) })
}

func removeFollowerOnce(accountID, actor string, record moderationRecord, lookup blockedHostLookup, expected *model.FediverseFollower) error {
	if _, err := uuid.Parse(accountID); err != nil || actor == "" {
		return newHTTPError(http.StatusNotFound)
	}
	db := solitudes.System.DB
	var follower model.FediverseFollower
	if err := db.Take(&follower, "account_id = ? AND actor_id = ?", accountID, actor).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return err
	}
	if expected != nil && (follower.Pending != expected.Pending || follower.FollowID != expected.FollowID) {
		return newHTTPError(409)
	}
	follow := map[string]any{"type": "Follow", "actor": follower.ActorID, "object": actorID(accountID)}
	if follower.FollowID != "" {
		follow["id"] = follower.FollowID
	}
	// Removed with its Reject, or not at all (see saveAndSend): removed
	// alone, the follower's server went on thinking it followed.
	// An off-site inbox is not an authorized destination. Removing
	// that follow must still work even when there is nowhere to reply.
	var inboxes []string
	if sameHost(actor, follower.Inbox) {
		inboxes = append(inboxes, follower.Inbox)
	}
	reject, err := prepareDeliveryWithBlocks(accountID, inboxes, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       newActivityID(accountID),
		"type":     "Reject",
		"actor":    actorID(accountID),
		"to":       []string{follower.ActorID},
		"object":   follow,
	}, lookup)
	if err != nil {
		return err
	}
	work := &outgoingWork{}
	work.deliver(reject)
	work.record(record)
	return saveAndSend(work, func(tx *gorm.DB) error {
		// Reject is final for this Follow ID, including delayed duplicates.
		if err := lockRemoteObject(tx, actor, "incoming follows"); err != nil {
			return err
		}
		// Only the follow the Reject names is removed. Followed again
		// meanwhile (a new Follow id), the new follow was removed while the
		// Reject named the old one: the follower's server kept the new
		// follow, and nothing reached it any more. Read again and rejected
		// as it is now instead.
		scope := tx
		if expected != nil {
			scope = tx.Where("pending = ?", expected.Pending)
		}
		result := scope.Where("account_id = ? AND actor_id = ? AND follow_id = ?", accountID, actor, follower.FollowID).Delete(&model.FediverseFollower{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			if expected != nil {
				return newHTTPError(409)
			}
			return errChangedMeanwhile
		}
		if follower.FollowID != "" {
			if err := revokeRemoteCreate(tx, actor, "follow:"+follower.FollowID); err != nil {
				return err
			}
		}
		return cancelFollowAccept(tx, accountID, actor, follower.FollowID)
	})
}

// adminDeliveryView is one queued activity; Payload is read only to show
// what kind of activity it is.
type adminDeliveryView struct {
	model.FediverseDelivery
	Nickname string
}

// ActivityType names the queued activity and what it acts on, such as
// "Create Article" or "Accept Follow".
func (d adminDeliveryView) ActivityType() string {
	var activity struct {
		Type   string          `json:"type"`
		Object json.RawMessage `json:"object"`
	}
	if json.Unmarshal([]byte(d.Payload), &activity) != nil {
		return ""
	}
	var object struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(activity.Object, &object) == nil && object.Type != "" {
		return activity.Type + " " + object.Type
	}
	return activity.Type
}

// Host is the server the delivery goes to.
func (d adminDeliveryView) Host() string {
	parsed, err := url.Parse(d.Inbox)
	if err != nil {
		return d.Inbox
	}
	return parsed.Hostname()
}

const (
	deliveryFilterHeld    = "held"
	deliveryFilterAll     = "all"
	deliveryFilterPending = "pending"
	deliveryFilterFailed  = "failed"
)

func fediverseDeliveriesPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	filter := queryValue(httpRequest, "status")
	if filter != deliveryFilterHeld && filter != deliveryFilterPending && filter != deliveryFilterFailed {
		filter = deliveryFilterAll
	}
	db := solitudes.System.DB
	// A hidden parent suspends even failed attempts. Only an ancestor
	// visibility change can release them, never a retry or its timer.
	var pending, failed, held int64
	if err := db.Raw(`SELECT count(*) FILTER (WHERE NOT failed AND NOT held_for_parent),
		count(*) FILTER (WHERE failed AND NOT held_for_parent),count(*) FILTER (WHERE held_for_parent) FROM fediverse_deliveries`).Row().Scan(&pending, &failed, &held); err != nil {
		return err
	}
	query := db.Table("fediverse_deliveries AS d").Joins("LEFT JOIN accounts AS a ON a.id = d.account_id")
	total := pending + failed + held
	switch filter {
	case deliveryFilterHeld:
		query, total = query.Where("d.held_for_parent"), held
	case deliveryFilterPending:
		query, total = query.Where("NOT d.failed AND NOT d.held_for_parent"), pending
	case deliveryFilterFailed:
		query, total = query.Where("d.failed AND NOT d.held_for_parent"), failed
	}
	var deliveries []adminDeliveryView
	if err := query.Select("d.*, COALESCE(a.nickname, '') AS nickname").
		Order("d.failed DESC, d.next_attempt_at, d.id").Limit(fediverseAdminPageSize).Offset((page - 1) * fediverseAdminPageSize).
		Scan(&deliveries).Error; err != nil {
		return err
	}
	return renderFediverseAdmin(writer, httpRequest, "admin/fediverse_deliveries", "deliveries", viewData{
		"deliveries": deliveries, "status": filter, "pending_count": pending, "failed_count": failed, "held_count": held, "total_count": pending + failed + held,
		"navigation": countedNavigation(writer, httpRequest, "page", page, total, fediverseAdminPageSize, ""),
	})
}

// retryDeliveries sends one delivery, or every failed one, again from the
// first attempt.
func retryDeliveries(writer http.ResponseWriter, httpRequest *http.Request) error {
	query := solitudes.System.DB.Model(&model.FediverseDelivery{})
	id := routeParam(httpRequest, "id")
	if id != "" {
		if _, err := uuid.Parse(id); err != nil {
			return newHTTPError(http.StatusNotFound)
		}
		query = query.Where("id = ?", id)
	} else {
		query = query.Where("failed = ?", true)
	}
	result := query.Session(&gorm.Session{}).Where("NOT held_for_parent").Updates(deliveryRestart())
	if result.Error != nil {
		return result.Error
	}
	if id != "" && result.RowsAffected == 0 {
		var held int64
		if err := query.Where("held_for_parent").Count(&held).Error; err != nil {
			return err
		}
		if held > 0 {
			return newHTTPError(http.StatusConflict)
		}
		return newHTTPError(http.StatusNotFound)
	}
	wakeDeliveryWorker()
	auditRoutine(httpRequest)
	return writeStatus(writer, http.StatusNoContent)
}

// discardDeliveries drops one delivery, or every failed one.
func discardDeliveries(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := discardDelivery(routeParam(httpRequest, "id")); err != nil {
		return err
	}
	auditRoutine(httpRequest)
	return writeStatus(writer, http.StatusNoContent)
}

func discardDelivery(id string) error {
	if id == "" {
		_, err := model.DiscardDeliveries(solitudes.System.DB, "failed AND NOT held_for_parent")
		return err
	}
	key, err := uuid.Parse(id)
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	removed, err := model.DiscardDeliveries(solitudes.System.DB, "id=?", key.String())
	if err != nil {
		return err
	}
	if removed == 0 {
		return newHTTPError(http.StatusNotFound)
	}
	return nil
}

func fediverseBlocksPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	db := solitudes.System.DB
	var total int64
	if err := db.Model(&model.FediverseBlock{}).Count(&total).Error; err != nil {
		return err
	}
	var blocks []model.FediverseBlock
	if err := db.Order("created_at DESC, id").Limit(fediverseAdminPageSize).Offset((page - 1) * fediverseAdminPageSize).Find(&blocks).Error; err != nil {
		return err
	}
	return renderFediverseAdmin(writer, httpRequest, "admin/fediverse_blocks", "blocks", viewData{
		"blocks": blocks, "total": total,
		"navigation": countedNavigation(writer, httpRequest, "page", page, total, fediverseAdminPageSize, ""),
	})
}

// createFediverseBlock blocks a server or one remote account and removes
// what it already has here (follows, queued deliveries).
func createFediverseBlock(writer http.ResponseWriter, httpRequest *http.Request) error {
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	// An actor may live at the server root. Never infer a server-wide
	// block from the URL of the account the moderator selected.
	raw := formValue(httpRequest, "target")
	kind, target, err := parseBlockTarget(raw)
	switch formValue(httpRequest, "kind") {
	case model.FediverseBlockActor:
		kind = model.FediverseBlockActor
		target, err = model.NormalizeBlockTarget(kind, raw)
		if len(raw) > 2048 || len(target) > 2048 || validateFetchURL(raw) != nil {
			err = errInvalidBlockTarget
		}
	case model.FediverseBlockDomain:
		if kind != model.FediverseBlockDomain {
			err = errInvalidBlockTarget
		}
	case "": // Manual input accepts a domain or an actor URL.
	default:
		err = errInvalidBlockTarget
	}
	if err != nil {
		return newHTTPError(http.StatusBadRequest, tr.T("fediverse_block_invalid"))
	}
	reason := formValue(httpRequest, "reason")
	if len(reason) > 500 {
		return newHTTPError(http.StatusBadRequest)
	}
	block := model.FediverseBlock{Kind: kind, Target: target, Reason: reason}
	created := false
	// Saved with its audit record (see moderationRecord).
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Where(model.FediverseBlock{Target: target}).FirstOrCreate(&block)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		created = true
		return auditModeration(writer, httpRequest, "fediverse.block.create", block.ID, blockAuditHost(block.Target)).writeIn(tx)
	}); err != nil {
		return err
	}
	// The cleanup runs once the block is saved (it reads the saved
	// blocks), for this block and any whose cleanup failed before.
	// Failed, it runs again every hour and when the block is submitted
	// again (see FediverseBlock.CleanedAt): submitted again, a block whose
	// cleanup had failed was answered "already blocked" and never cleaned
	// up.
	if err := cleanUpAfterBlocks(); err != nil {
		log.Printf("fediverse block %s: cleanup: %v", block.ID, err)
		return newHTTPError(http.StatusServiceUnavailable, tr.T("fediverse_block_cleanup_pending", target))
	}
	if !created {
		return newHTTPError(http.StatusConflict, tr.T("fediverse_block_exists", target))
	}
	return writeStatus(writer, http.StatusNoContent)
}

// blockAuditHost is the server a block names: the domain itself, or the
// host of a blocked account's address.
func blockAuditHost(target string) string {
	if host := auditHost(target); host != "" {
		return host
	}
	return target
}

func deleteFediverseBlock(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := deleteFediverseBlockByID(routeParam(httpRequest, "id"), func(block *model.FediverseBlock) moderationRecord {
		return auditModeration(writer, httpRequest, "fediverse.block.delete", block.ID, blockAuditHost(block.Target))
	}); err != nil {
		return err
	}
	return writeStatus(writer, http.StatusNoContent)
}

// deleteFediverseBlockByID lifts a block, with the audit record record
// makes of it (see moderationRecord): 404 when there is no such block.
func deleteFediverseBlockByID(id string, record func(block *model.FediverseBlock) moderationRecord) error {
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	// Lifting a block before cleanup could revive a private audience.
	var outstanding int64
	if err := solitudes.System.DB.Model(&model.FediverseBlock{}).Where("id=? AND cleaned_at IS NULL", id).Count(&outstanding).Error; err != nil {
		return err
	}
	if outstanding > 0 && cleanUpAfterBlocks() != nil {
		return newHTTPError(http.StatusServiceUnavailable)
	}
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var block model.FediverseBlock
		if err := tx.Clauses(lockForUpdate).Take(&block, "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(http.StatusNotFound)
			}
			return err
		}
		if block.CleanedAt == nil {
			return newHTTPError(http.StatusServiceUnavailable)
		}
		if err := tx.Delete(&model.FediverseBlock{}, "id = ?", id).Error; err != nil {
			return err
		}
		return record(&block).writeIn(tx)
	})
}
