package router

import (
	"errors"
	"net/http"
	"slices"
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
	"github.com/naiba/solitudes/pkg/siteurl"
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
	return db.Model(&model.Webmention{}).Joins("JOIN articles a ON a.id=webmentions.article_id").Where("a.author_id=? AND a.visibility='public' AND "+visibleArticleReaction+" AND NOT (coalesce(remote_actor_id,'')=ANY(coalesce(?::text[],ARRAY[]::text[])))", a.ID, hidden)
}

func localArticleLikes(db *gorm.DB, a *model.Account) *gorm.DB {
	return db.Model(&model.ArticleLike{}).Joins("JOIN articles a ON a.id=article_likes.article_id").
		Where("a.author_id=? AND a.visibility='public' AND a.template_id=?", a.ID, solitudes.ArticleTemplateID)
}

func notificationReplies(db *gorm.DB, a *model.Account) *gorm.DB {
	hidden := hiddenNotificationActors(a)
	return publicCommentRows(db).Joins("JOIN articles a ON a.id=comments.article_id LEFT JOIN comments parent ON parent.id=comments.reply_to").Where("NOT EXISTS (SELECT 1 FROM article_actions m WHERE m.kind='mute' AND m.account_id=? AND m.article_id=a.id)", a.ID).Where("a.visibility='public' AND (a.author_id=? OR parent.account_id=?) AND comments.account_id IS DISTINCT FROM ? AND NOT (coalesce(comments.remote_author_url,'')=ANY(coalesce(?::text[],ARRAY[]::text[])))", a.ID, a.ID, a.ID, hidden)
}

