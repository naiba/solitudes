package router

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/akismet"
	"github.com/naiba/solitudes/pkg/translator"
	"github.com/naiba/solitudes/pkg/usercontent"
)

const (
	followingPageSize = 20
	// maxReplyRunes bounds a member's reply to a followed post.
	maxReplyRunes = 5000
	// maxConversationComments bounds what one reply page loads.
	maxConversationComments = 500
)

// Outgoing activity limits (replies, likes, boosts and follows together),
// stricter for accounts younger than newAccountAge: other servers judge the
// whole site by what its members send.
const (
	outgoingPerHour        = 30
	outgoingPerDay         = 200
	newAccountOutgoingHour = 5
	newAccountOutgoingDay  = 20
	newAccountAge          = 7 * 24 * time.Hour
)

var errOutgoingLimit = &followError{"following_error_rate_limit"}

// Looking up what to follow fetches other sites through the proxy, so a
// member gets a limited number of lookups whatever their outcome: failed
// lookups create nothing the outgoing limits above would count.
const (
	followLookupsPerWindow = 20
	followLookupWindow     = 10 * time.Minute
)

var followLookups = struct {
	sync.Mutex
	times map[string][]time.Time
}{times: map[string][]time.Time{}}

func allowFollowLookup(accountID string, now time.Time) bool {
	followLookups.Lock()
	defer followLookups.Unlock()
	recent := followLookups.times[accountID][:0]
	for _, at := range followLookups.times[accountID] {
		if now.Sub(at) < followLookupWindow {
			recent = append(recent, at)
		}
	}
	if len(recent) >= followLookupsPerWindow {
		followLookups.times[accountID] = recent
		return false
	}
	followLookups.times[accountID] = append(recent, now)
	return true
}

// remoteAttachmentView is an attachment as the page shows it.
type remoteAttachmentView struct {
	URL, Original, Name string
	Video               bool
}

// remotePostView is a followed post ready for a template.
type remotePostView struct {
	localQuote  bool
	QuoteMode   string
	Poll        *remotePoll
	DisplayName template.HTML
	Post        model.RemotePost
	HTML        template.HTML
	Text        string
	Avatar      string
	Host        string
	Attachments []remoteAttachmentView
	ListedAt    time.Time
	BoostedBy   string
	BoosterName string
	BoosterURL  string
	Liked       bool
	Boosted     bool
	Replies     int64
	StaleCounts bool
}

// Only locally constructed quote cards have trusted relative paths.
func (v *remotePostView) QuoteURL() string {
	if v.localQuote {
		return v.Post.URL
	}
	if v.Post.URL != "" {
		return externalLink(v.Post.URL)
	}
	return externalLink(v.Post.ObjectID)
}

func (v *remotePostView) QuoteAuthorURL() string {
	if v.localQuote {
		return v.Post.AuthorURL
	}
	return externalLink(v.Post.AuthorURL)
}

// remoteContentHTML shows sanitized remote HTML: images through the image
// proxy, links through the redirect page like every link others wrote.
func remoteContentHTML(raw string) template.HTML {
	return template.HTML(usercontent.RemoteHTMLWithLinks(raw, proxiedImageURL, externalLink))
}

func newRemotePostView(post model.RemotePost) remotePostView {
	// Tombstones retain a thread position, never a previous body.
	if post.DeletedAt != nil {
		post.Content, post.Summary, post.Attachments, post.Poll, post.Emojis, post.AuthorEmojis = "", "", "", "", "", ""
	}
	view := remotePostView{Post: post, HTML: remoteContentHTML(post.Content), Text: usercontent.RemoteText(post.Content)}
	view.StaleCounts = staleCounts(&post, time.Now())
	view.DisplayName = emojiText(post.AuthorName, post.AuthorEmojis)
	view.HTML = emojiHTML(view.HTML, post.Emojis)
	view.Poll = decodePoll(post.Poll)
	view.Avatar = proxiedImageURL(post.AuthorIcon)
	if parsed, err := url.Parse(post.URL); err == nil {
		view.Host = parsed.Hostname()
	}
	var attachments []remoteAttachment
	if post.Attachments != "" {
		_ = json.Unmarshal([]byte(post.Attachments), &attachments)
	}
	for _, attachment := range attachments {
		entry := remoteAttachmentView{Original: externalLink(attachment.URL), Name: attachment.Name, Video: attachment.Video}
		if !attachment.Video {
			entry.URL = proxiedImageURL(attachment.URL)
			if entry.URL == "" {
				continue
			}
		}
		view.Attachments = append(view.Attachments, entry)
	}
	return view
}

// A page can acknowledge the messages or notifications it displays.
// Pass receipts explicitly so rendering a preview never marks a list read.
type followingReceipts struct {
	messages []string
	notices  []readerNotice
}

func followingRender(writer http.ResponseWriter, httpRequest *http.Request, name, title string, data viewData) error {
	return renderFollowingPage(writer, httpRequest, name, title, data, followingReceipts{})
}

func renderFollowingPage(writer http.ResponseWriter, httpRequest *http.Request, name, title string, data viewData, receipts followingReceipts) error {
	var beforeWrite func() error
	account := currentAccount(writer, httpRequest)
	// Render the total after this page's receipts, but persist only once
	// the template succeeds. HEAD does not acknowledge anything.
	if httpRequest.Method == http.MethodHead {
		receipts = followingReceipts{}
	}
	if len(receipts.messages) > 0 {
		beforeWrite = func() error { return markPrivateRead(solitudes.System.DB, account.ID, receipts.messages) }
	} else if unreadNotifications(account, receipts.notices) > 0 {
		beforeWrite = func() error {
			return acknowledgeNotifications(solitudes.System.DB.WithContext(httpRequest.Context()), account.ID, receipts.notices)
		}
	}
	data["title"] = title
	withReplyDraft(httpRequest, data)
	if federated, _ := data["federated"].(bool); federated {
		data["private_unread"] = privateUnreadExcept(account, receipts.messages)
		if data["tab"] != "library" {
			notices, err := readerNotifications(solitudes.System.DB.WithContext(httpRequest.Context()), account)
			if err != nil {
				// A badge must not prevent reading a post or recovering a draft.
				log.Printf("unread notifications unavailable: %v", err)
			} else {
				data["unread"] = unreadNotifications(account, notices)
			}
		}
	}
	data["noindex"] = true
	writer.Header().Set("Cache-Control", "private, no-store")
	writer.Header().Set("X-Robots-Tag", "noindex, nofollow")
	return renderPageBeforeWrite(writer, httpRequest, http.StatusOK, name, injectSiteData(writer, httpRequest, data), beforeWrite)
}

func followingTr(httpRequest *http.Request) *translator.Translator {
	return requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
}

// followingNoticeKeys are the status messages a following form can pass
// back. Only these are shown, so a link cannot put arbitrary text on the
// page.
var followingNoticeKeys = []string{"follower_removed", "connection_withdrawn", "connection_muted", "connection_unmuted", "connection_blocked",
	"followed", "follow_requested", "unfollowed", "already_following", "reply_held", "reply_deleted", "private_removed",
	"following_error_not_found", "following_error_local", "following_error_blocked", "following_error_invalid",
	"following_error_limit", "following_error_rate_limit", "following_error_reply_length", "following_error_unavailable",
	"message_sent", "message_held", "message_deleted", "private_error_invalid", "private_error_too_many", "private_error_not_found", "private_error_local", "private_error_not_account",
	"private_conversation_changed", "following_error_not_sent"}

func followingNotice(httpRequest *http.Request) string {
	notice := queryValue(httpRequest, "notice")
	for _, key := range followingNoticeKeys {
		if key == notice {
			return notice
		}
	}
	return ""
}

// followingTimeline is a member's reading page: the posts of what they
// follow, newest first, optionally of one source.
func followingTimeline(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	data := viewData{"tab": "timeline", "federated": isFederated(account), "notice": followingNotice(httpRequest), "return_to": noticePath(requestTarget(httpRequest), "")}
	if !isFederated(account) {
		return followingRender(writer, httpRequest, "admin/following", followingTr(httpRequest).T("following_title"), data)
	}
	var sources []model.FollowedSource
	if err := solitudes.System.DB.Where("account_id = ?", account.ID).Order("name, target").Find(&sources).Error; err != nil {
		return err
	}
	sourceID := queryValue(httpRequest, "source")
	var selected *model.FollowedSource
	for i := range sources {
		if sources[i].ID == sourceID {
			selected = &sources[i]
		}
	}
	if sourceID != "" && selected == nil {
		return newHTTPError(http.StatusNotFound)
	}
	groupID := queryValue(httpRequest, "group_id")
	if groupID == "ungrouped" {
		data["group"] = followingTr(httpRequest).T("source_ungrouped")
	} else if name := queryValue(httpRequest, "group"); groupID != "" || name != "" {
		q := solitudes.System.DB.Where("account_id=?", account.ID)
		if groupID != "" {
			if uuid.Validate(groupID) != nil {
				return newHTTPError(404)
			}
			q = q.Where("id=?", groupID)
		} else {
			q = q.Where("name=?", name)
		}
		var group model.SourceGroup
		if err := q.Take(&group).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(404)
		} else if err != nil {
			return err
		}
		groupID = group.ID
		data["group"] = group.Name
	}
	entries, total, err := loadTimeline(solitudes.System.DB, account.ID, sourceID, page, groupID)
	if err != nil {
		return err
	}
	data["entries"], data["sources"], data["source"], data["selected_source"] = entries, sources, sourceID, selected
	data["navigation"] = countedNavigation(writer, httpRequest, "page", page, total, followingPageSize, "")
	return followingRender(writer, httpRequest, "admin/following", followingTr(httpRequest).T("following_title"), data)
}

type timelineRow struct {
	model.RemotePost
	ListedAt    time.Time
	BoostedBy   string
	BoosterName string
	BoosterURL  string
	Total       int64
}

