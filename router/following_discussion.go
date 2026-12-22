package router

import (
	"errors"
	"html/template"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes/internal/model"
)

// Bounds of a discussion shown on a followed post's page.
const maxDiscussionEntries = 500

// discussionEntry is one reply in a followed post's discussion: a reply
// fetched from the fediverse, a member's reply, or an answer to a member.
type discussionEntry struct {
	AuthorEmojis string
	Poll         *remotePoll
	Anchor       string
	AuthorName   string
	AuthorURL    string
	Handle       string
	Avatar       string
	AvatarSeed   string
	External     bool
	Member       bool
	Title        string
	HTML         template.HTML
	Summary      string
	Sensitive    bool
	// Private marks a followers-only or direct post, or a member's private
	// reply: only its recipients see it.
	Private     bool
	Attachments []remoteAttachmentView
	Deleted     bool
	PublishedAt time.Time
	// Link is the reply's own page: on its server, or its reply page here.
	Link string
	// Only link to a parent present in the same authorized window.
	ParentName, ParentAnchor string
	// ReplyPost and ReplyTo are what an answer to this entry is sent to.
	ReplyPost string
	ReplyTo   string
	// ReactPost is set for fediverse posts, which can be liked and boosted.
	ReactPost    string
	ReactComment string
	// NoBoost hides the boost of a private post.
	NoBoost bool
	Liked   bool
	Boosted bool
	// MessageTo is the account a private message to this entry's author
	// goes to; set for authors of other servers.
	MessageTo string
}

type discussionNode struct {
	key, parent string
	entry       discussionEntry
}

// loadDiscussion lists the replies of a followed post as a thread, each
// after the one it answers. Replies whose parent is unknown here (not
// fetched, or deleted) are shown as answers to the post.
func loadDiscussion(db *gorm.DB, root *model.RemotePost, viewerID string) ([]discussionEntry, error) {
	return discussionWindow(db, root, viewerID, "", "")
}

// The timeline and the detail view share the same grants and moderation
// checks. root is either a bound UUID or a column of the requested roots.
func visibleDiscussionRows(root string) string {
	return `WITH RECURSIVE allowed AS (
 SELECT p.id,p.object_id,p.author_id,p.visibility,p.published_at FROM remote_posts p
 WHERE p.thread_root_id=` + root + ` AND p.id NOT IN (` + hiddenDiscussionPosts(root) + `) AND ` + privatePostCondition("p") + `
 ), parents AS (SELECT id FROM allowed UNION ALL SELECT ` + root + `), visible AS (
 SELECT id FROM comments WHERE remote_post_id IN (SELECT id FROM parents) AND reply_to IS NULL
 AND NOT (is_spam OR held_while_closed) AND ` + privateCommentCondition("") + `
 UNION SELECT c.id FROM comments c JOIN visible v ON c.reply_to=v.id
 WHERE c.remote_post_id IN (SELECT id FROM parents) AND NOT (c.is_spam OR c.held_while_closed) AND ` + privateCommentCondition("c") + `
 )`
}

// Take two bounded windows, then fetch the other half of each selected
// public pair. Neither a presentation limit nor a focus link can authorize
// a hidden branch. Matching only the object would merge different authors.
func discussionRows(db *gorm.DB, rootID, viewerID, postID, commentID string) ([]model.RemotePost, []*model.Comment, error) {
	selection := visibleDiscussionRows("?::uuid") + `, recent_posts AS (
 SELECT id FROM allowed ORDER BY (id::text=?) DESC,published_at DESC,id DESC LIMIT ?
 ), recent_comments AS (
 SELECT id FROM comments WHERE id IN (SELECT id FROM visible) AND (account_id IS NOT NULL OR remote_id IS NOT NULL)
 AND (remote_post_id=? OR remote_post_id IN (SELECT id FROM recent_posts))
 ORDER BY (id::text=?) DESC,created_at DESC,id DESC LIMIT ?
 ), pairs AS (
 SELECT c.id AS comment_id,p.id AS post_id FROM comments c JOIN allowed p ON p.object_id=c.remote_id AND p.author_id=c.remote_author_url
 WHERE NOT c.private AND p.visibility IN ('public','unlisted') AND c.id IN (SELECT id FROM visible)
 AND (c.id IN (SELECT id FROM recent_comments) OR p.id IN (SELECT id FROM recent_posts))
 ) SELECT id,true AS post FROM recent_posts UNION SELECT post_id,true FROM pairs
 UNION SELECT id,false FROM recent_comments UNION SELECT comment_id,false FROM pairs`
	var selected []struct {
		ID   string
		Post bool
	}
	if err := db.Raw(selection, rootID, rootID, viewerID, rootID, viewerID, viewerID, postID, maxDiscussionEntries, rootID, commentID, maxDiscussionEntries).Scan(&selected).Error; err != nil {
		return nil, nil, err
	}
	var postIDs, commentIDs []string
	for _, row := range selected {
		if row.Post {
			postIDs = append(postIDs, row.ID)
		} else {
			commentIDs = append(commentIDs, row.ID)
		}
	}
	var posts []model.RemotePost
	var comments []*model.Comment
	if len(postIDs) > 0 {
		if err := db.Where("id IN ? AND thread_root_id=?", postIDs, rootID).Where(privatePostCondition("remote_posts"), viewerID).Order("published_at DESC,id DESC").Find(&posts).Error; err != nil {
			return nil, nil, err
		}
	}
	if len(commentIDs) > 0 {
		if err := db.Where("id IN ? AND NOT (is_spam OR held_while_closed)", commentIDs).Where(privateCommentCondition(""), viewerID).Order("created_at DESC,id DESC").Find(&comments).Error; err != nil {
			return nil, nil, err
		}
	}
	return posts, comments, nil
}