// Derive the badge and list from the same bounded snapshot. Only the fields
// needed for a notice cross the union, never bodies or private messages.
func readerNotifications(db *gorm.DB, a *model.Account) ([]readerNotice, error) {
	federated := isFederated(a)
	limit := dashboardPreviewLimit
	if federated {
		limit = notificationLimit
	}
	var sources []any
	add := func(q *gorm.DB) {
		sources = append(sources, q.Order("happened_at DESC,event_id DESC").Limit(limit))
	}
	if a.Role.CanPublish() {
		add(localArticleLikes(db, a).Joins("JOIN accounts liker ON liker.id=article_likes.account_id").
			Where("article_likes.account_id<>?", a.ID).
			Select("article_likes.created_at AS happened_at, article_likes.id::text AS event_id, 'local' AS origin, 'like' AS kind, liker.nickname AS name, a.slug AS target"))
		add(db.Model(&model.ArticleAction{}).Joins("JOIN articles a ON a.id=article_actions.article_id JOIN accounts sharer ON sharer.id=article_actions.account_id").
			Where("a.author_id=? AND a.visibility='public' AND article_actions.kind='announce' AND sharer.id<>? AND sharer.disabled_at IS NULL", a.ID, a.ID).
			Select("article_actions.created_at AS happened_at, article_actions.id::text AS event_id, 'boost' AS origin, 'repost' AS kind, sharer.nickname AS name, a.slug AS target"))
		add(notificationReactions(db, a).
			Select("webmentions.created_at AS happened_at, webmentions.id::text AS event_id, 'reaction' AS origin, webmentions.type AS kind, webmentions.author_name AS name, a.slug AS target"))
	}
	// A public reaction is a notification for the comment writer, including a
	// reader without publishing privileges. Duplicate activity IDs must not
	// create extra badges, and a hidden ancestor hides its whole discussion.
	add(publicCommentRows(db).Joins("JOIN articles a ON a.id=comments.article_id JOIN comment_reactions cl ON cl.comment_id=comments.id LEFT JOIN accounts liker ON liker.id=cl.account_id").
		Where("comments.account_id=? AND cl.account_id IS DISTINCT FROM ? AND NOT cl.held_while_closed AND a.visibility='public'", a.ID, a.ID).
		Where("NOT EXISTS (SELECT 1 FROM article_actions m WHERE m.kind='mute' AND m.account_id=? AND m.article_id=a.id)", a.ID).
		Where("NOT (coalesce(cl.remote_actor_id,'')=ANY(coalesce(?::text[],ARRAY[]::text[])))", hiddenNotificationActors(a)).
		Where("cl.account_id IS NOT NULL OR NOT EXISTS (SELECT 1 FROM comment_reactions prev WHERE prev.comment_id=cl.comment_id AND prev.kind=cl.kind AND prev.remote_actor_id=cl.remote_actor_id AND NOT prev.held_while_closed AND (prev.created_at,prev.id)<(cl.created_at,cl.id))").
		Select("cl.created_at AS happened_at, cl.id::text AS event_id, 'comment_like' AS origin, CASE WHEN cl.kind='announce' THEN 'repost' ELSE 'comment_like' END AS kind, coalesce(liker.nickname,nullif(cl.author_name,''),cl.remote_actor_id) AS name, a.slug||'/'||comments.id::text AS target"))
	replies := notificationReplies(db, a)
	if !a.Role.CanPublish() {
		replies = replies.Where("parent.account_id=?", a.ID)
	}
	const replyAuthor = "LEFT JOIN accounts writer ON writer.id=comments.account_id"
	add(replies.Joins(replyAuthor).Select(
		"comments.created_at AS happened_at, comments.id::text AS event_id, 'article' AS origin, 'reply' AS kind, coalesce(nullif(writer.nickname,''),comments.nickname) AS name, a.slug AS target"))
	if federated {
		hidden := hiddenNotificationActors(a)
		add(db.Model(&model.QuoteGrant{}).Joins("JOIN articles a ON quote_grants.target=?||a.id::text||CASE WHEN a.federation_generation>0 THEN '/g'||a.federation_generation::text ELSE '' END", articleObjectID("")).
			Where("quote_grants.account_id=? AND a.author_id=? AND a.visibility='public' AND quote_grants.state='approved' AND quote_grants.public AND quote_grants.actor<>?", a.ID, a.ID, actorID(a.ID)).
			Where("NOT (quote_grants.actor=ANY(coalesce(?::text[],ARRAY[]::text[])))", hidden).
			Select("quote_grants.created_at AS happened_at,quote_grants.id::text AS event_id,'quote' AS origin,'quote' AS kind,quote_grants.actor AS name,a.slug AS target"))
		add(db.Model(&model.FediverseFollower{}).
			Where("account_id=? AND NOT pending AND NOT (actor_id=ANY(coalesce(?::text[],ARRAY[]::text[])))", a.ID, hidden).
			Select("created_at AS happened_at, follow_id AS event_id, 'follow' AS origin, 'follow' AS kind, actor_id AS name, actor_id AS target"))
		// Inbox replies have a remote post instead of an article. Match the
		// member's comment on the same post. A crawler copy may also carry
		// a mention, which should not produce a second notification.
		add(publicCommentRows(db).Joins(replyAuthor).
			Joins("JOIN comments parent ON parent.id=comments.reply_to AND parent.remote_post_id=comments.remote_post_id JOIN remote_posts p ON p.id=comments.remote_post_id").
			Where("parent.account_id=? AND comments.account_id IS DISTINCT FROM ? AND p.kind='fediverse' AND p.visibility IN ('public','unlisted') AND NOT "+hiddenPostBranch("p.id"), a.ID, a.ID).
			Where("NOT (coalesce(comments.remote_author_url,'')=ANY(coalesce(?::text[],ARRAY[]::text[]))) AND NOT (p.author_id=ANY(coalesce(?::text[],ARRAY[]::text[])))", hidden, pq.Array(a.BlockedActors)).
			Select("comments.created_at AS happened_at, comments.id::text AS event_id, 'discussion' AS origin, 'reply' AS kind, coalesce(nullif(writer.nickname,''),comments.nickname) AS name, p.id::text AS target"))
		add(db.Model(&model.RemotePostRecipient{}).Joins("JOIN remote_posts p ON p.id=remote_post_recipients.post_id").
			Where("NOT "+hiddenPostBranch("p.id")+" AND NOT EXISTS (SELECT 1 FROM comments c JOIN comments parent ON parent.id=c.reply_to AND parent.remote_post_id=c.remote_post_id WHERE parent.account_id=? AND c.remote_id=p.object_id AND c.remote_author_url=p.author_id AND NOT c.private)", a.ID).
			Where("remote_post_recipients.account_id=? AND (mentioned OR (public_mention AND p.visibility IN ('public','unlisted'))) AND NOT held_as_spam AND p.deleted_at IS NULL AND NOT (p.author_id=ANY(coalesce(?::text[],ARRAY[]::text[])))", a.ID, hidden).
			Select("received_at AS happened_at, p.id::text AS event_id, 'mention' AS origin, 'mention' AS kind, p.author_name AS name, p.id::text AS target"))
	}
	var rows []struct {
		HappenedAt                          time.Time
		EventID, Origin, Kind, Name, Target string
	}
	query := "SELECT * FROM ((?)" + strings.Repeat(" UNION ALL (?)", len(sources)-1) + ") AS events ORDER BY happened_at DESC,origin,event_id DESC LIMIT ?"
	if err := db.Raw(query, append(sources, limit)...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	notices := make([]readerNotice, 0, len(rows))
	for _, row := range rows {
		id := row.EventID
		n := readerNotice{At: row.HappenedAt, Kind: row.Kind, Name: row.Name}
		switch row.Origin {
		case "local":
			n.Key, n.Link = "like:"+id, siteurl.ArticlePath(row.Target)+"#article-like"
		case "boost", "quote":
			n.Key, n.Link = row.Origin+":"+id, siteurl.ArticlePath(row.Target)+"#article-like"
		case "comment_like":
			slug, comment, _ := strings.Cut(row.Target, "/")
			n.Key, n.Link = "comment-like:"+id, siteurl.ArticlePath(slug)+"?thread="+comment+"#comment-"+comment
		case "reaction":
			n.Key, n.Link = "reaction:"+id, siteurl.ArticlePath(row.Target)
		case "article":
			n.Key, n.Link = "reply:"+id, siteurl.ArticlePath(row.Target)+"?thread="+id+"#comment-"+id
		case "follow":
			n.Key = secretHash(row.Name + "\x00" + id + "\x00" + row.HappenedAt.UTC().Format(time.RFC3339Nano))
			n.Link = externalLink(row.Target)
		case "discussion":
			n.Key, n.Link = "reply:"+id, "/following/posts/"+row.Target+"?focus_post="+row.Target+"&focus="+id+"#d-"+id
		case "mention":
			n.Key, n.Link = "mention:"+id, "/following/posts/"+row.Target
		}
		notices = append(notices, n)
	}
	return notices, nil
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
	a := currentAccount(w, r)
	db := solitudes.System.DB.WithContext(r.Context())
	var saved []remotePostView
	// IDs, never copies. A bookmark cannot restore a revoked subscription.
	page, err := listPage(queryValue(r, "page"))
	if err != nil {
		return err
	}
	localPage, err := listPage(queryValue(r, "local_page"))
	if err != nil {
		return err
	}
	var local []model.Article
	var localCount int64
	q := db.Model(&model.Article{}).Joins("JOIN article_actions s ON s.article_id=articles.id").Where("s.account_id=? AND s.kind='save' AND articles.visibility='public' AND articles.template_id=?", a.ID, solitudes.ArticleTemplateID)
	if err := q.Count(&localCount).Error; err != nil {
		return err
	}
	if err := q.Select("articles.id,articles.title,articles.slug,articles.federation_generation,articles.generated_note_title").Order("s.created_at DESC,articles.id").Limit(followingPageSize).Offset((localPage - 1) * followingPageSize).Find(&local).Error; err != nil {
		return err
	}
	remoteIDs := a.SavedPosts
	if !isFederated(a) {
		remoteIDs = nil
	}
	offset := min((page-1)*followingPageSize, len(remoteIDs))
	for _, id := range remoteIDs[offset:min(offset+followingPageSize, len(remoteIDs))] {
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
		"tab": "saved", "federated": isFederated(a), "saved": saved, "local_saved": local, "local_navigation": countedNavigation(w, r, "local_page", localPage, localCount, followingPageSize, "saved"),
		"navigation": countedNavigation(w, r, "page", page, int64(len(remoteIDs)), followingPageSize, "saved"),
	})
}