// The timeline and dashboard preview must use the same source grants
// and order a post by the latest arrival the viewer may still access.
func timelineArrivals(follows string) string {
	// An actor and a paid feed can share a URL. Only the right kind
	// of subscription grants access to its text, even during outages.
	return `SELECT o.post_id,MAX(o.received_at) AS listed_at FROM remote_post_origins o JOIN followed_sources f ON f.target=o.source AND ` + follows + ` JOIN remote_posts v ON v.id=o.post_id WHERE ` + visibleSourcePost("v") + ` GROUP BY o.post_id`
}

// loadTimeline lists the posts brought by an account's follows. A post
// that arrived from several sources is listed once, at its latest arrival,
// and is marked as a boost only when no source is its author.
//
// The page is chosen first, from the posts' ids and arrival times only, and
// counted in the same pass; the posts themselves and who boosted them are
// read for that page alone. Grouping every arrival with its booster, then
// reading every post in full, and doing it again to count them, took over
// 80 ms for a member following 100 accounts.
func loadTimeline(db *gorm.DB, accountID, sourceID string, page int, groups ...string) ([]remotePostView, int64, error) {
	follows := "f.account_id = ?"
	arguments := []any{accountID}
	if len(groups) > 0 && groups[0] != "" {
		if groups[0] == "ungrouped" {
			follows += " AND f.group_id IS NULL"
		} else {
			follows += " AND f.group_id=?"
			arguments = append(arguments, groups[0])
		}
	}
	if sourceID != "" {
		follows += " AND f.id = ?"
		arguments = append(arguments, sourceID)
	}
	listed := timelineArrivals(follows)
	pageArguments := append(append([]any{}, arguments...), followingPageSize, (page-1)*followingPageSize)
	var rows []timelineRow
	if err := db.Raw(`SELECT p.*, page.listed_at, page.total, b.boosted_by,
		COALESCE(NULLIF(a.name, ''), a.preferred_username, '') AS booster_name, COALESCE(a.url, '') AS booster_url
		FROM (SELECT listed.*, count(*) OVER () AS total FROM (`+listed+`) listed ORDER BY listed.listed_at DESC, listed.post_id DESC LIMIT ? OFFSET ?) page
		JOIN remote_posts p ON p.id = page.post_id
		CROSS JOIN LATERAL (SELECT o.boosted_by FROM remote_post_origins o JOIN followed_sources f ON f.target = o.source AND `+follows+`
			WHERE o.post_id = page.post_id AND `+model.OriginAccessSQL("p")+` ORDER BY o.boosted_by <> '', o.received_at DESC LIMIT 1) b
		LEFT JOIN remote_actors a ON a.id = b.boosted_by
		ORDER BY page.listed_at DESC, page.post_id DESC`, append(pageArguments, arguments...)...).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	var total int64
	if len(rows) > 0 {
		total = rows[0].Total
	} else if page > 1 {
		// Past the last page no row carries the total.
		if err := db.Raw(`SELECT count(*) FROM (`+listed+`) listed`, arguments...).Scan(&total).Error; err != nil {
			return nil, 0, err
		}
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	reactions, err := accountReactions(db, accountID, ids)
	if err != nil {
		return nil, 0, err
	}
	replies, err := replyCounts(db, accountID, ids)
	if err != nil {
		return nil, 0, err
	}
	views := make([]remotePostView, 0, len(rows))
	for _, row := range rows {
		view := newRemotePostView(row.RemotePost)
		view.markVoted(reactions[row.ID])
		view.ListedAt, view.BoostedBy, view.BoosterName, view.BoosterURL = row.ListedAt, row.BoostedBy, row.BoosterName, row.BoosterURL
		view.Liked, view.Boosted = reactions[row.ID][model.ReactionLike], reactions[row.ID][model.ReactionAnnounce]
		view.Replies = replies[row.ID]
		views = append(views, view)
	}
	return views, total, setQuoteModes(db, accountID, views)
}

// Every timeline row opens its root discussion. Count that same visible
// thread, including nested replies, but count a mirrored inbox answer once.
// The display window only limits bodies. It must not cap the total.
func replyCounts(db *gorm.DB, accountID string, postIDs []string) (map[string]int64, error) {
	counts := map[string]int64{}
	if len(postIDs) == 0 {
		return counts, nil
	}
	var rows []struct {
		ID    string
		Total int64
	}
	query := `WITH requested AS (SELECT id,coalesce(thread_root_id,id) AS root FROM remote_posts WHERE id IN ?),
 totals AS (SELECT roots.root,n.total FROM (SELECT DISTINCT root FROM requested) roots CROSS JOIN LATERAL (
 ` + visibleDiscussionRows("roots.root") + `
 SELECT (SELECT count(*) FROM comments WHERE id IN (SELECT id FROM visible) AND (account_id IS NOT NULL OR remote_id IS NOT NULL))
 + (SELECT count(*) FROM allowed p WHERE p.visibility NOT IN ('public','unlisted') OR NOT EXISTS (
 SELECT 1 FROM comments c JOIN remote_posts parent ON parent.id=c.remote_post_id WHERE c.remote_id=p.object_id AND c.remote_author_url=p.author_id AND NOT c.private AND coalesce(parent.thread_root_id,parent.id)=roots.root)) AS total
 ) n) SELECT requested.id,totals.total FROM requested JOIN totals USING(root)`
	if err := db.Raw(query, postIDs, accountID, accountID, accountID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		counts[row.ID] = row.Total
	}
	return counts, nil
}

type followedSourceView struct {
	model.FollowedSource
	GroupName string
	Posts     int64
	Mutual    bool
	Muted     bool `gorm:"-"`
}

// Source counts and their filtered lists share the timeline's grants,
// including holds that apply to only one of a post's recipients.
func visibleSourcePost(post string) string {
	return "NOT EXISTS(SELECT 1 FROM accounts viewer WHERE viewer.id=f.account_id AND (" + post + ".author_id = ANY(coalesce(viewer.muted_actors,ARRAY[]::text[]) || viewer.blocked_actors) OR o.source=ANY(coalesce(viewer.muted_actors,ARRAY[]::text[]) || viewer.blocked_actors))) AND " + post + ".deleted_at IS NULL AND (" + post + ".thread_root_id IS NULL OR " + post + ".id NOT IN (" + hiddenDiscussionPosts(post+".thread_root_id") + ")) AND " + model.OriginAccessSQL(post) + " AND " + privatePostFor(post, "f.account_id")
}

// followingSourcesPage lists what a member follows, with the form to
// follow something new.
func followingSourcesPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	return renderFollowingSources(writer, httpRequest, "")
}

func renderFollowingSources(writer http.ResponseWriter, httpRequest *http.Request, target string) error {
	account := currentAccount(writer, httpRequest)
	data := viewData{"tab": "sources", "federated": isFederated(account), "notice": followingNotice(httpRequest),
		"max_follows": model.MaxFollowsPerAccount, "follow_target": target}
	if isFederated(account) {
		db := solitudes.System.DB.WithContext(httpRequest.Context())
		var groups []libraryGroup
		if err := db.Table("source_groups g").Select("g.id,g.name,count(f.id) AS count").
			Joins("LEFT JOIN followed_sources f ON f.group_id=g.id AND f.account_id=g.account_id").Where("g.account_id=?", account.ID).
			Group("g.id").Order("g.position,g.name").Scan(&groups).Error; err != nil {
			return err
		}
		if len(groups) > 0 {
			groups[len(groups)-1].Last = true
		}
		var ungrouped int64
		if err := db.Model(&model.FollowedSource{}).Where("account_id=? AND group_id IS NULL", account.ID).Count(&ungrouped).Error; err != nil {
			return err
		}
		total := int(ungrouped)
		selected := queryValue(httpRequest, "group")
		for _, g := range groups {
			total += g.Count
			if selected == g.ID {
				data["group_title"] = g.Name
			}
		}
		data["source_groups"], data["ungrouped"], data["total"], data["selected"] = groups, ungrouped, total, selected
		// Counting visible posts involves the recipient grants. Only do it
		// for members of the open group, never for the entire index.
		if selected != "" {
			q := db.Table("followed_sources AS f").Where("f.account_id=?", account.ID)
			switch selected {
			case "all":
				data["group_title"] = followingTr(httpRequest).T("source_all")
			case "ungrouped":
				data["group_title"] = followingTr(httpRequest).T("source_ungrouped")
				q = q.Where("f.group_id IS NULL")
			default:
				if data["group_title"] == nil {
					return newHTTPError(404)
				}
				q = q.Where("f.group_id=?", selected)
			}
			var sources []followedSourceView
			if err := q.Select(`f.*, g.name AS group_name,
				f.kind='fediverse' AND f.state='active' AND EXISTS (
					SELECT 1 FROM fediverse_followers incoming
					WHERE incoming.account_id=f.account_id AND incoming.actor_id=f.target AND NOT incoming.pending
				) AS mutual,
				(SELECT count(DISTINCT o.post_id) FROM remote_post_origins o JOIN remote_posts p ON p.id=o.post_id
					WHERE o.source=f.target AND ` + visibleSourcePost("p") + ") AS posts").
				Joins("LEFT JOIN source_groups g ON f.group_id=g.id AND f.account_id=g.account_id").Order("f.created_at DESC,f.id").Scan(&sources).Error; err != nil {
				return err
			}
			for i := range sources {
				sources[i].Muted = sources[i].Kind == model.FollowKindFediverse && slices.Contains(account.MutedActors, sources[i].Target)
			}
			data["sources"] = sources
		}
	}
	return followingRender(writer, httpRequest, "admin/following_sources", followingTr(httpRequest).T("following_sources_title"), data)
}