func discussionWindow(db *gorm.DB, root *model.RemotePost, viewerID, postID, commentID string) ([]discussionEntry, error) {
	posts, comments, err := discussionRows(db, root.ID, viewerID, postID, commentID)
	if err != nil {
		return nil, err
	}
	postIDs := []string{root.ID}
	live := map[string]bool{root.ID: root.DeletedAt == nil}
	objectByPost := map[string]string{root.ID: root.ObjectID}
	for _, post := range posts {
		postIDs = append(postIDs, post.ID)
		live[post.ID] = post.DeletedAt == nil
		objectByPost[post.ID] = post.ObjectID
	}
	if err := loadCommentAccounts(comments); err != nil {
		return nil, err
	}
	reactions, err := accountReactions(db, viewerID, postIDs)
	if err != nil {
		return nil, err
	}
	commentKey := func(comment *model.Comment) string {
		if comment.RemoteID != nil {
			return *comment.RemoteID
		}
		return publishedCommentID(comment, nil)
	}
	// Answers to members name their authors by fediverse handle, as the
	// fetched replies do.
	actors := map[string]*model.RemoteActor{}
	var actorIDs, answerObjects, revocationKeys []string
	for _, comment := range comments {
		if comment.RemoteID != nil && comment.RemoteAuthorURL != "" {
			actorIDs = append(actorIDs, comment.RemoteAuthorURL)
			if publicReactionAnswer(comment) {
				answerObjects = append(answerObjects, *comment.RemoteID)
				revocationKeys = append(revocationKeys, remoteObjectKey(comment.RemoteAuthorURL, "post:"+*comment.RemoteID))
			}
		}
	}
	if len(actorIDs) > 0 {
		var known []model.RemoteActor
		if err := db.Where("id IN ?", actorIDs).Find(&known).Error; err != nil {
			return nil, err
		}
		for i := range known {
			actors[known[i].ID] = &known[i]
		}
	}
	// A separately removed or inaccessible copy must not become actionable
	// just because the comment is still visible. Check the whole window at once.
	unavailable := map[string]bool{}
	if len(answerObjects) > 0 {
		var keys []string
		if err := db.Raw("SELECT key FROM remote_object_revocations WHERE key IN ? UNION ALL SELECT object_id FROM remote_posts WHERE object_id IN ?", revocationKeys, answerObjects).Scan(&keys).Error; err != nil {
			return nil, err
		}
		for _, key := range keys {
			unavailable[key] = true
		}
	}
	keyByComment := map[string]string{}
	local := map[string]*model.Comment{}
	for _, comment := range comments {
		keyByComment[comment.ID] = commentKey(comment)
		if comment.RemoteID == nil {
			local[comment.ID] = comment
		}
	}
	// Moderation applies even if the comment was excluded by the visibility
	// filter or page limit. Keep the post IDs above for their child replies.
	var copies []string
	for _, post := range posts {
		copies = append(copies, post.ObjectID)
	}
	var answeredIDs []string
	if len(copies) > 0 {
		if err := db.Table("comments AS c").Joins("JOIN remote_posts copy ON copy.object_id=c.remote_id AND copy.author_id=c.remote_author_url JOIN remote_posts parent ON parent.id=c.remote_post_id").Where("c.remote_id IN ? AND NOT c.private AND copy.visibility IN ('public','unlisted') AND COALESCE(parent.thread_root_id,parent.id)=?", copies, root.ID).Pluck("remote_id", &answeredIDs).Error; err != nil {
			return nil, err
		}
	}
	answered := map[string]bool{}
	for _, id := range answeredIDs {
		answered[id] = true
	}
	var nodes []discussionNode
	type remoteIdentity struct{ object, author string }
	merged := map[remoteIdentity]discussionEntry{}
	for _, post := range posts {
		view := newRemotePostView(post)
		view.markVoted(reactions[post.ID])
		entry := discussionEntry{Anchor: "d-" + post.ID, AuthorName: post.AuthorName, AuthorEmojis: post.AuthorEmojis, Poll: view.Poll, AuthorURL: externalLink(post.AuthorURL),
			Handle: post.AuthorHandle, Avatar: view.Avatar, AvatarSeed: post.AuthorID, External: true, Title: post.Title, HTML: view.HTML,
			Summary: view.Post.Summary, Sensitive: post.Sensitive, Private: post.IsPrivate(), Attachments: view.Attachments, Deleted: post.DeletedAt != nil, PublishedAt: post.PublishedAt,
			Link: externalLink(post.URL)}
		if !entry.Deleted {
			entry.ReplyPost = post.ID
			if post.AuthorID != "" {
				entry.ReactPost, entry.NoBoost = post.ID, post.IsPrivate()
				entry.Liked, entry.Boosted = reactions[post.ID][model.ReactionLike], reactions[post.ID][model.ReactionAnnounce]
				entry.MessageTo = post.AuthorID
			}
		}
		if answered[post.ObjectID] {
			if !entry.Deleted {
				merged[remoteIdentity{post.ObjectID, post.AuthorID}] = entry
			}
			continue
		}
		// An answer can still name a previous publication of a visible
		// member reply. Never attach malformed or future generations.
		parent := post.InReplyTo
		if rest, ok := strings.CutPrefix(parent, commentObjectID("")); ok {
			id, generation, valid := splitObjectGeneration(rest)
			if cm := local[id]; valid && cm != nil && generation <= cm.FederationGeneration {
				parent = keyByComment[id]
			}
		}
		nodes = append(nodes, discussionNode{key: post.ObjectID, parent: parent, entry: entry})
	}
	for _, comment := range comments {
		entry := discussionEntry{Anchor: "d-" + comment.ID, AuthorName: comment.PublicName(), AuthorEmojis: comment.AuthorEmojis, HTML: displayedComment(comment.Content, comment.Markdown, comment.Source, comment.RemoteEmojis),
			PublishedAt: comment.CreatedAt, Private: comment.Private}
		// History survives withdrawal. Only a live post can host a new reply.
		if live[*comment.RemotePostID] {
			entry.ReplyPost, entry.ReplyTo = *comment.RemotePostID, comment.ID
		}
		if comment.RemoteID != nil {
			entry.External, entry.AuthorURL, entry.Avatar, entry.AvatarSeed = true, externalLink(comment.Website), proxiedImageURL(comment.RemoteAvatar), comment.RemoteAuthorURL
			entry.MessageTo = comment.RemoteAuthorURL
			entry.Link = externalLink(comment.RemoteURL)
			// Keep one moderated body and the controls for its public post copy.
			if post, ok := merged[remoteIdentity{*comment.RemoteID, comment.RemoteAuthorURL}]; ok && !comment.Private {
				if entry.ReplyPost == "" {
					entry.ReplyPost = post.ReplyPost
				}
				// Article and Page titles live only on the post copy.
				entry.Title = post.Title
				entry.ReactPost, entry.Liked, entry.Boosted = post.ReactPost, post.Liked, post.Boosted
				entry.Attachments, entry.Sensitive, entry.Summary = post.Attachments, post.Sensitive, post.Summary
			} else if entry.ReplyPost != "" && root.Kind == model.FollowKindFediverse && !root.IsPrivate() && publicReactionAnswer(comment) &&
				!unavailable[*comment.RemoteID] && !unavailable[remoteObjectKey(comment.RemoteAuthorURL, "post:"+*comment.RemoteID)] {
				entry.ReactPost, entry.ReactComment = entry.ReplyPost, comment.ID
			}
			if actor := actors[comment.RemoteAuthorURL]; actor != nil {
				entry.Handle = remoteHandle(actor)
				if entry.Avatar == "" {
					entry.Avatar = proxiedImageURL(actor.Icon)
				}
			}
		} else {
			entry.Member, entry.AvatarSeed = true, derefOrEmpty(comment.AccountID)
			// The reply route resolves its own root. Walking ancestors for
			// every row cost up to 64 additional queries per comment.
			if !comment.Private {
				entry.Link = "/replies/" + comment.ID
			}
			if comment.Account != nil {
				entry.AuthorURL, entry.Handle = profilePath(comment.Account), fediverseHandle(comment.Account)
			}
		}
		parent := objectByPost[*comment.RemotePostID]
		if comment.ReplyTo != nil {
			if key, ok := keyByComment[*comment.ReplyTo]; ok {
				parent = key
			}
		}
		nodes = append(nodes, discussionNode{key: commentKey(comment), parent: parent, entry: entry})
	}
	return chronologicalDiscussion(root.ObjectID, nodes), nil
}

func derefOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// A parent determines the reply link, not the display order. Start with
// the visible root so disconnected cycles never become visible entries.
func chronologicalDiscussion(rootKey string, nodes []discussionNode) []discussionEntry {
	parents := make(map[string]*discussionEntry, len(nodes))
	for i := range nodes {
		parents[nodes[i].key] = &nodes[i].entry
	}
	children := make(map[string][]int)
	for i, node := range nodes {
		parent := node.parent
		if parent == node.key || parents[parent] == nil {
			parent = rootKey
		}
		children[parent] = append(children[parent], i)
	}
	var entries []discussionEntry
	seen := map[string]bool{rootKey: true}
	queue := []string{rootKey}
	for len(queue) > 0 {
		key := queue[0]
		queue = queue[1:]
		for _, i := range children[key] {
			node := nodes[i]
			if seen[node.key] {
				continue
			}
			seen[node.key] = true
			if key != rootKey {
				parent := parents[key]
				node.entry.ParentName, node.entry.ParentAnchor = parent.AuthorName, parent.Anchor
				node.entry.HTML = (inlineReply{url: "#" + parent.Anchor, name: parent.AuthorName, handle: parent.Handle}).render(node.entry.HTML, nil, nil, "")
			}
			entries = append(entries, node.entry)
			queue = append(queue, node.key)
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].PublishedAt.Equal(entries[j].PublishedAt) {
			return entries[i].Anchor < entries[j].Anchor
		}
		return entries[i].PublishedAt.Before(entries[j].PublishedAt)
	})
	return entries
}

