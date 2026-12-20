package router

import (
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func isMissingLibraryPost(err error) bool {
	var e *httpError
	return errors.As(err, &e) && e.Code == 404
}

const (
	libraryPath             = "/following/library"
	savedPostsPath          = "/following/saved"
	followedTagsPath        = "/following/tags"
	accountStatusesPath     = "/account/statuses"
	interactionSettingsPath = "/account/interactions"
)

type readerNotice struct {
	At               time.Time
	Key              string
	Kind, Name, Link string
}

const notificationLimit = 40

func hiddenNotificationActors(a *model.Account) any {
	return pq.Array(append(slices.Clone(a.MutedActors), a.BlockedActors...))
}

// The dashboard and library must agree when a response is held, hidden
// with a parent, muted, withdrawn or attached to a non-public article.
func notificationReactions(db *gorm.DB, a *model.Account) *gorm.DB {
	hidden := hiddenNotificationActors(a)
	return db.Model(&model.Webmention{}).Joins("JOIN articles a ON a.id=webmentions.article_id").Where("a.author_id=? AND a.visibility='public' AND status='verified' AND NOT is_spam AND NOT held_while_closed AND NOT (coalesce(remote_actor_id,'')=ANY(coalesce(?::text[],ARRAY[]::text[])))", a.ID, hidden)
}

func notificationReplies(db *gorm.DB, a *model.Account) *gorm.DB {
	hidden := hiddenNotificationActors(a)
	return publicCommentRows(db).Joins("JOIN articles a ON a.id=comments.article_id LEFT JOIN comments parent ON parent.id=comments.reply_to").Where("a.visibility='public' AND (a.author_id=? OR parent.account_id=?) AND comments.account_id IS DISTINCT FROM ? AND NOT (coalesce(comments.remote_author_url,'')=ANY(coalesce(?::text[],ARRAY[]::text[])))", a.ID, a.ID, a.ID, hidden)
}

func articleNotifications(db *gorm.DB, a *model.Account, limit int) ([]readerNotice, error) {
	var notices []readerNotice
	if a.Role.CanPublish() {
		var reactions []model.Webmention
		if err := notificationReactions(db, a).Select("webmentions.id, webmentions.article_id, webmentions.created_at, webmentions.type, webmentions.author_name").Preload("Article", selectNoticeArticle).Order("webmentions.created_at DESC, webmentions.id DESC").Limit(limit).Find(&reactions).Error; err != nil {
			return nil, err
		}
		for _, m := range reactions {
			if m.Article != nil && m.Article.Public() {
				notices = append(notices, readerNotice{m.CreatedAt, "reaction:" + m.ID, m.Type, m.AuthorName, articlePathOf(m.Article)})
			}
		}
	}
	var answers []model.Comment
	q := notificationReplies(db, a)
	if !a.Role.CanPublish() {
		q = q.Where("parent.account_id=?", a.ID)
	}
	if err := q.Select("comments.id, comments.account_id, comments.article_id, comments.created_at, comments.nickname").Preload("Article", selectNoticeArticle).Preload("Account", func(db *gorm.DB) *gorm.DB { return db.Select("id", "nickname") }).Order("comments.created_at DESC, comments.id DESC").Limit(limit).Find(&answers).Error; err != nil {
		return nil, err
	}
	for _, c := range answers {
		if c.Article != nil && c.Article.Public() {
			notices = append(notices, readerNotice{c.CreatedAt, "reply:" + c.ID, "reply", c.PublicName(), articlePathOf(c.Article) + "?thread=" + c.ID + "#comment-" + c.ID})
		}
	}
	return notices, nil
}

func selectNoticeArticle(db *gorm.DB) *gorm.DB { return db.Select("id", "slug", "visibility") }

// Derive notifications from current grants, never from a saved snapshot of
// names, article titles or private messages.
func readerNotifications(db *gorm.DB, a *model.Account) ([]readerNotice, error) {
	limit := notificationLimit
	federated := isFederated(a)
	if !federated {
		limit = dashboardPreviewLimit
	}
	notices, err := articleNotifications(db, a, limit)
	if err != nil {
		return nil, err
	}
	if federated {
		hidden := hiddenNotificationActors(a)
		var following []model.FediverseFollower
		if err := db.Where("account_id=? AND NOT pending AND NOT (actor_id=ANY(coalesce(?::text[],ARRAY[]::text[])))", a.ID, hidden).Order("created_at DESC, actor_id").Limit(limit).Find(&following).Error; err != nil {
			return nil, err
		}
		for _, f := range following {
			notices = append(notices, readerNotice{f.CreatedAt, secretHash(f.ActorID + "\x00" + f.FollowID + "\x00" + f.CreatedAt.UTC().Format(time.RFC3339Nano)), "follow", f.ActorID, externalLink(f.ActorID)})
		}
		var mentions []model.RemotePostRecipient
		if err := db.Joins("JOIN remote_posts p ON p.id=remote_post_recipients.post_id").Where("remote_post_recipients.account_id=? AND (mentioned OR (public_mention AND p.visibility IN ('public','unlisted'))) AND NOT held_as_spam AND p.deleted_at IS NULL AND NOT (p.author_id=ANY(coalesce(?::text[],ARRAY[]::text[])))", a.ID, hidden).Preload("Post", func(db *gorm.DB) *gorm.DB { return db.Select("id", "author_name", "deleted_at") }).Order("received_at DESC, remote_post_recipients.post_id DESC").Limit(limit).Find(&mentions).Error; err != nil {
			return nil, err
		}
		for _, x := range mentions {
			if x.Post != nil && x.Post.DeletedAt == nil {
				notices = append(notices, readerNotice{x.ReceivedAt, "mention:" + x.PostID, "mention", x.Post.AuthorName, "/following/posts/" + x.PostID})
			}
		}
	}
	sort.SliceStable(notices, func(i, j int) bool { return notices[i].At.After(notices[j].At) })
	return notices[:min(limit, len(notices))], nil
}

func unreadNotifications(a *model.Account, notices []readerNotice) int {
	count := 0
	for _, n := range notices {
		if !slices.Contains(a.SeenNotifications, n.Key) {
			count++
		}
	}
	return count
}

// A timestamp would hide older replies approved after a visit. Merge only
// events actually rendered, retaining two windows for concurrent visits.
func acknowledgeNotifications(db *gorm.DB, accountID string, notices []readerNotice) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var current model.Account
		if err := tx.Clauses(lockForUpdate).Select("seen_notifications").Take(&current, "id=?", accountID).Error; err != nil {
			return err
		}
		var keys pq.StringArray
		for _, notice := range notices {
			keys = append(keys, notice.Key)
		}
		for _, key := range current.SeenNotifications {
			if len(keys) >= 2*notificationLimit {
				break
			}
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
		return tx.Model(&model.Account{}).Where("id=?", accountID).UpdateColumn("seen_notifications", keys).Error
	})
}

