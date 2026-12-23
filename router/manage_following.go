package router

import (
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// hostOfColumn is the SQL for the host name of an address column. The
// pattern has no question mark: gorm reads every "?" in a condition as a
// placeholder, and "https?" swallowed the host argument (a syntax error).
func hostOfColumn(column string) string {
	// Strip the port before the brackets. Splitting at a colon grouped
	// unrelated IPv6 sites under one destructive purge action.
	return "trim(both '[]' from regexp_replace(" + queueHostSQL(column) + ", ':[0-9]+$', ''))"
}

// adminFollowingView is one member follow, for the administrator.
type adminFollowingView struct {
	model.FollowedSource
	Nickname string
	Username *string
	Host     string
	Posts    int64
}

type followedHost struct {
	Host    string
	Follows int64
}

// fediverseFollowingPage lists what members follow on other sites, by site,
// member or state, so the administrator sees what the site subscribes to
// and acts on it (remove a follow, block a site, review its content).
func fediverseFollowingPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	db := solitudes.System.DB
	accountID, host, state := queryValue(httpRequest, "account"), strings.ToLower(strings.TrimSpace(queryValue(httpRequest, "host"))), queryValue(httpRequest, "state")
	if accountID != "" {
		if _, err := uuid.Parse(accountID); err != nil {
			return newHTTPError(http.StatusBadRequest)
		}
	}
	switch state {
	case "", model.FollowStatePending, model.FollowStateActive, model.FollowStateRefused, model.FollowStateFailing:
	default:
		return newHTTPError(http.StatusBadRequest)
	}
	if len(host) > 253 {
		return newHTTPError(http.StatusBadRequest)
	}
	var hosts []followedHost
	if err := db.Table("followed_sources").Select(hostOfColumn("target") + " AS host, count(*) AS follows").
		Group("host").Order("follows DESC, host").Limit(30).Scan(&hosts).Error; err != nil {
		return err
	}
	query := db.Table("followed_sources AS f").Joins("JOIN accounts AS a ON a.id = f.account_id")
	if accountID != "" {
		query = query.Where("f.account_id = ?", accountID)
	}
	if host != "" {
		query = query.Where(hostOfColumn("f.target")+" = ?", host)
	}
	if state != "" {
		query = query.Where("f.state = ?", state)
	}
	var total int64
	if err := query.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return err
	}
	var follows []adminFollowingView
	if err := query.Session(&gorm.Session{}).Select("f.*, a.nickname, a.username, " + hostOfColumn("f.target") + " AS host, " +
		// Several boosts can grant the same post. Count it once, with the same grant as the list.
		"(SELECT count(DISTINCT p.id) FROM remote_post_origins o JOIN remote_posts p ON p.id=o.post_id WHERE o.source = f.target AND " + visibleSourcePost("p") + ") AS posts").
		Order("f.created_at DESC, f.id").Limit(fediverseAdminPageSize).Offset((page - 1) * fediverseAdminPageSize).Scan(&follows).Error; err != nil {
		return err
	}
	var member *model.Account
	if accountID != "" {
		member = &model.Account{}
		if err := db.Select("id, nickname").Take(member, "id = ?", accountID).Error; err != nil {
			return newHTTPError(http.StatusNotFound)
		}
	}
	return renderFediverseAdmin(writer, httpRequest, "admin/fediverse_following", "following", viewData{
		"follows": follows, "hosts": hosts, "host": host, "state": state, "member": member, "total": total,
		"navigation": countedNavigation(writer, httpRequest, "page", page, total, fediverseAdminPageSize, ""),
	})
}

// removeMemberFollow ends one member follow on the administrator's behalf;
// the remote account is told, as when the member unfollows.
// record makes the audit record of it, written with it (see
// moderationRecord).
func removeMemberFollow(id string, record func(source *model.FollowedSource) moderationRecord) error {
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	var source model.FollowedSource
	if err := solitudes.System.DB.Take(&source, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return err
	}
	return unfollowSource(&source, record(&source))
}

func removeMemberFollowHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := removeMemberFollow(routeParam(httpRequest, "id"), func(source *model.FollowedSource) moderationRecord {
		return auditModeration(writer, httpRequest, "fediverse.following.remove", source.AccountID, auditHost(source.Target))
	}); err != nil {
		return err
	}
	finishModeration(httpRequest)
	return writeStatus(writer, http.StatusNoContent)
}