// Following, timeline replies and boosts require a publishing role.
// An automatically provisioned reader identity cannot unlock them.
func requireFederatedMember(writer http.ResponseWriter, httpRequest *http.Request) (*model.Account, error) {
	account := currentAccount(writer, httpRequest)
	if account == nil {
		return nil, newHTTPError(http.StatusUnauthorized)
	}
	if !account.Role.CanPublish() || !activityPubEnabled() {
		return nil, newHTTPError(http.StatusForbidden)
	}
	if !isFederated(account) {
		return nil, newHTTPError(http.StatusForbidden, "join the fediverse in your account settings first")
	}
	return account, nil
}

// checkOutgoingQuota refuses a new reply, reaction or follow once the
// account sent its share for the hour or the day.
func checkOutgoingQuota(db *gorm.DB, account *model.Account, now time.Time) error {
	return checkOutgoingQuotaFor(db, account, now, 1)
}

// Serialize the final count and the writes per member. The check before
// network lookups alone lets simultaneous submissions spend the same slot.
func reserveOutgoing(tx *gorm.DB, account *model.Account, n int) error {
	return reserveInteraction(tx, account, n, false)
}

func reserveInteraction(tx *gorm.DB, account *model.Account, n int, readerVote bool) error {
	// Moderation and resolution run before this transaction. Keep the
	// sender eligible through commit, including replies sent by Webmention.
	current, err := readPreparedAccount(tx, account.ID, true)
	if err != nil {
		return err
	}
	if !hasFederatedIdentity(current) || current.FederationPausedAt != nil || current.Role != account.Role || !readerVote && !current.Role.CanPublish() {
		return errChangedMeanwhile
	}
	return chargeOutgoing(tx, account, n)
}

// The caller has locked and verified the writer's account.
func chargeOutgoing(tx *gorm.DB, account *model.Account, n int) error {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "outgoing:"+account.ID).Error; err != nil {
		return err
	}
	now := time.Now()
	if err := checkOutgoingQuotaFor(tx, account, now, n); err != nil {
		return err
	}
	// A withdrawal does not refund an activity already sent. The charge
	// rolls back only if the original action itself fails.
	return tx.Create(&model.OutgoingCharge{AccountID: account.ID, Units: n, CreatedAt: now}).Error
}

// checkOutgoingQuotaFor refuses n new messages at once unless all of them
// fit in the account's share: a message sent separately to several people
// is that many messages.
func checkOutgoingQuotaFor(db *gorm.DB, account *model.Account, now time.Time, n int) error {
	perHour, perDay := outgoingPerHour, outgoingPerDay
	if now.Sub(account.CreatedAt) < newAccountAge {
		perHour, perDay = newAccountOutgoingHour, newAccountOutgoingDay
	}
	count := func(since time.Time) (int64, error) {
		var total int64
		err := db.Model(&model.OutgoingCharge{}).Where("account_id=? AND created_at>=?", account.ID, since).Select("COALESCE(sum(units),0)").Scan(&total).Error
		return total, err
	}
	hour, err := count(now.Add(-time.Hour))
	if err != nil {
		return err
	}
	day, err := count(now.Add(-24 * time.Hour))
	if err != nil {
		return err
	}
	if hour+int64(n) > int64(perHour) || day+int64(n) > int64(perDay) {
		return errOutgoingLimit
	}
	return nil
}

// redirectWithNotice ends a following form, saying what happened.
func redirectWithNotice(writer http.ResponseWriter, httpRequest *http.Request, path, notice string) error {
	return redirectResponse(writer, httpRequest, noticePath(path, notice), http.StatusSeeOther)
}

// noticePath is path saying notice (see redirectWithNotice).
func noticePath(path, notice string) string {
	// A return URL may already carry an older result. Keep the filter
	// and anchor, but only the latest action can supply a notice.
	u, err := url.Parse(path)
	if err != nil {
		return path
	}
	query := u.Query()
	if !query.Has("notice") && notice == "" {
		return path
	}
	query.Del("notice")
	u.RawQuery = query.Encode()
	if notice != "" {
		if u.RawQuery != "" {
			u.RawQuery += "&"
		}
		u.RawQuery += "notice=" + url.QueryEscape(notice)
	}
	return u.String()
}

// replyDraft is a reply that was not sent, shown again on its page.
type replyDraft struct{ content, notice string }

type replyDraftKey struct{}

// showDraftAgain shows a reply's page again with what was written in the
// form and why it was not sent; query names the message the form answers,
// as the page's own links do. Sent back to the page with a notice only,
// a reply refused for the hour's limit, or answering a message the page
// no longer named, lost what the member had written. routeID, when not
// empty, is the page's id where it is not the one the form was sent to.
func showDraftAgain(writer http.ResponseWriter, httpRequest *http.Request, content, notice string, page func(http.ResponseWriter, *http.Request) error, query url.Values, routeID string) error {
	ctx := context.WithValue(httpRequest.Context(), replyDraftKey{}, replyDraft{content: content, notice: notice})
	if routeID != "" {
		route := chi.NewRouteContext()
		route.URLParams.Add("id", routeID)
		ctx = context.WithValue(ctx, chi.RouteCtxKey, route)
	}
	again := httpRequest.WithContext(ctx)
	address := *httpRequest.URL
	address.RawQuery = query.Encode()
	again.URL = &address
	if err := page(writer, again); err != nil {
		return unavailableReplyDraft(writer, httpRequest, err)
	}
	return nil
}

// withReplyDraft puts a reply that was not sent (see showDraftAgain) in
// its page's form, with the notice saying why.
func withReplyDraft(httpRequest *http.Request, data viewData) {
	if draft, ok := httpRequest.Context().Value(replyDraftKey{}).(replyDraft); ok {
		data["draft"], data["notice"] = draft.content, draft.notice
	}
}

func noticeFor(err error) (string, bool) {
	var refused *followError
	if errors.As(err, &refused) {
		return refused.Key, true
	}
	return "", false
}

// followSourceHandler follows what the member typed: a fediverse handle, an
// account or site address, or a feed.
func followSourceHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := requireFederatedMember(writer, httpRequest)
	if err != nil {
		return err
	}
	selected := formValue(httpRequest, "group")
	path := sourcesPath
	var destination sourceDestination
	if selected != "" {
		if selected != "ungrouped" && selected != "all" {
			if uuid.Validate(selected) != nil {
				return newHTTPError(400)
			}
			destination.id = selected
		}
		path += "?group=" + selected
	}
	notice, err := followSource(httpRequest.Context(), account, formValue(httpRequest, "target"), destination)
	if key, ok := noticeFor(err); ok {
		return redirectWithNotice(writer, httpRequest, path, key)
	}
	if err != nil {
		return err
	}
	return redirectWithNotice(writer, httpRequest, path, notice)
}

// Resolution runs outside the account lock. Recheck the total after
// reserveOutgoing serializes concurrent follows, alongside the rate limit.
func reserveFollow(tx *gorm.DB, account *model.Account) error {
	if err := reserveOutgoing(tx, account, 1); err != nil {
		return err
	}
	var count int64
	if err := tx.Model(&model.FollowedSource{}).Where("account_id=?", account.ID).Count(&count).Error; err != nil {
		return err
	}
	if count >= model.MaxFollowsPerAccount {
		return &followError{"following_error_limit"}
	}
	return nil
}

func followSource(parent context.Context, account *model.Account, input string, group ...sourceDestination) (string, error) {
	db := solitudes.System.DB
	// reserveFollow checks capacity only on insert. Renewing a rejected
	// follow uses its existing slot and still consumes outgoing quota.
	if err := checkOutgoingQuota(db, account, time.Now()); err != nil {
		return "", err
	}
	if !allowFollowLookup(account.ID, time.Now()) {
		return "", errOutgoingLimit
	}
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	candidate, err := resolveFollowTarget(ctx, input)
	if err != nil {
		var refused *followError
		if errors.As(err, &refused) {
			return "", err
		}
		return "", &followError{"following_error_unavailable"}
	}
	// Decided again when the follow changed meanwhile (asked again or
	// removed by another request): answered "not sent" then, though
	// nothing had failed, and the follow was in fact asked or gone.
	var notice string
	err = untilUnchanged(func() (err error) {
		notice, err = followResolvedCandidate(account, candidate, group...)
		return err
	})
	if errors.Is(err, errChangedMeanwhile) {
		return "", &followError{errNotSentNotice}
	}
	return notice, err
}

// A block or actor removal can race discovery. Never charge for a
// pending request with a filtered or obsolete destination.
func confirmFollow(tx *gorm.DB, actor *model.RemoteActor, request *preparedDelivery) error {
	if request == nil || len(request.rows) != 1 || request.rows[0].Inbox != actor.Inbox {
		return &followError{errNotSentNotice}
	}
	// A block may have been saved while WebFinger was resolving.
	var owner model.Account
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("blocked_actors").Take(&owner, "id=?", request.accountID).Error; err != nil {
		return err
	}
	if personalBlock(&owner, actor.ID) {
		return errFollowBlocked
	}
	if err := confirmMessageRecipients(tx, []*model.RemoteActor{actor}); err != nil {
		return err
	}
	if gone, err := deletedActor(tx, actor.ID); err != nil {
		return err
	} else if gone {
		return errChangedMeanwhile
	}
	return nil
}