func readerLibrary(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	db := solitudes.System.DB.WithContext(r.Context())
	notices, err := readerNotifications(db, a)
	if err != nil {
		return err
	}
	var requests []model.FediverseFollower
	if err := db.Where("account_id=? AND pending", a.ID).Order("created_at").Limit(100).Find(&requests).Error; err != nil {
		return err
	}
	var quotes []model.QuoteGrant
	quotePage, err := listPage(queryValue(r, "quotes_page"))
	if err != nil {
		return err
	}
	scope := db.Model(&model.QuoteGrant{}).Where("account_id=? AND state IN ('pending','approved')", a.ID)
	var quoteCount int64
	if err := scope.Count(&quoteCount).Error; err != nil {
		return err
	}
	if err := scope.Order("state DESC,created_at DESC,id").Limit(30).Offset((quotePage - 1) * 30).Find(&quotes).Error; err != nil {
		return err
	}
	return renderFollowingPage(w, r, "admin/reader_library", followingTr(r).T("reader_library"), viewData{
		"tab": "library", "federated": true, "notices": notices, "pending": requests,
		"quotes": quotes, "quote_navigation": countedNavigation(w, r, "quotes_page", quotePage, quoteCount, 30, "quotes"),
	}, followingReceipts{notices: notices})
}