// clearMemberFollows ends every follow of one member.
func clearMemberFollows(writer http.ResponseWriter, httpRequest *http.Request) error {
	accountID := routeParam(httpRequest, "id")
	if _, err := uuid.Parse(accountID); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	var sources []model.FollowedSource
	if err := solitudes.System.DB.Where("account_id = ?", accountID).Find(&sources).Error; err != nil {
		return err
	}
	record := moderateInSteps(writer, httpRequest, "user.following.clear", accountID, "")
	for i := range sources {
		if err := unfollowSource(&sources[i], record); err != nil {
			return err
		}
	}
	finishModeration(httpRequest)
	return redirectResponse(writer, httpRequest, "/admin/users/"+accountID+"?following_cleared=1", http.StatusSeeOther)
}

// A GUID-only entry has no permalink. Use the subscription host even
// after its reading grant has expired, never the channel homepage.
func remotePostHostSQL() string {
	return "coalesce(nullif(" + hostOfColumn("COALESCE(NULLIF(p.author_id, ''), p.url)") + ",''), CASE WHEN p.kind='feed' THEN coalesce(nullif(p.feed_host,''),(SELECT " + hostOfColumn("min(o.source)") + " FROM remote_post_origins o WHERE o.post_id=p.id HAVING count(*)=1)) END)"
}

// adminRemotePostView is one followed post for review.
type adminRemotePostView struct {
	model.RemotePost
	AnswerContent  string
	AnswerEmojis   string
	AnswerMarkdown bool
	Host           string
	Replies        int64
	Reactions      int64
	Followers      int64
	// HeldFor counts the recipients the post is held for (see
	// RemotePostRecipient.HeldAsSpam).
	HeldFor int64
}

// remotePostsPageQuery reads one page of the followed posts filtered
// selects ("remote_posts AS p"), with each post's server and counts. The
// page is cut before the counts are taken: taken in the same select, a deep
// page counted the replies, reactions and readers of every post before it,
// 6000 posts to show 30 on page 200.
func remotePostsPageQuery(db, filtered *gorm.DB, page int) *gorm.DB {
	pageOfPosts := filtered.Session(&gorm.Session{}).Select("p.*").Order("p.published_at DESC, p.id").
		Limit(fediverseAdminPageSize).Offset((page - 1) * fediverseAdminPageSize)
	// Liking an inbox answer creates a post identity without copying the
	// moderated comment. Resolve its live body only within the same thread.
	answer := publicCommentRows(db.Session(&gorm.Session{NewDB: true})).
		Select("comments.content, comments.markdown, comments.remote_emojis").
		Joins("JOIN remote_posts parent ON parent.id=comments.remote_post_id").
		Where("p.kind='fediverse' AND p.visibility IN ('public','unlisted') AND p.thread_root_id IS NOT NULL").
		Where("p.content='' AND p.title='' AND p.attachments='' AND p.summary='' AND p.poll=''").
		Where("comments.remote_id=p.object_id AND comments.remote_author_url=p.author_id AND comments.source='activitypub' AND comments.account_id IS NULL").
		Where("coalesce(parent.thread_root_id,parent.id)=p.thread_root_id AND parent.deleted_at IS NULL AND parent.visibility IN ('public','unlisted')").
		Where("NOT " + hiddenPostBranch("parent.id")).Limit(1)
	return db.Table("(?) AS p", pageOfPosts).Joins("LEFT JOIN LATERAL (?) AS answer ON true", answer).
		Select("p.*, answer.content AS answer_content, answer.markdown AS answer_markdown, answer.remote_emojis AS answer_emojis, " + remotePostHostSQL() + " AS host, " +
			"(SELECT count(*) FROM comments c WHERE c.remote_post_id = p.id) AS replies, " +
			"(SELECT count(*) FROM remote_reactions r WHERE r.post_id = p.id) AS reactions, " +
			"(SELECT count(*) FROM remote_post_recipients x WHERE x.post_id = p.id AND x.held_as_spam) AS held_for, " +
			// A private post is seen by its recipients, whatever follows exist.
			"CASE WHEN p.visibility IN ('followers', 'direct') THEN (SELECT count(*) FROM remote_post_recipients x WHERE x.post_id = p.id) " +
			"ELSE (SELECT count(DISTINCT f.account_id) FROM remote_post_origins o JOIN followed_sources f ON f.target = o.source JOIN remote_posts origin ON origin.id=o.post_id WHERE o.post_id IN (p.id, p.thread_root_id) AND " + model.OriginAccessSQL("origin") + ") END AS followers").
		Order("p.published_at DESC, p.id")
}