// A discussion can switch between inbox comments and fetched posts more
// than once. Follow both kinds of edge, within this discussion only.
// A retained copy of the same author and object carries its own local replies. UNION
// also cuts cycles in remote data. A missing parent is not evidence of spam.
func discussionBranch(seed string) string {
	return `WITH RECURSIVE branch(id,post,ref,author,discussion) AS (
 SELECT c.id,false,c.remote_id,c.remote_author_url,coalesce(discussion_post.thread_root_id,discussion_post.id) FROM comments c JOIN remote_posts discussion_post ON discussion_post.id=c.remote_post_id WHERE ` + seed + `
 UNION SELECT child.*,b.discussion FROM branch b CROSS JOIN LATERAL (
 SELECT c.id,false,c.remote_id,c.remote_author_url FROM comments c WHERE
 ((NOT b.post AND c.reply_to=b.id) OR (b.post AND c.remote_post_id=b.id AND c.reply_to IS NULL))
 AND NOT (c.is_spam OR c.private OR c.held_while_closed)
 UNION ALL SELECT p.id,true,p.object_id,p.author_id FROM remote_posts p WHERE p.thread_root_id=b.discussion
 AND (p.in_reply_to=b.ref OR (NOT b.post AND p.object_id=b.ref AND p.author_id=b.author AND p.kind='fediverse')) AND p.visibility IN ('public','unlisted')
 ) child) `
}

func hiddenDiscussionPosts(root string) string {
	return discussionBranch("(c.is_spam OR c.held_while_closed) AND coalesce(discussion_post.thread_root_id,discussion_post.id)="+root) + "SELECT id FROM branch WHERE post"
}

// Profiles and individual objects must both follow mixed comment/post branches.
func hiddenPostBranch(id string) string {
	return "EXISTS(SELECT 1 FROM remote_posts target WHERE target.id=" + id + " AND target.thread_root_id IS NOT NULL AND target.id IN (" + hiddenDiscussionPosts("target.thread_root_id") + "))"
}

func postBranchVisible(db *gorm.DB, id string) (bool, error) {
	var hidden bool
	err := db.Raw("SELECT "+hiddenPostBranch("?"), id).Row().Scan(&hidden)
	return !hidden, err
}