// Bookmarks require a fresh access check per post. Keep those reads off
// the notifications, settings and publishing pages.
func savedPostsPage(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	db := solitudes.System.DB.WithContext(r.Context())
	var saved []remotePostView
	// IDs, never copies. A bookmark cannot restore a revoked subscription.
	page, err := listPage(queryValue(r, "page"))
	if err != nil {
		return err
	}
	offset := min((page-1)*followingPageSize, len(a.SavedPosts))
	for _, id := range a.SavedPosts[offset:min(offset+followingPageSize, len(a.SavedPosts))] {
		p, err := remotePostFor(db, a, id)
		if err == nil && p.DeletedAt == nil {
			saved = append(saved, newRemotePostView(*p))
		} else if err == nil || isMissingLibraryPost(err) {
			saved = append(saved, remotePostView{Post: model.RemotePost{ID: id}})
		} else {
			return err
		}
	}
	return followingRender(w, r, "admin/saved_posts", followingTr(r).T("saved_reading"), viewData{
		"tab": "saved", "federated": true, "saved": saved,
		"navigation": countedNavigation(w, r, "page", page, int64(len(a.SavedPosts)), followingPageSize, "saved"),
	})
}

func followedTagsPage(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	db := solitudes.System.DB.WithContext(r.Context())
	var posts []model.Article
	if len(a.FollowedTags) > 0 {
		if err := db.Select("id,slug,title,generated_note_title").Where("visibility='public' AND tags && ?::varchar[]", pq.Array(a.FollowedTags)).Order("created_at DESC,id DESC").Limit(30).Find(&posts).Error; err != nil {
			return err
		}
	}
	return followingRender(w, r, "admin/followed_tags", followingTr(r).T("tag_watch"), viewData{
		"tab": "tags", "federated": true, "tag_posts": posts,
	})
}

func interactionSettingsPage(w http.ResponseWriter, r *http.Request) error {
	if _, err := requireFederatedMember(w, r); err != nil {
		return err
	}
	return followingRender(w, r, "admin/interaction_settings", followingTr(r).T("interaction_settings"), viewData{"federated": true})
}

func accountStatusesPage(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	db := solitudes.System.DB.WithContext(r.Context())
	// Every published status must remain reachable for withdrawal, including older pages.
	const statusPageSize = 30
	statusPage, err := listPage(queryValue(r, "statuses_page"))
	if err != nil {
		return err
	}
	var total int64
	history := db.Model(&model.FederatedStatus{}).Where("account_id=?", a.ID)
	if err := history.Count(&total).Error; err != nil {
		return err
	}
	var statuses []model.FederatedStatus
	if err := history.Order("created_at DESC,id DESC").Offset((statusPage - 1) * statusPageSize).Limit(statusPageSize).Find(&statuses).Error; err != nil {
		return err
	}
	return followingRender(w, r, "admin/account_statuses", followingTr(r).T("status_recent"), viewData{
		"federated": true, "statuses": statuses,
		"status_navigation": countedNavigation(w, r, "statuses_page", statusPage, total, statusPageSize, "statuses"),
	})
}

func updateLibrary(w http.ResponseWriter, r *http.Request) error {
	// Do not grant library access to a reader to accept a ballot.
	if a := currentAccount(w, r); isReaderActor(a) && formValue(r, "action") == "vote" {
		id := strings.TrimSpace(formValue(r, "id"))
		if err := castRemoteBallot(r, a, id); err != nil {
			return readerPollError(r, err)
		}
		return redirectResponse(w, r, readerPollPath(id), http.StatusSeeOther)
	}
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(formValue(r, "id"))
	action := formValue(r, "action")
	// Use the action to choose a local destination. An approval request
	// belongs in notifications, but the policy belongs in account settings.
	destination := libraryPath
	db := solitudes.System.DB.WithContext(r.Context())
	switch action {
	case "quote_policy", "quote_approve", "quote_reject", "quote_revoke":
		err = decideQuote(a, id, action)
		if action == "quote_policy" {
			destination = interactionSettingsPath + "#quotes"
		} else {
			destination = libraryPath + "#quotes"
		}
	case "vote":
		err = castRemoteBallot(r, a, id)
		destination = "/following/posts/" + id
	case "publish_status":
		if formValue(r, "audience") == model.AudiencePublic {
			return publishPublicQuote(w, r, a)
		}
		err = publishStatus(r, a)
		destination = accountStatusesPath + "#statuses"
	case "withdraw_status":
		err = changeOwnedStatus(a, id, removeStatus)
		destination = accountStatusesPath + "#statuses"
	case "close_poll":
		err = changeOwnedStatus(a, id, closeStatusPoll)
		destination = accountStatusesPath + "#statuses"
	case "pin", "unpin":
		destination = profilePath(a)
		err = setFeatured(a, id, action == "pin")
	case "approve", "reject":
		followID := formValue(r, "follow")
		var f model.FediverseFollower
		if err := db.Take(&f, "account_id=? AND actor_id=? AND follow_id=? AND pending", a.ID, id, followID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(409)
			}
			return err
		}
		if action == "approve" {
			actor, e := remoteActorFromCache(id)
			if e != nil {
				return e
			}
			err = decideFollow(activitypub.Object{"id": followID, "actor": id, "type": "Follow", "object": actorID(a.ID)}, actor, a, true)
		} else {
			err = removeFollowerOnce(a.ID, id, nil, blockedHostsAmong, followID)
		}
	case "approval", "alias", "move":
		err = changeActorSettings(r, a, action, id)
		destination = interactionSettingsPath + "#migration"
		if action == "approval" {
			destination = interactionSettingsPath + "#followers"
		}
	case "group", "group_create", "group_rename", "group_up", "group_down", "group_delete":
		destination, err = changeSourceGroups(db, r, a.ID, action, id)
	case "save", "unsave", "mute", "unmute", "block", "unblock", "tag", "untag":
		err = updateReaderList(db, a, action, id)
		switch action {
		case "save", "unsave":
			destination = savedPostsPath
		case "tag", "untag":
			destination = followedTagsPath
		default:
			destination = interactionSettingsPath + "#moderation"
		}
	default:
		return newHTTPError(400)
	}
	if err != nil {
		return err
	}
	return redirectResponse(w, r, destination, http.StatusSeeOther)
}