// remotePostsPage lets the administrator review what followed sources
// brought in, by site, source or member, and delete it.
func remotePostsPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	db := solitudes.System.DB
	accountID, host, source := queryValue(httpRequest, "account"), strings.ToLower(strings.TrimSpace(queryValue(httpRequest, "host"))), queryValue(httpRequest, "source")
	held := queryValue(httpRequest, "held") == "1"
	if accountID != "" {
		if _, err := uuid.Parse(accountID); err != nil {
			return newHTTPError(http.StatusBadRequest)
		}
	}
	if len(host) > 253 || len(source) > 2048 {
		return newHTTPError(http.StatusBadRequest)
	}
	hostExpression := remotePostHostSQL()
	query := db.Table("remote_posts AS p").Where("p.deleted_at IS NULL")
	if host != "" {
		query = query.Where(hostExpression+" = ?", host)
	}
	if source != "" {
		origin := db.Table("remote_post_origins AS o").Select("1").Where("o.post_id=p.id AND o.source=?", source)
		if kind := queryValue(httpRequest, "kind"); kind != "" {
			origin = origin.Where(model.OriginKindSQL("p")+"=?", kind)
			if accountID != "" {
				origin = origin.Joins("JOIN followed_sources f ON f.target=o.source").Where("f.account_id=? AND "+visibleSourcePost("p"), accountID)
			}
		}
		query = query.Where("EXISTS (?)", origin)
	}
	if accountID != "" {
		// Only public replies inherit the root audience. A private child
		// belongs exclusively to its own recipients.
		query = query.Where(`(p.visibility IN ('public','unlisted') AND EXISTS (SELECT 1 FROM remote_post_origins o JOIN followed_sources f ON f.target = o.source JOIN remote_posts origin ON origin.id=o.post_id WHERE o.post_id IN (p.id, p.thread_root_id) AND `+model.OriginAccessSQL("origin")+` AND f.account_id = ?))
			OR EXISTS (SELECT 1 FROM remote_post_recipients x WHERE x.post_id = p.id AND x.account_id = ?)`, accountID, accountID)
	}
	if held {
		query = query.Where("EXISTS (SELECT 1 FROM remote_post_recipients x WHERE x.post_id = p.id AND x.held_as_spam)")
	}
	// Posts held for some recipient (a hold is a recipient's, see
	// RemotePostRecipient.HeldAsSpam).
	var heldCount int64
	if err := db.Table("remote_posts AS p").Where("p.deleted_at IS NULL AND EXISTS (SELECT 1 FROM remote_post_recipients x WHERE x.post_id = p.id AND x.held_as_spam)").
		Count(&heldCount).Error; err != nil {
		return err
	}
	var total int64
	if err := query.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return err
	}
	var rows []adminRemotePostView
	if err := remotePostsPageQuery(db, query, page).Scan(&rows).Error; err != nil {
		return err
	}
	views := make([]remotePostView, 0, len(rows))
	for _, row := range rows {
		view := newRemotePostView(row.RemotePost)
		if row.AnswerContent != "" {
			view.Text = commentText(row.AnswerContent, row.AnswerMarkdown)
			view.HTML = displayedComment(row.AnswerContent, row.AnswerMarkdown, "activitypub", row.AnswerEmojis)
		}
		view.Replies = row.Replies
		views = append(views, view)
	}
	var member *model.Account
	if accountID != "" {
		member = &model.Account{}
		if err := db.Select("id, nickname").Take(member, "id = ?", accountID).Error; err != nil {
			return newHTTPError(http.StatusNotFound)
		}
	}
	return renderFediverseAdmin(writer, httpRequest, "admin/fediverse_posts", "posts", viewData{
		"posts": views, "rows": rows, "host": host, "source": source, "member": member, "total": total, "held": held, "held_count": heldCount,
		"view": listView(httpRequest), "view_links": viewSwitchLinks(httpRequest),
		"navigation": countedNavigation(writer, httpRequest, "page", page, total, fediverseAdminPageSize, ""),
	})
}

// releaseRemotePost shows a held private message to the recipients it was
// held for, with its audit record (see moderationRecord).
func releaseRemotePost(id string, record moderationRecord) error {
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&model.RemotePostRecipient{}).Where("post_id = ? AND held_as_spam", id).Update("held_as_spam", false)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errBatchUnchanged
		}
		return record.writeIn(tx)
	})
}

// deleteRemotePostByID deletes a followed post, with the audit record
// record makes of it (see moderationRecord).
func deleteRemotePostByID(id string, record func(post *model.RemotePost) moderationRecord) error {
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	var post model.RemotePost
	if err := solitudes.System.DB.Take(&post, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return err
	}
	return withdrawRemotePostRecorded(&post, record(&post))
}

func deleteRemotePostHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := deleteRemotePostByID(routeParam(httpRequest, "id"), func(post *model.RemotePost) moderationRecord {
		return auditModeration(writer, httpRequest, "fediverse.post.delete", post.ID, auditHost(post.URL))
	}); errors.Is(err, errBatchUnchanged) {
		finishModeration(httpRequest)
	} else if err != nil {
		return err
	}
	return writeStatus(writer, http.StatusNoContent)
}