// Inbox-only answers have a moderated comment but no crawler post. Never
// substitute the parent post's object or a URI supplied by the browser.
func publicReactionAnswer(c *model.Comment) bool {
	return c.Source == "activitypub" && c.RemotePostID != nil && c.AccountID == nil &&
		c.RemoteID != nil && !c.Private && !c.IsSpam && !c.HeldWhileClosed &&
		validateFetchURL(*c.RemoteID) == nil && validateFetchURL(c.RemoteAuthorURL) == nil &&
		sameHost(*c.RemoteID, c.RemoteAuthorURL)
}

// Resolve the comment twice: before discovery and under the object lock when
// committing the reaction. Only a reaction needs a post ID. Never copy the
// moderated text or create a subscription origin for an inbox answer.
func answerReactionTarget(db *gorm.DB, account *model.Account, parent *model.RemotePost, id string, commit bool) (*model.RemotePost, error) {
	missing := newHTTPError(http.StatusNotFound)
	if _, err := uuid.Parse(id); err != nil || parent.Kind != model.FollowKindFediverse || parent.IsPrivate() || parent.DeletedAt != nil {
		return nil, missing
	}
	var answer model.Comment
	err := db.Take(&answer, "id=? AND remote_post_id=?", id, parent.ID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	if !publicReactionAnswer(&answer) || slices.Contains(account.BlockedActors, answer.RemoteAuthorURL) {
		return nil, missing
	}
	root := parent.ID
	if parent.ThreadRootID != nil {
		root = *parent.ThreadRootID
	}
	target := model.RemotePost{Kind: model.FollowKindFediverse, ObjectID: *answer.RemoteID, AuthorID: answer.RemoteAuthorURL,
		AuthorName: answer.Nickname, URL: answer.RemoteURL, ThreadRootID: &root, PublishedAt: answer.CreatedAt}
	if commit {
		if blocked, err := remoteCommentBlocked(db, target.AuthorID, target.ObjectID); err != nil {
			return nil, err
		} else if blocked {
			return nil, missing
		}
		locked, err := lockReplyPost(db, account, parent.ID, false)
		if err != nil {
			return nil, err
		}
		if locked.IsPrivate() || derefOrEmpty(locked.ThreadRootID) != derefOrEmpty(parent.ThreadRootID) {
			return nil, missing
		}
		if err := db.Clauses(clause.Locking{Strength: "SHARE"}).Take(&answer, "remote_id=? AND remote_author_url=? AND remote_post_id=?", target.ObjectID, target.AuthorID, parent.ID).Error; err != nil {
			return nil, err
		}
		if !publicReactionAnswer(&answer) {
			return nil, missing
		}
	}
	if visible, err := visibleCommentAncestors(db, &answer); err != nil {
		return nil, err
	} else if !visible {
		return nil, missing
	}
	if revoked, err := postCopyRevoked(db, &target); err != nil {
		return nil, err
	} else if revoked {
		return nil, missing
	}
	if commit {
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&target).Error; err != nil {
			return nil, err
		}
	}
	var copy model.RemotePost
	err = db.Take(&copy, "object_id=?", target.ObjectID).Error
	if !commit && errors.Is(err, gorm.ErrRecordNotFound) {
		return &target, nil
	}
	if err != nil {
		return nil, err
	}
	if copy.Kind != model.FollowKindFediverse || copy.AuthorID != target.AuthorID || copy.DeletedAt != nil || copy.IsPrivate() || derefOrEmpty(copy.ThreadRootID) != root {
		return nil, missing
	}
	return &copy, nil
}

// An inbox reaction only needs an object identity. A fetched body, a grant
// or an independent origin turns it into a regular post that must survive.
func lockAnswerIdentity(tx *gorm.DB, actor, object string) (*model.RemotePost, error) {
	var post model.RemotePost
	err := tx.Clauses(lockForUpdate).Where(`author_id=? AND object_id=? AND kind='fediverse'
		AND thread_root_id IS NOT NULL AND deleted_at IS NULL AND visibility IN ('public','unlisted')
		AND content='' AND title='' AND attachments='' AND poll='' AND summary=''
		AND NOT EXISTS (SELECT 1 FROM remote_post_origins WHERE post_id=remote_posts.id)
		AND NOT EXISTS (SELECT 1 FROM remote_post_recipients WHERE post_id=remote_posts.id)
		AND NOT EXISTS (SELECT 1 FROM comments WHERE remote_post_id=remote_posts.id)`, actor, object).Take(&post).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &post, err
}