// followResolvedCandidate follows what followSource resolved;
// errChangedMeanwhile when the follow it found changed before it was
// saved.
func followResolvedCandidate(account *model.Account, candidate *followCandidate, group ...sourceDestination) (string, error) {
	db := solitudes.System.DB
	if candidate.Kind == model.FollowKindFediverse && slices.Contains(account.BlockedActors, candidate.Target) {
		return "", &followError{"following_error_blocked"}
	}
	var existing model.FollowedSource
	if err := db.Take(&existing, "account_id = ? AND kind = ? AND target = ?", account.ID, candidate.Kind, candidate.Target).Error; err == nil {
		// Replaying a follow-back must not replace an outstanding request.
		if candidate.followBack != nil && existing.State == model.FollowStatePending {
			return "follow_requested", nil
		}
		// A refused or failed follow is asked again.
		if existing.Kind == model.FollowKindFediverse && existing.State != model.FollowStateActive {
			if actor, err := remoteActorFromCache(existing.Target); err == nil {
				// Re-request and Undo must both refer to the exact Follow read.
				previousID := existing.FollowActivityID
				existing.FollowActivityID = followActivityID(account.ID)
				// Asked again together with the change, or not at all (see
				// saveAndSend).
				request, err := followDelivery(&existing, actor.Inbox)
				if err != nil {
					log.Printf("follow %s not sent: %v", existing.Target, err)
					return "", &followError{errNotSentNotice}
				}
				work := &outgoingWork{}
				work.deliver(request)
				if err := saveAndSend(work, func(tx *gorm.DB) error {
					if err := candidate.confirmFollow(tx, actor, request); err != nil {
						return err
					}
					// Replacing a request consumes a slot and retires even failed
					// deliveries of the previous Follow, in this transaction.
					if err := reserveOutgoing(tx, account, 1); err != nil {
						return err
					}
					// Asked again only if the follow is still the one read:
					// removed meanwhile, the Follow went out for a follow
					// this site no longer had.
					result := tx.Model(&model.FollowedSource{}).Where("id = ? AND state = ? AND COALESCE(follow_activity_id,'')=?", existing.ID, existing.State, previousID).
						Updates(map[string]any{"state": model.FollowStatePending, "follow_activity_id": existing.FollowActivityID})
					if result.Error == nil && result.RowsAffected == 0 {
						return errChangedMeanwhile
					}
					if result.Error != nil {
						return result.Error
					}
					return tx.Where("account_id=? AND object_id=? AND activity='Follow'", account.ID, existing.Target).Delete(&model.FediverseDelivery{}).Error
				}); err != nil {
					if errors.Is(err, errChangedMeanwhile) {
						return "", err
					}
					if _, known := noticeFor(err); known {
						return "", err
					}
					log.Printf("follow %s not saved: %v", existing.Target, err)
					return "", &followError{errNotSentNotice}
				}
				return "follow_requested", nil
			}
			// Without the actor inbox no renewal was sent. Keep the original Follow intact.
			return "", &followError{"following_error_unavailable"}
		}
		return "already_following", nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	now := time.Now()
	source := model.FollowedSource{AccountID: account.ID, Kind: candidate.Kind, Target: candidate.Target, Name: candidate.Name, Emojis: candidate.Emojis,
		Handle: candidate.Handle, URL: candidate.URL, Icon: candidate.Icon, State: model.FollowStateActive}
	assignGroup := func(tx *gorm.DB) error {
		if len(group) == 0 {
			return nil
		}
		return group[0].assign(tx, &source)
	}
	if candidate.Kind == model.FollowKindFediverse {
		actor, err := remoteActorFromCache(candidate.Target)
		if err != nil {
			return "", &followError{"following_error_unavailable"}
		}
		source.State, source.FollowActivityID = model.FollowStatePending, followActivityID(account.ID)
		// Kept with the request to follow, or not at all (see
		// saveAndSend): kept alone, the follow waited for an answer to a
		// request never sent.
		request, err := followDelivery(&source, actor.Inbox)
		if err != nil {
			log.Printf("follow %s not sent: %v", source.Target, err)
			return "", &followError{errNotSentNotice}
		}
		work := &outgoingWork{}
		work.deliver(request)
		if err := saveAndSend(work, func(tx *gorm.DB) error {
			if err := candidate.confirmFollow(tx, actor, request); err != nil {
				return err
			}
			if err := reserveFollow(tx, account); err != nil {
				return err
			}
			if err := assignGroup(tx); err != nil {
				return err
			}
			result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&source)
			if result.Error == nil && result.RowsAffected == 0 {
				return errAlreadyDone
			}
			return result.Error
		}); err != nil && !errors.Is(err, errAlreadyDone) {
			// A group removed during discovery cannot receive a redirect.
			// Preserve the same form error as for a feed subscription.
			var formError *httpError
			if errors.As(err, &formError) {
				return "", formError
			}
			// A concurrent follow can fill the last slot after the form check.
			if _, known := noticeFor(err); known {
				return "", err
			}
			log.Printf("follow %s not saved: %v", source.Target, err)
			return "", &followError{errNotSentNotice}
		}
		return "follow_requested", nil
	}
	// A follow without a poll record never refreshes. Keep it due until
	// the first import succeeds, otherwise a conditional GET can skip missing entries.
	poll := model.FeedSource{URL: candidate.Target, Title: candidate.Name, SiteURL: candidate.URL, NextFetchAt: now}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := reserveFollow(tx, account); err != nil {
			return err
		}
		// Resolution ran outside the transaction. Domain blocks cover both
		// documents, while an actor at the same address is independent.
		blocks, err := lockRecipientBlocks(tx)
		if err != nil {
			return err
		}
		if blocks.url(candidate.Target) || blocks.url(candidate.feedFinal) {
			return errFollowBlocked
		}
		if err := model.LockFeedSource(tx, candidate.Target); err != nil {
			return err
		}
		// A residual validator without subscribers can return 304 forever
		// after pruning removed the entries. Start that subscription afresh.
		if err := tx.Where("url=? AND NOT EXISTS(SELECT 1 FROM followed_sources WHERE kind='feed' AND target=?)", candidate.Target, candidate.Target).Delete(&model.FeedSource{}).Error; err != nil {
			return err
		}
		// A redirect can make a previously public URL the feed document.
		// Redact it without granting access across subscriptions.
		if candidate.feedFinal != "" {
			poll.ProtectedDestination = feedDestinationDigest(candidate.feedFinal)
			if err := protectRedirectedFeedLinks(tx, candidate.Target, candidate.feedFinal); err != nil {
				return err
			}
		}
		// Until maintenance, a previous subscription can still have reading
		// grants. A new first import may restore only entries it actually sees.
		if err := tx.Exec(`DELETE FROM remote_post_origins o USING remote_posts p WHERE p.id=o.post_id AND o.source=? AND `+model.OriginKindSQL("p")+`='feed' AND NOT EXISTS(SELECT 1 FROM followed_sources WHERE kind='feed' AND target=?)`, candidate.Target, candidate.Target).Error; err != nil {
			return err
		}
		if err := assignGroup(tx); err != nil {
			return err
		}
		// Roll back the charge if a concurrent request already subscribed.
		if added := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&source); added.Error != nil {
			return added.Error
		} else if added.RowsAffected == 0 {
			return errAlreadyDone
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&poll)
		if result.Error != nil || result.RowsAffected == 0 || candidate.feed == nil {
			return result.Error
		}
		// The poller must not see an unfinished import. A failed savepoint
		// leaves a due subscription without validators for an unconditional retry.
		if err := tx.Transaction(func(importTx *gorm.DB) error {
			if err := storeFeedFromIn(importTx, candidate.Target, firstNonEmpty(candidate.feedFinal, candidate.Target), candidate.feed, now, true); err != nil {
				return err
			}
			return importTx.Model(&poll).Updates(map[string]any{"e_tag": candidate.feedETag, "last_modified": candidate.feedLast, "next_fetch_at": now.Add(feedPollInterval), "last_fetched_at": now}).Error
		}); err != nil {
			log.Printf("first feed import: %T", err)
		}
		return nil
	}); err != nil && !errors.Is(err, errAlreadyDone) {
		return "", err
	}
	return "followed", nil
}

func unfollowSourceHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	var source model.FollowedSource
	if _, err := uuid.Parse(routeParam(httpRequest, "id")); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	if err := solitudes.System.DB.Take(&source, "id = ? AND account_id = ?", routeParam(httpRequest, "id"), account.ID).Error; err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	if err := unfollowSource(&source, nil); err != nil {
		// The follow stays, and so does the member's page.
		// Both the feed URL and the database error may contain access tokens.
		log.Printf("unfollow %s: %T", source.ID, err)
		return redirectWithNotice(writer, httpRequest, "/following/sources", errNotSentNotice)
	}
	return redirectWithNotice(writer, httpRequest, "/following/sources", "unfollowed")
}

// unfollowSource ends a follow; a fediverse account is told (Undo Follow)
// with the change, or the follow stays (see saveAndSend): told after,
// with a failure only logged, the follow went on there.
//
// A follow already gone (another request ended it) is not told again:
// its Undo also withdrew the Follow of a follow made again meanwhile.
//
// record, when not nil, is the audit record of a moderator's removal,
// written with it (see moderationRecord).
func unfollowSource(source *model.FollowedSource, record moderationRecord) error {
	work := &outgoingWork{}
	work.record(record)
	if source.Kind == model.FollowKindFediverse {
		withdrawal, err := unfollowDelivery(source)
		if err != nil {
			return err
		}
		work.deliver(withdrawal)
	}
	err := saveAndSend(work, func(tx *gorm.DB) error {
		if source.Kind == model.FollowKindFeed {
			if err := model.LockFeedSource(tx, source.Target); err != nil {
				return err
			}
		}
		result := tx.Delete(&model.FollowedSource{}, "id = ? AND COALESCE(follow_activity_id,'')=?", source.ID, source.FollowActivityID)
		if result.Error == nil && result.RowsAffected == 0 {
			// A renewal reuses the source row. Do not acknowledge or audit its removal.
			var present bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM followed_sources WHERE id=?)", source.ID).Row().Scan(&present); err != nil {
				return err
			}
			if present {
				return newHTTPError(http.StatusConflict)
			}
			return errAlreadyDone
		}
		return result.Error
	})
	if errors.Is(err, errAlreadyDone) {
		return nil
	}
	return err
}