func followedTagsPage(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	db := solitudes.System.DB.WithContext(r.Context())
	var posts []model.Article
	if a.FollowNotes || len(a.FollowedTags) > 0 {
		if err := db.Select("id,slug,title,generated_note_title").Where("visibility='public' AND (tags && ?::varchar[] OR (? AND object_type IN ('Note','Question')))", pq.Array(a.FollowedTags), a.FollowNotes).Order("created_at DESC,id DESC").Limit(30).Find(&posts).Error; err != nil {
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
	account := currentAccount(w, r)
	var names []string
	if len(account.FeaturedAccounts) > 0 {
		if err := solitudes.System.DB.Model(&model.Account{}).Where("id IN ?", []string(account.FeaturedAccounts)).Order("username").Pluck("username", &names).Error; err != nil {
			return err
		}
	}
	return followingRender(w, r, "admin/interaction_settings", followingTr(r).T("interaction_settings"), viewData{"federated": true, "featured_tags": strings.Join(account.FeaturedTags, ", "), "featured_accounts": strings.Join(names, ", ")})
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
	return followingRender(w, r, "admin/account_statuses", followingTr(r).T("quick_note_publish"), viewData{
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
	case "follow_notes", "unfollow_notes":
		destination = followedTagsPath
		err = db.Model(&model.Account{}).Where("id=?", a.ID).UpdateColumn("follow_notes", action == "follow_notes").Error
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