// purgeRemotePosts deletes everything stored from one site. Posts members
// answered keep an empty marker so their reply pages still make sense.
func purgeRemotePosts(writer http.ResponseWriter, httpRequest *http.Request) error {
	host := strings.ToLower(strings.TrimSpace(formValue(httpRequest, "host")))
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if strings.ContainsAny(host, "[]:") && net.ParseIP(host) == nil {
		return newHTTPError(http.StatusBadRequest)
	}
	if host == "" || len(host) > 253 || strings.ContainsAny(host, "/ @") {
		return newHTTPError(http.StatusBadRequest)
	}
	var posts []model.RemotePost
	if err := solitudes.System.DB.Table("remote_posts AS p").Where("p.deleted_at IS NULL").Where(remotePostHostSQL()+" = ?", host).
		Find(&posts).Error; err != nil {
		return err
	}
	record := moderateInSteps(writer, httpRequest, "fediverse.posts.purge", "", host)
	deleted := 0
	for i := range posts {
		if err := withdrawRemotePostRecorded(&posts[i], record); errors.Is(err, errBatchUnchanged) {
			continue
		} else if err != nil {
			return err
		}
		deleted++
	}
	finishModeration(httpRequest)
	return writeJSON(writer, http.StatusOK, map[string]int{"deleted": deleted})
}

// memberFollowingSummary is what the user page shows of a member's
// follows, replies to other sites and reactions.
type memberFollowingSummary struct {
	Follows, Pending, Problems, Replies, SpamReplies, Reactions int64
	RecentFollows                                               []model.FollowedSource
	RecentReplies                                               []model.Comment
}

func loadMemberFollowingSummary(db *gorm.DB, accountID string) (memberFollowingSummary, error) {
	var summary memberFollowingSummary
	counts := []struct {
		target *int64
		query  *gorm.DB
	}{
		{&summary.Follows, db.Model(&model.FollowedSource{}).Where("account_id = ?", accountID)},
		{&summary.Pending, db.Model(&model.FollowedSource{}).Where("account_id = ? AND state = ?", accountID, model.FollowStatePending)},
		{&summary.Problems, db.Model(&model.FollowedSource{}).Where("account_id = ? AND state IN ?", accountID, []string{model.FollowStateRefused, model.FollowStateFailing})},
		{&summary.Replies, db.Model(&model.Comment{}).Where("account_id = ? AND remote_post_id IS NOT NULL", accountID)},
		{&summary.SpamReplies, db.Model(&model.Comment{}).Where("account_id = ? AND remote_post_id IS NOT NULL AND is_spam = ?", accountID, true)},
		{&summary.Reactions, db.Model(&model.RemoteReaction{}).Where("account_id = ?", accountID)},
	}
	for _, count := range counts {
		if err := count.query.Count(count.target).Error; err != nil {
			return summary, err
		}
	}
	if err := db.Where("account_id = ?", accountID).Order("created_at DESC, id").Limit(5).Find(&summary.RecentFollows).Error; err != nil {
		return summary, err
	}
	err := db.Preload("RemotePost").Where("account_id = ? AND remote_post_id IS NOT NULL", accountID).
		Order("created_at DESC, id DESC").Limit(5).Find(&summary.RecentReplies).Error
	return summary, err
}

// removeBlockedFollows ends members' follows of a newly blocked server or
// account and removes what it brought. Nothing is sent to it. A failed
// lookup stops it: nothing is removed on a guess.
func removeBlockedFollows(blocks *fediverseBlockList) error {
	db := solitudes.System.DB
	var sources []model.FollowedSource
	if err := db.Select("id, kind, target").Find(&sources).Error; err != nil {
		return err
	}
	for _, source := range sources {
		// An actor block does not identify a feed at the same address.
		if blocks.url(source.Target) || source.Kind == model.FollowKindFediverse && blocks.actor(source.Target) {
			if err := db.Delete(&model.FollowedSource{}, "id = ?", source.ID).Error; err != nil {
				return err
			}
		}
	}
	var posts []model.RemotePost
	if err := db.Table("remote_posts p").Select("p.id, p.author_id, p.object_id, p.url, " + remotePostHostSQL() + " AS feed_host").Where("p.deleted_at IS NULL").Find(&posts).Error; err != nil {
		return err
	}
	for i := range posts {
		if blocks.host(posts[i].FeedHost) || blocks.url(posts[i].URL) || posts[i].AuthorID != "" && blocks.actor(posts[i].AuthorID) {
			if err := removePostCopy(&posts[i], nil, blockedPost); err != nil {
				return err
			}
		}
	}
	return nil
}