func validLibraryText(s string, n int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= n && !strings.ContainsAny(s, "\r\n\x00")
}

func updateReaderList(db *gorm.DB, a *model.Account, action, id string) error {
	columns := map[string]string{"save": "saved_posts", "mute": "muted_actors", "block": "blocked_actors", "tag": "followed_tags"}
	kind, remove := strings.CutPrefix(action, "un")
	column := columns[kind]
	if id == "" || !validLibraryText(id, 2048) || column == "" {
		return newHTTPError(400)
	}
	var undo *preparedDelivery
	var source model.FollowedSource
	switch kind {
	case "save":
		if uuid.Validate(id) != nil {
			return newHTTPError(400)
		}
		if !remove {
			p, err := remotePostFor(db, a, id)
			if err != nil {
				return err
			}
			if p.DeletedAt != nil {
				return newHTTPError(404)
			}
		}
	case "tag":
		id = strings.TrimPrefix(id, "#")
		if !validTagParam(id) || !validLibraryText(id, 255) {
			return newHTTPError(400)
		}
	default:
		if validateFetchURL(id) != nil {
			return newHTTPError(400)
		}
		if action == "block" {
			err := db.Take(&source, "account_id=? AND kind='fediverse' AND target=?", a.ID, id).Error
			if err == nil {
				undo, err = unfollowDelivery(&source)
				if err != nil {
					return err
				}
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
	}
	work := &outgoingWork{}
	work.deliver(undo)
	return saveAndSend(work, func(tx *gorm.DB) error {
		var current model.Account
		if err := tx.Clauses(lockForUpdate).Take(&current, "id=?", a.ID).Error; err != nil {
			return err
		}
		if !isFederated(&current) {
			return newHTTPError(403)
		}
		entries := map[string]pq.StringArray{"saved_posts": current.SavedPosts, "muted_actors": current.MutedActors, "blocked_actors": current.BlockedActors, "followed_tags": current.FollowedTags}[column]
		entries = slices.DeleteFunc(entries, func(v string) bool { return v == id })
		if !remove {
			if len(entries) >= 500 {
				return newHTTPError(409)
			}
			entries = append(pq.StringArray{id}, entries...)
		}
		if action == "block" {
			if err := lockRemoteObject(tx, id, "incoming follows"); err != nil {
				return err
			}
			var follower model.FediverseFollower
			err := tx.Take(&follower, "account_id=? AND actor_id=?", a.ID, id).Error
			if err == nil {
				if err := revokeRemoteCreate(tx, id, "follow:"+follower.FollowID); err != nil {
					return err
				}
				if err := cancelFollowAccept(tx, a.ID, id, follower.FollowID); err != nil {
					return err
				}
				if err := tx.Delete(&follower).Error; err != nil {
					return err
				}
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			result := tx.Where("account_id=? AND kind='fediverse' AND target=? AND follow_activity_id=?", a.ID, id, source.FollowActivityID).Delete(&model.FollowedSource{})
			if result.Error != nil {
				return result.Error
			}
			var count int64
			if err := tx.Model(&model.FollowedSource{}).Where("account_id=? AND kind='fediverse' AND target=?", a.ID, id).Count(&count).Error; err != nil {
				return err
			}
			if count != 0 {
				return newHTTPError(409)
			}
			if err := expireQuoteGrants(tx, work, "account_id=? AND actor=?", a.ID, id); err != nil {
				return err
			}
			if err := retireQuotes(tx, work, a.ID, id, ""); err != nil {
				return err
			}
			if err := tx.Where("account_id=? AND activity='Vote' AND ?=ANY(named_recipients)", a.ID, id).Delete(&model.FediverseDelivery{}).Error; err != nil {
				return err
			}
			if err := retireActorInteractions(tx, a.ID, id); err != nil {
				return err
			}
			// Unblocking must never reauthorize an earlier private message.
			// Keep independent grants for the other group members and senders.
			scope := tx.Where("account_id=?", a.ID).Where(model.RecipientMatchSQL(model.PrivateRecipientsSQL, "?"), id, id).Session(&gorm.Session{})
			if err := forgetPrivateRecipients(scope, func(actor string) bool { return actor == id }); err != nil {
				return err
			}
		}
		return tx.Model(&current).UpdateColumn(column, entries).Error
	})
}

// The account lock serializes this cleanup with new reactions and recipient
// grants. An old Create must not recreate a dismissed message or mention
// after unblocking, and a queued Like or Announce must not survive the block.
func retireActorInteractions(tx *gorm.DB, accountID, actor string) error {
	var posts []model.RemotePost
	if err := tx.Select("id,object_id,author_id,visibility").
		Where("author_id=? AND EXISTS (SELECT 1 FROM remote_reactions r WHERE r.post_id=remote_posts.id AND r.account_id=?)", actor, accountID).
		Order("id").Find(&posts).Error; err != nil {
		return err
	}
	for i := range posts {
		if err := withdrawPostReactions(tx, &posts[i], accountID); err != nil {
			return err
		}
	}

	var objects []string
	if err := tx.Raw(`DELETE FROM remote_post_recipients x USING remote_posts p
        WHERE x.post_id=p.id AND p.author_id=? AND x.account_id=? RETURNING p.object_id`, actor, accountID).Scan(&objects).Error; err != nil || len(objects) == 0 {
		return err
	}
	removed := make([]model.RemoteObjectRevocation, 0, len(objects))
	for _, object := range objects {
		removed = append(removed, model.RemoteObjectRevocation{Key: remoteObjectKey(actor, removedMessageKey(accountID, object))})
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(removed, 500).Error
}

func setFeatured(a *model.Account, id string, pinned bool) error {
	if uuid.Validate(id) != nil {
		return newHTTPError(400)
	}
	db := solitudes.System.DB
	var post model.Article
	if err := db.Take(&post, "id=? AND author_id=? AND visibility='public' AND template_id=?", id, a.ID, solitudes.ArticleTemplateID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(404)
		}
		return err
	}
	if post.Pinned == pinned {
		return nil
	}
	kind := "Remove"
	if pinned {
		kind = "Add"
	}
	inboxes, err := followerInboxes(a.ID)
	if err != nil {
		return err
	}
	actor := actorID(a.ID)
	delivery, err := prepareFollowerDelivery(a.ID, inboxes, withContext(map[string]any{"type": kind, "id": newActivityID(a.ID), "actor": actor, "object": articleObjectIDOf(&post), "target": actor + "/featured", "to": []string{activitypub.PublicAudience}, "cc": []string{actor + "/followers"}}))
	if err != nil {
		return err
	}
	work := &outgoingWork{}
	work.deliver(delivery)
	return saveAndSend(work, func(tx *gorm.DB) error {
		q := tx.Model(&model.Article{}).Where("id=? AND author_id=? AND visibility='public' AND template_id=? AND federation_generation=? AND pinned<>?", id, a.ID, solitudes.ArticleTemplateID, post.FederationGeneration, pinned).UpdateColumn("pinned", pinned)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected == 0 {
			return newHTTPError(409)
		}
		return tx.Where("account_id=? AND object_id=? AND activity IN ('Add','Remove')", a.ID, articleObjectIDOf(&post)).Delete(&model.FediverseDelivery{}).Error
	})
}