// remotePostFor loads a followed post the member may see: one brought by
// what they follow, or one they already answered or reacted to. Feed
// entries always require a current subscription to their own source.
func remotePostFor(db *gorm.DB, account *model.Account, postID string) (*model.RemotePost, error) {
	if _, err := uuid.Parse(postID); err != nil {
		return nil, newHTTPError(http.StatusNotFound)
	}
	var post model.RemotePost
	// A discussion reply is seen by whoever may see the post it answers; a
	// private post only by the members it was delivered to.
	// Participation in a public conversation does not buy a subscription.
	err := db.Where("id = ? AND NOT EXISTS(SELECT 1 FROM accounts a WHERE a.id=? AND remote_posts.author_id=ANY(a.blocked_actors))", postID, account.ID).Where(`remote_posts.kind <> 'feed' OR EXISTS (SELECT 1 FROM remote_post_origins o JOIN followed_sources f ON f.target=o.source WHERE o.post_id=remote_posts.id AND f.account_id=? AND f.kind='feed' AND f.state IN ?)`, account.ID, []string{model.FollowStateActive, model.FollowStateFailing}).Where(privatePostCondition("remote_posts"), account.ID).Where(`EXISTS (SELECT 1 FROM remote_post_recipients x
		WHERE x.post_id = remote_posts.id AND x.account_id = ?) OR EXISTS (SELECT 1 FROM remote_post_origins o JOIN followed_sources f ON f.target = o.source
		JOIN remote_posts origin ON origin.id=o.post_id WHERE o.post_id IN (remote_posts.id, remote_posts.thread_root_id) AND f.account_id = ? AND `+model.OriginAccessSQL("origin")+`)
		OR EXISTS (SELECT 1 FROM comments c WHERE c.remote_post_id IN (remote_posts.id, remote_posts.thread_root_id) AND c.account_id = ?)
		OR EXISTS (SELECT 1 FROM remote_reactions r WHERE r.post_id IN (remote_posts.id, remote_posts.thread_root_id) AND r.account_id = ?)`,
		account.ID, account.ID, account.ID, account.ID).Take(&post).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, newHTTPError(http.StatusNotFound)
		}
		return nil, err
	}
	if post.ThreadRootID != nil {
		if ok, err := postBranchVisible(db, post.ID); err != nil {
			return nil, err
		} else if !ok {
			return nil, newHTTPError(http.StatusNotFound)
		}
	}
	return &post, nil
}

// Moderation and actor discovery can take seconds. Recheck the actual
// grant under the same post and recipient locks used by withdrawals.
func lockReplyPost(tx *gorm.DB, account *model.Account, id string, publicReply bool) (*model.RemotePost, error) {
	lock := clause.Locking{Strength: "SHARE"}
	var post model.RemotePost
	if err := tx.Clauses(lock).Take(&post, "id=? AND deleted_at IS NULL", id).Error; err != nil {
		return nil, err
	}
	if publicReply && post.ThreadRootID != nil {
		if ok, err := postBranchVisible(tx, id); err != nil {
			return nil, err
		} else if !ok {
			return nil, gorm.ErrRecordNotFound
		}
	}
	if post.IsPrivate() {
		if err := tx.Clauses(lock).Take(&model.RemotePostRecipient{}, "post_id=? AND account_id=? AND NOT public_mention AND NOT held_as_spam", id, account.ID).Error; err != nil {
			return nil, err
		}
	} else if !publicReply {
		if _, err := remotePostFor(tx, account, id); err != nil {
			return nil, err
		}
	}
	return &post, nil
}

// Verify the prepared recipients and the parent access in the same
// transaction for both the discussion and the conversation form.
func confirmReplySubmission(tx *gorm.DB, account *model.Account, comment, expected *model.Comment, recipients []*model.RemoteActor, discussion string) error {
	if comment.Private {
		if len(recipients) != len(strings.Fields(comment.DirectTo+" "+comment.PrivateTo)) {
			return errChangedMeanwhile
		}
		if err := confirmPrivateRecipients(tx, account.ID, recipients); err != nil {
			return err
		}
	}
	return confirmReplyAccess(tx, account, comment, expected, discussion)
}

func confirmReplyAccess(tx *gorm.DB, account *model.Account, reply, expected *model.Comment, discussion string) error {
	var audience []string
	if reply.RemotePostID != nil {
		if discussion != "" && discussion != *reply.RemotePostID {
			if _, err := lockReplyPost(tx, account, discussion, false); err != nil {
				return err
			}
		}
		post, err := lockReplyPost(tx, account, *reply.RemotePostID, reply.ReplyTo != nil && discussion == "")
		if err != nil {
			return err
		}
		if reply.RemotePost != nil && !sameReplyTarget(reply.RemotePost, post) {
			return errChangedMeanwhile
		}
		audience = strings.Fields(post.AuthorID + " " + post.Addressees)
		if post.IsPrivate() && !reply.Private || discussion != "" && discussion != post.ID && discussion != derefOrEmpty(post.ThreadRootID) {
			return errChangedMeanwhile
		}
	}
	if reply.ReplyTo != nil {
		var parent model.Comment
		if err := visibleComments(tx).Clauses(clause.Locking{Strength: "SHARE"}).Where(privateCommentCondition(""), account.ID).Take(&parent, "id=?", *reply.ReplyTo).Error; err != nil {
			return err
		}
		// Restoring a parent advances its URI even if its audience is unchanged.
		if expected != nil && commentFingerprint(&parent) != commentFingerprint(expected) {
			return errChangedMeanwhile
		}
		// A stale form must not reopen a branch hidden during submission.
		if visible, err := visibleCommentAncestors(tx, &parent); err != nil {
			return err
		} else if !visible {
			return errChangedMeanwhile
		}
		// A block can narrow a group between messages. Never add anyone
		// absent from the saved audience, or continue another member's group.
		if reply.DirectTo != "" {
			if derefOrEmpty(parent.AccountID) != account.ID {
				return errChangedMeanwhile
			}
			allowed := parent.DirectRecipients()
			for _, actor := range reply.DirectRecipients() {
				if !slices.Contains(allowed, actor) {
					return errChangedMeanwhile
				}
			}
		}
		if parent.PrivateTo != "" || parent.Private && parent.RemoteID == nil {
			audience = strings.Fields(parent.PrivateTo)
		} else if parent.RemoteID != nil {
			audience = []string{parent.RemoteAuthorURL}
		}
		if parent.Private && !reply.Private || derefOrEmpty(parent.RemotePostID) != derefOrEmpty(reply.RemotePostID) {
			return errChangedMeanwhile
		}
	}
	// A group may have shrunk during moderation or actor discovery.
	for _, actor := range strings.Fields(reply.PrivateTo) {
		if !slices.Contains(audience, actor) {
			return errChangedMeanwhile
		}
	}
	return nil
}

// followedPostPage shows one followed post with the reply form and this
// site's replies to it.
func followedPostPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	data := viewData{"tab": "timeline", "federated": isFederated(account), "notice": followingNotice(httpRequest)}
	if !isFederated(account) {
		return followingRender(writer, httpRequest, "admin/following", followingTr(httpRequest).T("following_title"), data)
	}
	db := solitudes.System.DB
	post, err := remotePostFor(db, account, routeParam(httpRequest, "id"))
	if err != nil {
		return err
	}
	// Draft rendering runs on a POST route. Always return reactions to
	// the readable discussion, preserving its selected answer.
	back := url.URL{Path: "/following/posts/" + post.ID, RawQuery: httpRequest.URL.RawQuery}
	data["return_to"] = noticePath(back.String(), "")
	// A deleted root retains history, but cannot host the reply form of
	// a live child with independent access.
	if post.ThreadRootID != nil {
		if root, err := remotePostFor(db, account, *post.ThreadRootID); err == nil && root.DeletedAt == nil {
			if draft, ok := httpRequest.Context().Value(replyDraftKey{}).(replyDraft); ok {
				// A direct child reply without a discussion field still belongs
				// on its live root. Reuse the GET audience checks for that child.
				return showDraftAgain(writer, httpRequest, draft.content, draft.notice, followedPostPage, httpRequest.URL.Query(), root.ID)
			}
			// Match the public copy suppressed by discussionWindow. Its comment
			// belongs to the answered post and has its own form target and anchor.
			if !post.IsPrivate() && queryValue(httpRequest, "reply_to") == "" && queryValue(httpRequest, "focus") == "" {
				var cm model.Comment
				err := db.Joins("JOIN remote_posts parent ON parent.id=comments.remote_post_id").Where("comments.remote_id=? AND comments.remote_author_url=? AND NOT (comments.private OR comments.is_spam OR comments.held_while_closed) AND parent.deleted_at IS NULL AND coalesce(parent.thread_root_id,parent.id)=?", post.ObjectID, post.AuthorID, root.ID).Take(&cm).Error
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				if err == nil {
					if visible, err := visibleCommentAncestors(db, &cm); err != nil {
						return err
					} else if visible {
						path := "/following/posts/" + root.ID
						if queryValue(httpRequest, "reply_post") == post.ID {
							return redirectResponse(writer, httpRequest, path+"?reply_post="+*cm.RemotePostID+"&reply_to="+cm.ID+"#reply-form", http.StatusFound)
						}
						return redirectResponse(writer, httpRequest, path+"?focus_post="+*cm.RemotePostID+"&focus="+cm.ID+"#d-"+cm.ID, http.StatusFound)
					}
				}
			}
			// Preserve a local reply anchor across the child-to-root redirect.
			if focus, err := uuid.Parse(queryValue(httpRequest, "focus")); err == nil && queryValue(httpRequest, "focus_post") == post.ID {
				return redirectResponse(writer, httpRequest, "/following/posts/"+root.ID+"?focus_post="+post.ID+"&focus="+focus.String()+"#d-"+focus.String(), http.StatusFound)
			}
			if queryValue(httpRequest, "reply_post") == post.ID {
				// A merged post retains the exact parent. Revalidate both IDs in the
				// root discussion below, including the missing-target draft path.
				target := "/following/posts/" + root.ID + "?reply_post=" + post.ID
				if parent := queryValue(httpRequest, "reply_to"); parent != "" {
					target += "&reply_to=" + url.QueryEscape(parent)
				}
				return redirectResponse(writer, httpRequest, target+"#reply-form", http.StatusFound)
			}
			return redirectResponse(writer, httpRequest, "/following/posts/"+root.ID+"?focus_post="+post.ID+"#d-"+post.ID, http.StatusFound)
		}
	}
	data["webmention_enabled"] = webmentionEnabled()
	views := []remotePostView{newRemotePostView(*post)}
	if err := setQuoteModes(db, account.ID, views); err != nil {
		return err
	}
	view := views[0]
	reactions, err := accountReactions(db, account.ID, []string{post.ID})
	if err != nil {
		return err
	}
	view.markVoted(reactions[post.ID])
	view.Liked, view.Boosted = reactions[post.ID][model.ReactionLike], reactions[post.ID][model.ReactionAnnounce]
	// A message sent to the member by name belongs to the messages tab.
	var named int64
	if err := db.Model(&model.RemotePostRecipient{}).Where("post_id = ? AND account_id = ? AND mentioned", post.ID, account.ID).Count(&named).Error; err != nil {
		return err
	}
	if named > 0 {
		data["tab"] = "private"
	}
	discussion, err := discussionWindow(db, post, account.ID, firstNonEmpty(queryValue(httpRequest, "reply_post"), queryValue(httpRequest, "focus_post")), firstNonEmpty(queryValue(httpRequest, "reply_to"), queryValue(httpRequest, "focus")))
	if err != nil {
		return err
	}
	totals, err := replyCounts(db, account.ID, []string{post.ID})
	if err != nil {
		return err
	}
	view.Replies = totals[post.ID]
	data["post"], data["discussion"] = view, discussion
	data["discussion_pending"] = requestThreadFetch(db, post)
	seen := []string{post.ID}
	for _, entry := range discussion {
		if entry.Private && entry.External {
			seen = append(seen, strings.TrimPrefix(entry.Anchor, "d-"))
		}
	}

	// The form answers the post, or the discussion entry chosen with
	// ?reply_post= (and ?reply_to= for a comment).
	data["reply_post"], data["reply_name"], data["reply_private"] = post.ID, post.AuthorName, post.IsPrivate()
	data["audience"] = "public"
	if target := queryValue(httpRequest, "reply_post"); target != "" && (target != post.ID || queryValue(httpRequest, "reply_to") != "") {
		// Losing a private target must not turn this into a public reply.
		data["target_missing"] = true
		wanted := queryValue(httpRequest, "reply_to")
		for _, entry := range discussion {
			if entry.ReplyPost == target && entry.ReplyTo == wanted && !entry.Deleted {
				data["reply_post"], data["reply_to"], data["reply_name"], data["reply_anchor"] = entry.ReplyPost, entry.ReplyTo, entry.AuthorName, entry.Anchor
				data["target_missing"] = false
				data["reply_private"] = entry.Private || post.IsPrivate()
				break
			}
		}
	}
	// A private reply goes to the remote people of the conversation: all
	// of them in a conversation of several, and the remote person also
	// when it answers a member's own reply. The form names them.
	if data["target_missing"] == true {
		data["notice"] = "private_conversation_changed"
	} else if data["reply_private"] == true {
		// The form names whom the reply goes to: a read that fails is an
		// error, as the name shown would not be who receives it.
		target := post
		if id, _ := data["reply_post"].(string); id != post.ID {
			var other model.RemotePost
			if err := db.Take(&other, "id = ?", id).Error; err == nil {
				target = &other
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		var replyTo *string
		if id, _ := data["reply_to"].(string); id != "" {
			replyTo = &id
		}
		recipients, err := privateReplyRecipients(replyTo, target)
		if err != nil {
			return err
		}
		tr := followingTr(httpRequest)
		data["audience"] = mentionAudience(recipients)
		data["reply_name"] = mentionNames(recipients, tr.T("name_separator"))
	}
	return renderFollowingPage(writer, httpRequest, "admin/following_post", followingTr(httpRequest).T("following_post_title"), data, followingReceipts{messages: seen})
}

// A draft must survive a deleted or inaccessible target. Show only the
// member's own text: no redirect, fallback public form or target metadata.
func unavailableReplyDraft(w http.ResponseWriter, r *http.Request, err error) error {
	var failure *httpError
	if !errors.Is(err, gorm.ErrRecordNotFound) && !(errors.As(err, &failure) && (failure.Code == 404 || failure.Code == 410)) {
		return err
	}
	if formValue(r, "discussion") == "" && formValue(r, "submission") == "" && formValue(r, "audience") == "" {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return err
	}
	return followingRender(w, r, "admin/following_post", followingTr(r).T("following_post_title"), viewData{"tab": "timeline", "federated": true, "target_missing": true, "draft": formValue(r, "content"), "notice": "private_conversation_changed"})
}

// replyToFollowedPost publishes a member's reply: as a fediverse reply to
// the post (mentioning its author) and, for a feed entry, with a
// Webmention to its site. reply_to continues a conversation of a reply
// page instead.
func replyToFollowedPost(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := requireFederatedMember(writer, httpRequest)
	if err != nil {
		return err
	}
	db := solitudes.System.DB
	postID := routeParam(httpRequest, "id")
	if _, err := uuid.Parse(postID); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	// Sent again (a double click, a reload), the form leads where it
	// led the first time, nothing sent twice (see formSubmission).
	submission := submissionOf(httpRequest, account.ID)
	if handled, err := submission.answerSentBefore(writer, httpRequest); handled || err != nil {
		return err
	}
	var parent *model.Comment
	if replyTo := formValue(httpRequest, "reply_to"); replyTo != "" {
		if _, err := uuid.Parse(replyTo); err != nil {
			return newHTTPError(http.StatusBadRequest)
		}
		parent = &model.Comment{}
		if err := visibleComments(db).Where(privateCommentCondition(""), account.ID).Take(parent, "id = ? AND remote_post_id = ?", replyTo, postID).Error; err != nil {
			return unavailableReplyDraft(writer, httpRequest, err)
		}
		if visible, err := visibleCommentAncestors(db, parent); err != nil {
			return err
		} else if !visible {
			return unavailableReplyDraft(writer, httpRequest, gorm.ErrRecordNotFound)
		}
	}
	var post *model.RemotePost
	if parent != nil {
		// A public reply page can be answered by any member who joined
		// the fediverse, whether or not they follow the post's source.
		post = &model.RemotePost{}
		if err := db.Take(post, "id = ?", postID).Error; err != nil {
			return unavailableReplyDraft(writer, httpRequest, err)
		}
		// Only a private post is ever held, for some of its recipients:
		// checked as the member sees it.
		if post.IsPrivate() {
			if post, err = remotePostFor(db, account, postID); err != nil {
				return unavailableReplyDraft(writer, httpRequest, err)
			}
		}
	} else if post, err = remotePostFor(db, account, postID); err != nil {
		return unavailableReplyDraft(writer, httpRequest, err)
	}
	back := "/following/posts/" + post.ID
	if parent != nil {
		back = replyPagePath(parent)
	}
	content := multilineFormText(formValue(httpRequest, "content"))
	if content == "" {
		return newHTTPError(http.StatusBadRequest, "write a reply")
	}
	if post.DeletedAt != nil {
		return unavailableReplyDraft(writer, httpRequest, newHTTPError(http.StatusGone, "the post was deleted"))
	}
	if root := formValue(httpRequest, "discussion"); root != "" && root != post.ID {
		if root != derefOrEmpty(post.ThreadRootID) {
			return unavailableReplyDraft(writer, httpRequest, newHTTPError(http.StatusNotFound))
		}
		discussion, err := remotePostFor(db, account, root)
		if err != nil {
			return unavailableReplyDraft(writer, httpRequest, err)
		}
		if discussion.DeletedAt != nil {
			return unavailableReplyDraft(writer, httpRequest, newHTTPError(http.StatusGone))
		}
	}
	// The page the form was on, with the text written (see
	// showDraftAgain): a private conversation is answered on the post's
	// page, a public one on its reply page.
	draftAgain := func(notice string) error {
		if parent != nil && !parent.Private && !post.IsPrivate() && formValue(httpRequest, "discussion") == "" {
			return showDraftAgain(writer, httpRequest, content, notice, replyPage, url.Values{"reply_to": {parent.ID}}, conversationRoot(parent))
		}
		query := url.Values{"reply_post": {post.ID}}
		if parent != nil {
			query.Set("reply_to", parent.ID)
		}
		return showDraftAgain(writer, httpRequest, content, notice, followedPostPage, query, formValue(httpRequest, "discussion"))
	}
	if utf8.RuneCountInString(content) > maxReplyRunes {
		return draftAgain("following_error_reply_length")
	}
	if err := checkOutgoingQuota(db, account, time.Now()); err != nil {
		// Only the limit is the member's to wait for; a count that failed
		// is this site's error, and was shown as the limit.
		if !errors.Is(err, errOutgoingLimit) {
			return err
		}
		return draftAgain(errOutgoingLimit.Key)
	}
	// An answer to a private post or reply stays private: it goes only to
	// the fixed audience shown on the form, which can include a group.
	comment := model.Comment{ID: uuid.NewString(), CreatedAt: time.Now(), Nickname: account.Nickname, Email: account.Email, AccountID: &account.ID, Account: account, Content: content,
		Markdown: true, RemotePostID: &post.ID, RemotePost: post, IP: requestIP(httpRequest), UserAgent: httpRequest.UserAgent(),
		Private: post.IsPrivate() || (parent != nil && parent.Private)}
	if parent != nil {
		comment.ReplyTo = &parent.ID
	}
	if solitudes.System.Config().Akismet != "" && !account.Role.IsAdmin() {
		// A failed check holds the reply for review: it once failed the
		// request and lost the reply.
		comment.IsSpam = akismetSaysSpam(&akismet.Comment{Blog: publicBaseURL(), UserIP: requestIP(httpRequest), UserAgent: httpRequest.UserAgent(),
			CommentType: "reply", Referrer: httpRequest.Referer(), Permalink: post.URL, CommentAuthor: account.Nickname,
			CommentAuthorEmail: account.Email, CommentContent: content})
	}
	// Saved with what announces it, the fediverse reply and, for a feed
	// entry, its Webmention, or not at all (see saveAndSend): the form
	// comes back with the text, read-only if the target disappeared.
	work := &outgoingWork{}
	// Whom a private reply goes to is kept with it, held or not (see
	// model.Comment.PrivateTo).
	recipients, err := replyRecipients(httpRequest.Context(), &comment)
	if err != nil {
		log.Printf("reply to %s not sent: %v", post.ID, err)
		return draftAgain(errNotSentNotice)
	}
	if audienceChanged(httpRequest, &comment) {
		return draftAgain("private_conversation_changed")
	}
	if !comment.IsSpam {
		prepared, err := commentDelivery(&comment, nil, "Create")
		if err != nil {
			log.Printf("reply to %s not sent: %v", post.ID, err)
			return draftAgain(errNotSentNotice)
		}
		work.deliver(prepared)
		notification, err := prepareReplyWebmention(&comment, post)
		if err != nil {
			log.Printf("reply to %s not sent: %v", post.ID, err)
			return draftAgain(errNotSentNotice)
		}
		work.notify(notification)
	}
	// Answered from a post's discussion, the member stays there; a private
	// reply, which has no public page, always returns to its discussion.
	location := replyPagePath(&comment)
	discussion := formValue(httpRequest, "discussion")
	if comment.Private && discussion == "" {
		// The parent may belong to a different private audience.
		discussion = post.ID
	}
	switch {
	case comment.IsSpam:
		// Link straight to the discussion. A second redirect from a child
		// post or private reply would discard the moderation notice.
		if discussion != "" || parent == nil && post.ThreadRootID != nil {
			root := post.ID
			// Thread membership does not grant access to a private root.
			// Match the redirect on GET so it cannot eat the notice.
			if post.ThreadRootID != nil {
				if parentPost, err := remotePostFor(db, account, *post.ThreadRootID); err == nil && parentPost.DeletedAt == nil {
					root = parentPost.ID
				}
			}
			back = "/following/posts/" + root + "?focus_post=" + post.ID
			if parent != nil {
				back += "&focus=" + parent.ID + "#d-" + parent.ID
			} else {
				back += "#d-" + post.ID
			}
		}
		location = noticePath(back, "reply_held")
	case discussion != "" && (discussion == post.ID || (post.ThreadRootID != nil && *post.ThreadRootID == discussion)):
		location = "/following/posts/" + discussion + "?focus_post=" + post.ID + "&focus=" + comment.ID + "#d-" + comment.ID
	}
	if err := saveAndSend(work, func(tx *gorm.DB) error {
		if err := submission.claim(tx, location); err != nil {
			return err
		}
		if err := reserveOutgoing(tx, account, 1); err != nil {
			return err
		}
		if err := confirmReplySubmission(tx, account, &comment, parent, recipients, discussion); err != nil {
			return err
		}
		return tx.Omit("Account", "RemotePost").Create(&comment).Error
	}); err != nil {
		if errors.Is(err, errSubmittedBefore) {
			if handled, err := submission.answerSentBefore(writer, httpRequest); handled || err != nil {
				return err
			}
			// A different draft collided with an already used token. Render a fresh form.
		}
		log.Printf("reply to %s not saved: %v", post.ID, err)
		return draftAgain(errNotSentNotice)
	}
	return redirectResponse(writer, httpRequest, location, http.StatusSeeOther)
}

// reactToFollowedPost likes or boosts a fediverse post, or takes it back.
func reactToFollowedPost(writer http.ResponseWriter, httpRequest *http.Request) error {
	account, err := requireFederatedMember(writer, httpRequest)
	if err != nil {
		return err
	}
	db := solitudes.System.DB
	post, err := remotePostFor(db, account, routeParam(httpRequest, "id"))
	if err != nil {
		return err
	}
	kind := formValue(httpRequest, "kind")
	if kind != model.ReactionLike && kind != model.ReactionAnnounce {
		return newHTTPError(http.StatusBadRequest)
	}
	back := noticePath(safeReturnPath(formValue(httpRequest, "return_to")), "")
	if back == "" {
		back = "/following/posts/" + post.ID
	}
	if post.Kind != model.FollowKindFediverse || post.AuthorID == "" || post.DeletedAt != nil {
		return newHTTPError(http.StatusBadRequest, "only fediverse posts can be liked or boosted")
	}
	parent := post
	commentID := formValue(httpRequest, "comment_id")
	if httpRequest.PostForm.Has("comment_id") {
		post, err = answerReactionTarget(db, account, parent, commentID, false)
		if err != nil {
			return err
		}
	}
	// A boost would show a private post to the member's followers.
	if kind == model.ReactionAnnounce && post.IsPrivate() && formValue(httpRequest, "undo") != "1" {
		return newHTTPError(http.StatusBadRequest, errPrivateBoost.Error())
	}
	var existing model.RemoteReaction
	// A read that fails is an error: taken for "not liked", an undo did
	// nothing and the page said it was done.
	err = gorm.ErrRecordNotFound
	if post.ID != "" {
		err = db.Take(&existing, "account_id = ? AND post_id = ? AND kind = ?", account.ID, post.ID, kind).Error
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	found := err == nil
	if formValue(httpRequest, "undo") == "1" {
		if found {
			// Taken back with its Undo, or not at all (see saveAndSend).
			undo, err := reactionDelivery(&existing, post, true)
			if err != nil {
				log.Printf("undo %s of %s not sent: %v", kind, post.ID, err)
				return redirectWithNotice(writer, httpRequest, back, errNotSentNotice)
			}
			work := &outgoingWork{}
			work.deliver(undo)
			// Taken back once: undone meanwhile by another request (and
			// maybe made again), its Undo was sent twice and withdrew the
			// new Like still queued (see prepareDelivery).
			if err := saveAndSend(work, func(tx *gorm.DB) error {
				var identity *model.RemotePost
				if post.ThreadRootID != nil && !readablePost(post) {
					var err error
					identity, err = lockAnswerIdentity(tx, post.AuthorID, post.ObjectID)
					if err != nil {
						return err
					}
				}
				result := tx.Delete(&existing)
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected == 0 {
					return errAlreadyDone
				}
				if identity != nil && identity.ID == post.ID {
					return tx.Where("NOT EXISTS (SELECT 1 FROM remote_reactions WHERE post_id=?)", post.ID).Delete(identity).Error
				}
				return nil
			}); err != nil && !errors.Is(err, errAlreadyDone) {
				log.Printf("undo %s of %s not saved: %v", kind, post.ID, err)
				return redirectWithNotice(writer, httpRequest, back, errNotSentNotice)
			}
		}
		return redirectResponse(writer, httpRequest, back, http.StatusSeeOther)
	}
	if found {
		return redirectResponse(writer, httpRequest, back, http.StatusSeeOther)
	}
	if err := checkOutgoingQuota(db, account, time.Now()); err != nil {
		// See replyToFollowedPost: a count that failed is no limit.
		if !errors.Is(err, errOutgoingLimit) {
			return err
		}
		return redirectWithNotice(writer, httpRequest, back, errOutgoingLimit.Key)
	}
	reaction := model.RemoteReaction{AccountID: account.ID, PostID: post.ID, Kind: kind, ActivityID: newActivityID(account.ID), CreatedAt: time.Now()}
	// Kept with its Like or Announce, or not at all (see saveAndSend):
	// kept alone, the page showed it liked while its author never knew.
	delivery, err := reactionDelivery(&reaction, post, false)
	if err != nil {
		log.Printf("%s of %s not sent: %v", kind, post.ID, err)
		return redirectWithNotice(writer, httpRequest, back, errNotSentNotice)
	}
	work := &outgoingWork{}
	work.deliver(delivery)
	if err := saveAndSend(work, func(tx *gorm.DB) error {
		if err := reserveOutgoing(tx, account, 1); err != nil {
			return err
		}
		if commentID != "" {
			target, err := answerReactionTarget(tx, account, parent, commentID, true)
			if err != nil {
				return err
			}
			if target.AuthorID != post.AuthorID || target.ObjectID != post.ObjectID {
				return errChangedMeanwhile
			}
			reaction.PostID = target.ID
		}
		// Serialize with withdrawal. A private post can be liked but never boosted.
		locked, err := lockReplyPost(tx, account, reaction.PostID, false)
		if err != nil {
			return err
		}
		if locked.IsPrivate() && kind == model.ReactionAnnounce {
			return errChangedMeanwhile
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&reaction)
		if result.Error == nil && result.RowsAffected == 0 {
			// Liked meanwhile (another request): that one was sent.
			return errAlreadyDone
		}
		return result.Error
	}); err != nil && !errors.Is(err, errAlreadyDone) {
		log.Printf("%s of %s not saved: %v", kind, post.ID, err)
		return redirectWithNotice(writer, httpRequest, back, errNotSentNotice)
	}
	return redirectResponse(writer, httpRequest, back, http.StatusSeeOther)
}

// conversationEntry is one comment of a reply page.
type conversationEntry struct {
	Comment    *model.Comment
	Root       bool
	ParentName string
	AuthorName string
	AuthorURL  string
	Avatar     string
	Remote     bool
}

// replyPage serves a response to a verified Webmention or a followed post: the
// reply (an h-entry with u-in-reply-to, so the answered site can verify a
// Webmention), a short quote of what it answers, and the conversation.
func replyPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	db := solitudes.System.DB
	id := routeParam(httpRequest, "id")
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	var root model.Comment
	// A new private message (direct_to) has no page either: its author
	// reads it among their messages, administrators in the comment review.
	// Only a reply that is not here is 404: a read that failed was 404
	// too, which tells search engines and servers the page is gone.
	if err := db.Take(&root, "id = ? AND (remote_post_id IS NOT NULL OR article_id IS NOT NULL) AND direct_to=''", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return err
	}
	if root.ArticleID != nil {
		return articleCommentPage(writer, httpRequest, id)
	}
	viewer := currentAccount(writer, httpRequest)
	moderator := viewer != nil && viewer.Role.IsAdmin()
	// A member page may start below a fetched post whose parent was hidden.
	if !moderator && !root.Private {
		if ok, err := visibleCommentAncestors(db, &root); err != nil {
			return err
		} else if !ok {
			return newHTTPError(http.StatusNotFound)
		}
	}
	// An answer in a conversation redirects to the conversation's page,
	// for those who may read both. Redirected first, anyone knowing the id
	// of an answer in a private conversation learned that it existed and
	// the id of the conversation.
	if root.ReplyTo != nil {
		answer := root
		// Who may read the answer is decided by the conversation it is in:
		// a lookup up the conversation that fails is an error, not the
		// comment where it stopped taken for the conversation.
		conversationID, err := conversationRootOf(&answer)
		if err != nil {
			return err
		}
		// A promoted member branch already has its own page. Redirecting
		// it to itself here would make the surviving answer unreachable.
		if conversationID != answer.ID {
			var conversation model.Comment
			if err := db.Take(&conversation, "id = ? AND remote_post_id IS NOT NULL", conversationID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return newHTTPError(http.StatusNotFound)
				}
				return err
			}
			owner := viewer != nil && conversation.AccountID != nil && *conversation.AccountID == viewer.ID
			// The answer's own author may open it too, as the conversation's
			// page shows a member their own private replies
			// (privateCommentCondition): compared with the conversation's
			// author only, a member opening their own private answer got 404.
			author := viewer != nil && answer.AccountID != nil && *answer.AccountID == viewer.ID
			hidden := answer.IsSpam || conversation.IsSpam || answer.Private || conversation.Private
			if !moderator && (conversation.AccountID == nil || hidden && !owner && !author) {
				return newHTTPError(http.StatusNotFound)
			}
			if httpRequest.Context().Value(replyDraftKey{}) != nil {
				return newHTTPError(http.StatusNotFound)
			}
			return redirectResponse(writer, httpRequest, replyPagePath(&answer), http.StatusMovedPermanently)
		}
	}
	owner := viewer != nil && root.AccountID != nil && *root.AccountID == viewer.ID
	if root.AccountID == nil || (root.IsSpam && !owner && !moderator) {
		return newHTTPError(http.StatusNotFound)
	}
	var post model.RemotePost
	if err := db.Take(&post, "id = ?", *root.RemotePostID).Error; err != nil {
		return err
	}
	// A private reply has no public page: its author reads it in the
	// discussion, administrators review it here, nobody else learns of it.
	if root.Private && !moderator {
		if !owner {
			return newHTTPError(http.StatusNotFound)
		}
		discussion := post.ID
		if httpRequest.Context().Value(replyDraftKey{}) != nil {
			return newHTTPError(http.StatusNotFound)
		}
		return redirectResponse(writer, httpRequest, "/following/posts/"+discussion+"?focus_post="+post.ID+"&focus="+root.ID+"#d-"+root.ID, http.StatusFound)
	}
	var all []*model.Comment
	// No visitor has this id: anonymous readers see public comments only.
	viewerID := uuid.Nil.String()
	if viewer != nil {
		viewerID = viewer.ID
	}
	// The conversation is read from the reply down its answers, the reply
	// first. Read as the post's first comments by time, it missed the
	// reply under a post with more than maxConversationComments earlier
	// comments: the page answered 404, or took an answer without an
	// account for the reply and failed.
	visible, arguments := "TRUE", []any{root.ID, post.ID}
	if !moderator {
		visible = privateCommentCondition("c")
		arguments = append(arguments, viewerID)
	}
	// The browser never sends the fragment. Pin the requested answer and
	// root before limiting the window, then display that window in time order.
	focus := firstNonEmpty(queryValue(httpRequest, "reply_to"), queryValue(httpRequest, "focus"))
	arguments = append(arguments, root.ID, focus, maxConversationComments, root.ID)
	if err := db.Raw(`WITH RECURSIVE thread AS (
			SELECT id FROM comments WHERE id = ?
			UNION
			SELECT c.id FROM comments c JOIN thread t ON c.reply_to = t.id
			WHERE c.remote_post_id = ? AND c.is_spam = false AND `+visible+`)
		SELECT * FROM (SELECT c.* FROM comments c JOIN thread USING (id)
 ORDER BY c.id = ? DESC, c.id::text = ? DESC, c.created_at DESC, c.id DESC LIMIT ?) answers
 ORDER BY id = ? DESC, created_at, id`, arguments...).Scan(&all).Error; err != nil {
		return err
	}
	if err := loadCommentAccounts(all); err != nil {
		return err
	}
	byID := map[string]*model.Comment{}
	for _, comment := range all {
		byID[comment.ID] = comment
	}
	// The recursive query already proved reachability through visible
	// answers. A parent outside this window must not hide its descendant.
	var entries []conversationEntry
	for _, comment := range all {
		entry := conversationEntry{Comment: comment, Root: comment.ID == root.ID, AuthorName: comment.PublicName()}
		if comment.RemoteID != nil {
			entry.Remote, entry.AuthorURL, entry.Avatar = true, externalLink(comment.Website), proxiedImageURL(comment.RemoteAvatar)
		} else if comment.Account != nil {
			entry.AuthorURL = profilePath(comment.Account)
		}
		if comment.ReplyTo != nil && *comment.ReplyTo != root.ID {
			if parent := byID[*comment.ReplyTo]; parent != nil {
				entry.ParentName = parent.PublicName()
			}
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return newHTTPError(http.StatusNotFound)
	}
	replyTo := entries[0].Comment
	if wanted := queryValue(httpRequest, "reply_to"); wanted != "" {
		for _, entry := range entries {
			if entry.Comment.ID == wanted && !entry.Comment.IsSpam {
				replyTo = entry.Comment
			}
		}
	}
	author := entries[0].Comment.Account
	if !entries[0].Root || author == nil {
		return newHTTPError(http.StatusNotFound)
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	// Redact the edition before building a view, including signed attachments.
	if post.Kind == model.FollowKindFeed {
		post.Title, post.Summary, post.Content, post.Attachments = "", "", "", ""
	}
	quote := newRemotePostView(post)
	data := viewData{"title": tr.T("reply_page_title", author.Nickname), "desc": clipText(commentText(root.Content, root.Markdown), 160),
		"root": entries[0], "conversation": entries[1:], "post": quote, "quote": clipText(quote.Text, 280),
		"author": author, "owner": owner, "moderator": moderator, "can_reply": isFederated(viewer) && !root.IsSpam && post.DeletedAt == nil,
		"reply_to": replyTo, "notice": followingNotice(httpRequest), "held": root.IsSpam, "private": root.Private}
	// Authors with a fediverse account can write to the people answering.
	data["can_message"] = isFederated(viewer)
	if root.Private {
		data["can_reply"] = false
	}
	// Never silently retarget an answer or hide its draft behind a disabled form.
	if wanted := queryValue(httpRequest, "reply_to"); wanted != "" && replyTo.ID != wanted {
		data["can_reply"] = false
	}
	if httpRequest.Context().Value(replyDraftKey{}) != nil && data["can_reply"] != true {
		return newHTTPError(http.StatusGone)
	}
	if owner || moderator || root.Private {
		writer.Header().Set("Cache-Control", "private, no-store")
	}
	withReplyDraft(httpRequest, data)
	return renderPage(writer, httpRequest, http.StatusOK, "site/reply", injectSiteData(writer, httpRequest, data))
}

// deleteReplyHandler removes a reply (with its fediverse copy) at the
// request of its author or an administrator.
func deleteReplyHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	db := solitudes.System.DB
	if _, err := uuid.Parse(routeParam(httpRequest, "id")); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	var comment model.Comment
	if err := db.Take(&comment, "id = ? AND (remote_post_id IS NOT NULL OR direct_to <> '') AND account_id IS NOT NULL", routeParam(httpRequest, "id")).Error; err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	owner := *comment.AccountID == account.ID
	if !owner && !account.Role.IsAdmin() {
		return newHTTPError(http.StatusForbidden)
	}
	// A deleted answer returns to its conversation; a deleted reply page to
	// the member's reading page, or to the reply list for a moderator.
	// A promoted page can still have a remote parent.
	rootID, err := conversationRootOf(&comment)
	if err != nil {
		return err
	}
	back := "/replies/" + rootID
	if rootID == comment.ID {
		back = "/following"
		if !owner {
			back = "/admin/comments?scope=replies"
		}
	}
	notice := "reply_deleted"
	// A new private message is withdrawn from the messages page, and so is
	// a private reply withdrawn there (only that page is accepted).
	if owner && (comment.DirectTo != "" || (comment.Private && formValue(httpRequest, "return_to") == "/following/private")) {
		back, notice = "/following/private", "message_deleted"
	}
	// A moderator's removal is recorded with it (see moderationRecord).
	var record moderationRecord
	if !owner {
		record = auditModeration(writer, httpRequest, "comment.delete", comment.ID, "")
	}
	if err := deleteCommentAndWithdraw(comment, record); err != nil {
		return err
	}
	if strings.Contains(back, "#") {
		back = strings.SplitN(back, "#", 2)[0]
	}
	return redirectWithNotice(writer, httpRequest, back, notice)
}

// remotePostLabel names a followed post in one short line: its title, or
// the start of its text.
func remotePostLabel(post *model.RemotePost) string {
	if post == nil {
		return ""
	}
	if post.Title != "" {
		return clipText(post.Title, 80)
	}
	if text := usercontent.RemoteText(post.Content); text != "" {
		return clipText(text, 80)
	}
	return post.URL
}

// remotePostHost is the site a followed post lives on.
func remotePostHost(post *model.RemotePost) string {
	if post == nil {
		return ""
	}
	parsed, err := url.Parse(post.URL)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}
