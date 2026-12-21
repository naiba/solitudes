package router

import (
	"context"
	"errors"
	"log"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

// A followed fediverse post only brings the replies addressed to this site.
// Its discussion lives on other servers; ActivityPub publishes it in the
// post's "replies" collection, and Mastodon reads that collection when a
// thread is viewed (FetchAllRepliesWorker). The site does the same, within
// bounds like Mastodon's, when a member opens the post.
const (
	threadFetchCooldown  = 15 * time.Minute
	threadFetchTimeout   = 3 * time.Minute
	maxThreadReplies     = 200
	maxThreadPages       = 30
	maxThreadDepth       = 6
	maxThreadRechecks    = 50
	threadFetchBatchSize = 5
)

// threadFetchWake starts the fetcher at once when a member opens a post.
var threadFetchWake = make(chan struct{}, 1)

// requestThreadFetch asks for a post's discussion to be read, at most once
// per cooldown. It reports whether a fetch is waiting.
func requestThreadFetch(db *gorm.DB, post *model.RemotePost) bool {
	if post.ThreadFetchPending {
		return true
	}
	// A private post's replies are not public: reading them would need the
	// member's own signature, and they reach the member by delivery anyway.
	if post.Kind != model.FollowKindFediverse || post.DeletedAt != nil || post.ThreadRootID != nil || post.IsPrivate() || !egress.Configured() ||
		(post.ThreadFetchedAt != nil && time.Since(*post.ThreadFetchedAt) < threadFetchCooldown) {
		return false
	}
	if err := db.Model(&model.RemotePost{}).Where("id = ?", post.ID).Update("thread_fetch_pending", true).Error; err != nil {
		log.Printf("discussion fetch request: %v", err)
		return false
	}
	post.ThreadFetchPending = true
	select {
	case threadFetchWake <- struct{}{}:
	default:
	}
	return true
}

func fetchPendingThreads() {
	db := solitudes.System.DB
	// Each discussion is read once per pass, as in the other queues. One
	// whose result could not be written (a lock timeout) was still waiting
	// and was fetched from its server again at once, over and over.
	var handled []string
	// Each server's share of the pass (see queuePass).
	pass := newQueuePass()
	for !draining.Load() {
		var due []model.RemotePost
		// A discussion this site could not fetch (see below) waits
		// localFailureRetryDelay from its last try (updated_at).
		query := db.Where("thread_fetch_pending AND (thread_fetch_local_failure_since IS NULL OR updated_at <= ?)", time.Now().Add(-localFailureRetryDelay))
		if len(handled) > 0 {
			query = query.Where("id NOT IN ?", handled)
		}
		query = leaveOutTiredSites(query, pass, "object_id")
		if err := query.Order("updated_at").Limit(threadFetchBatchSize).Find(&due).Error; err != nil {
			log.Printf("discussion fetch: %v", err)
			return
		}
		if len(due) == 0 {
			return
		}
		// Discussions on several servers are read at once, each server's
		// one after the other: one at a time, a member opening a post
		// waited behind every discussion opened before, each up to
		// threadFetchTimeout.
		var byServer queueGroups[*model.RemotePost]
		full := false
		for i := range due {
			if len(handled) >= maxQueueRowsPerPass {
				full = true
				break
			}
			handled = append(handled, due[i].ID)
			byServer.add(queueHost(due[i].ObjectID), &due[i])
		}
		skipped := byServer.run(threadFetchConcurrency, pass, func(root *model.RemotePost) {
			ctx, cancel := context.WithTimeout(context.Background(), threadFetchTimeout)
			err := fetchThread(ctx, root)
			if err != nil {
				log.Printf("discussion of %s: %v", root.ObjectID, err)
			}
			cancel()
			// See outgoing_failures.go: fetched on this site's failure, the
			// request stays, tried again later until the grace has passed.
			// Answered, the discussion was not read again until a member
			// opened the post after the cooldown.
			if putOff, since := takeLocalFailure(err, root.ThreadFetchLocalFailureSince, time.Now()); putOff {
				if err := db.Model(&model.RemotePost{}).Where("id = ?", root.ID).Update("thread_fetch_local_failure_since", since).Error; err != nil {
					log.Printf("discussion of %s: %v", root.ObjectID, err)
				}
				return
			}
			// Done or failed, the request is answered: a failing server is
			// tried again when a member opens the post after the cooldown.
			if err := db.Model(&model.RemotePost{}).Where("id = ?", root.ID).
				Updates(map[string]any{"thread_fetch_pending": false, "thread_fetched_at": time.Now(), "thread_fetch_local_failure_since": nil}).Error; err != nil {
				log.Printf("discussion of %s stays queued: %v", root.ObjectID, err)
			}
		})
		for _, root := range skipped {
			handled = withoutSkipped(handled, []string{root.ID})
		}
		if full {
			return
		}
	}
}

// threadCrawl reads a post's replies collections breadth first.
type threadCrawl struct {
	ctx       context.Context
	root      *model.RemotePost
	seen      map[string]bool
	embedded  map[string]bool
	withdrawn map[string]string // ID to author; empty author for an authoritative 404/410
	pages     int
	// fetched counts replies listed only by id and fetched one by one.
	fetched  int
	stored   int
	failure  sync.Once
	localErr error
}

// Concurrent subrequests must not let a local failure mark the crawl complete.
func (c *threadCrawl) failed(err error) bool {
	if err == nil {
		return false
	}
	if egress.IsLocal(err) {
		c.failure.Do(func() { c.localErr = err })
	}
	return true
}
func (c *threadCrawl) dbFailed(err error) bool { return c.failed(outgoingDatabaseFailure(err)) }

type threadNode struct {
	object activitypub.Object
	depth  int
}

// fetchThread reads the post again (applying an edit or a deletion) and
// stores the replies of its discussion.
func fetchThread(ctx context.Context, root *model.RemotePost) error {
	db := solitudes.System.DB
	if root.IsPrivate() {
		return nil
	}
	started := time.Now().UTC()
	document, status, err := signedFetch(ctx, root.ObjectID)
	// Saving what was read is this site's work (outgoingDatabaseFailure):
	// a write that failed came back bare, was taken for the other server's
	// failure, and the request was answered with the edit or deletion lost.
	if status == http.StatusNotFound || status == http.StatusGone {
		return outgoingDatabaseFailure(withdrawRemoteObject(root.ObjectID, &model.RemoteActor{ID: root.AuthorID}))
	}
	if err != nil {
		return err
	}
	if document.String("id") != root.ObjectID {
		return errors.New("the post's server answered with another object")
	}
	if activitypub.ID(document["attributedTo"]) != root.AuthorID || (!document.IsPublic() && !makesPrivate(document)) {
		return nil
	}
	author, err := remoteActor(ctx, root.AuthorID, false)
	if err != nil {
		return err
	}
	// A restriction withdraws both public copies. A partial or
	// unrecognized document alone is never proof of deletion.
	if makesPrivate(document) {
		return outgoingDatabaseFailure(withdrawRemoteObject(root.ObjectID, author))
	}
	// The optional collections have their own budget and clocks. A failed
	// collection read cannot withdraw the post or fail the discussion crawl.
	body := maps.Clone(document)
	for _, key := range []string{"likes", "shares", "replies", "quotes"} {
		delete(body, key)
	}
	if live, err := refreshDiscussionPost(db, root, author, body, ""); err != nil || !live {
		return outgoingDatabaseFailure(err)
	}
	if root.Visibility == model.AudiencePublic {
		countsCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		read := newCollectionReader(countsCtx, root.ObjectID, 4)
		snapshot := maps.Clone(document)
		read.totals(snapshot)
		cancel()
		// The root replies collection may also be the first discussion
		// page. Reuse the verified response without changing child budgets.
		if replies := snapshot.Embedded("replies"); publicCollection(root.ObjectID, replies) {
			document["replies"] = map[string]any(replies)
		}
		if err := storeObservedCounts(db, root, snapshot, started); err != nil {
			return outgoingDatabaseFailure(err)
		}
	}
	crawl := &threadCrawl{ctx: ctx, root: root, seen: map[string]bool{root.ObjectID: true}}
	queue := []threadNode{{object: document}}
	for len(queue) > 0 && crawl.stored < maxThreadReplies && ctx.Err() == nil {
		node := queue[0]
		queue = queue[1:]
		if node.depth >= maxThreadDepth {
			continue
		}
		for _, reply := range crawl.replies(node.object) {
			if crawl.store(reply, node.object.String("id")) {
				queue = append(queue, threadNode{object: reply, depth: node.depth + 1})
			}
			if crawl.stored >= maxThreadReplies {
				break
			}
		}
	}
	crawl.recheckMissing()
	if crawl.localErr != nil {
		return crawl.localErr
	}
	return ctx.Err()
}

// replies lists the reply objects of an object's replies collection, in
// every shape servers send: embedded or by id, with items on the collection
// or on pages linked by first and next.
func (c *threadCrawl) replies(object activitypub.Object) []activitypub.Object {
	var found []activitypub.Object
	source := object.String("id")
	// A reply embedded in a page may come without its own collection; its
	// server's copy has it.
	// An object already fetched by ID may simply be a leaf.
	if c.embedded[source] && object["replies"] == nil && c.fetched < maxThreadReplies && c.allowed(source) {
		c.fetched++
		fetched, status, err := signedFetch(c.ctx, source)
		if c.recordWithdrawal(source, status, fetched) {
			return nil
		}
		if c.failed(err) || fetched.String("id") != source {
			return nil
		}
		// The detail fetched for children can also supersede the embedded
		// snapshot. Use the same revision and withdrawal rules as inbox edits.
		authorID := activitypub.ID(object["attributedTo"])
		if activitypub.ID(fetched["attributedTo"]) != authorID || activitypub.ID(fetched["inReplyTo"]) != activitypub.ID(object["inReplyTo"]) || !fetched.IsPublic() || !followedObjectTypes[fetched.Type()] {
			return nil
		}
		author, err := remoteActor(c.ctx, authorID, false)
		if c.failed(err) || c.dbFailed(applyRemotePostEdit(fetched, author)) {
			return nil
		}
		object = fetched
	}
	collection, source := c.document(object["replies"], source)
	if collection == nil {
		return nil
	}
	found = append(found, c.items(collection, source)...)
	// Some servers embed page one directly and expose only next.
	first := collection["first"]
	if first == nil {
		first = collection["next"]
	}
	if id := activitypub.ID(first); id != "" {
		if c.seen["page "+id] {
			return found
		}
		c.seen["page "+id] = true
	}
	page, pageSource := c.document(first, source)
	for page != nil && c.stored+len(found) < maxThreadReplies {
		found = append(found, c.items(page, pageSource)...)
		next := activitypub.ID(page["next"])
		if next == "" || c.seen["page "+next] {
			break
		}
		c.seen["page "+next] = true
		page, pageSource = c.document(page["next"], pageSource)
	}
	return found
}

// document resolves a property that is a collection or page, embedded or by
// id. An embedded document is trusted when it comes from the server that
// sent it; source is the address it came from.
func (c *threadCrawl) document(value any, source string) (activitypub.Object, string) {
	if embedded, ok := value.(map[string]any); ok {
		object := activitypub.Object(embedded)
		id := object.String("id")
		if id == "" || sameHost(id, source) {
			if id == "" {
				id = source
			}
			return object, id
		}
		value = id
	}
	id, _ := value.(string)
	if id == "" || c.pages >= maxThreadPages || !c.allowed(id) {
		return nil, ""
	}
	c.pages++
	fetched, _, err := signedFetch(c.ctx, id)
	if c.failed(err) || !sameHost(fetched.String("id"), id) {
		return nil, ""
	}
	return fetched, id
}

// items reads the replies listed on a collection or page. An embedded reply
// counts when its server sent it; any other is fetched from its own server.
func (c *threadCrawl) items(page activitypub.Object, source string) []activitypub.Object {
	var list []any
	for _, field := range []string{"orderedItems", "items"} {
		switch typed := page[field].(type) {
		case []any:
			list = append(list, typed...)
		case nil:
		default:
			list = append(list, typed)
		}
	}
	// Each listed reply is a slot, in order: an embedded one is filled at
	// once, the others are fetched below.
	type listedReply struct {
		object activitypub.Object
		fetch  string
		status int
	}
	var listed []listedReply
	for _, item := range list {
		// Never spend block-list lookups or mark ids seen past the budget.
		if c.fetched >= maxThreadReplies || c.stored+len(listed) >= maxThreadReplies {
			break
		}
		id := activitypub.ID(item)
		if id == "" || c.seen[id] || !c.allowed(id) {
			continue
		}
		c.seen[id] = true
		if embedded, ok := item.(map[string]any); ok && sameHost(id, source) && activitypub.Object(embedded).Type() != "" {
			if c.embedded == nil {
				c.embedded = make(map[string]bool)
			}
			c.embedded[id] = true
			listed = append(listed, listedReply{object: activitypub.Object(embedded)})
			continue
		}
		c.fetched++
		listed = append(listed, listedReply{fetch: id})
	}
	// The replies are fetched several at once: one after the other, a
	// discussion of 70 replies on servers answering in 60 ms took four
	// seconds while a member waited for it. They are kept in the order
	// listed.
	slots := make(chan struct{}, threadReplyFetchConcurrency)
	var fetching sync.WaitGroup
	for i := range listed {
		if listed[i].fetch == "" {
			continue
		}
		slots <- struct{}{}
		fetching.Add(1)
		go func() {
			defer func() {
				<-slots
				fetching.Done()
			}()
			defer func() {
				if value := recover(); value != nil {
					// A partial crawl must remain pending under the local failure rules.
					c.failed(&egress.LocalError{Err: errors.New("reply fetch interrupted")})
					log.Printf("discussion reply interrupted (%T)", value)
				}
			}()
			fetched, status, err := signedFetch(c.ctx, listed[i].fetch)
			listed[i].status = status
			if !c.failed(err) && fetched.String("id") == listed[i].fetch {
				listed[i].object = fetched
			}
		}()
	}
	fetching.Wait()
	var found []activitypub.Object
	for _, reply := range listed {
		// Seen means listed, not still public. Save the result for recheckMissing
		// so a stale collection cannot keep a deleted reply visible.
		id := reply.fetch
		if id == "" {
			id = reply.object.String("id")
		}
		if !c.recordWithdrawal(id, reply.status, reply.object) && reply.object != nil {
			found = append(found, reply.object)
		}
	}
	return found
}

// Embedded replies may be fetched again for their children. That response
// is also authoritative, even though their id is already marked seen.
func (c *threadCrawl) recordWithdrawal(id string, status int, object activitypub.Object) bool {
	author := ""
	if status != http.StatusNotFound && status != http.StatusGone {
		author = activitypub.ID(object["attributedTo"])
		if author == "" || object.String("id") != id || !makesPrivate(object) {
			return false
		}
	}
	if c.withdrawn == nil {
		c.withdrawn = map[string]string{}
	}
	c.withdrawn[id] = author
	return true
}

// allowed skips this site's own objects (member replies are comments here)
// and blocked servers. A reply whose server cannot be looked up is left
// out of this pass; the next one fetches it.
func (c *threadCrawl) allowed(id string) bool {
	if validateFetchURL(id) != nil || strings.HasPrefix(id, publicBaseURL()+"/") {
		return false
	}
	blocked, err := lookupBlockedURL(id)
	return !c.dbFailed(err) && !blocked
}

// An inbox answer often names a local member's Note, even when the
// collection lists every reply under the remote root. Validate the saved
// parent and discussion instead of trusting the collection or duplicating it.
func (c *threadCrawl) conversationAnswer(cm *model.Comment, parent string) bool {
	if cm.RemotePostID == nil || cm.IsSpam || cm.Private || cm.HeldWhileClosed {
		return false
	}
	db := solitudes.System.DB
	var post model.RemotePost
	err := db.Select("object_id").Where("id=? AND (id=? OR thread_root_id=?) AND deleted_at IS NULL AND visibility IN ('public','unlisted')", *cm.RemotePostID, c.root.ID, c.root.ID).Take(&post).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || c.dbFailed(err) {
		return false
	}
	if cm.ReplyTo == nil {
		return parent == post.ObjectID
	}
	visible, err := visibleCommentAncestors(db, cm)
	if c.dbFailed(err) || !visible {
		return false
	}
	saved, err := parentComment(db, *cm.ReplyTo)
	if c.dbFailed(err) || saved == nil || saved.RemotePostID == nil || *saved.RemotePostID != *cm.RemotePostID {
		return false
	}
	if saved.RemoteID != nil {
		return *saved.RemoteID == parent
	}
	// Resolve the same historical generations and reply page aliases as
	// inbox delivery, then require the exact stored parent.
	_, resolved, err := localObjectFor(parent)
	return !c.dbFailed(err) && saved.AccountID != nil && resolved != nil && resolved.ID == saved.ID
}

// store keeps one reply of the discussion. A reply already kept as a
// comment (it answered a member) stays a comment.
func (c *threadCrawl) store(object activitypub.Object, parent string) bool {
	db := solitudes.System.DB
	id := object.String("id")
	actualParent := activitypub.ID(object["inReplyTo"])
	authorID := activitypub.ID(object["attributedTo"])
	if parent == "" || actualParent == "" || !object.IsPublic() {
		return false
	}
	var cm model.Comment
	lookup := db.Take(&cm, "remote_id=?", id).Error
	if errors.Is(lookup, gorm.ErrRecordNotFound) {
		if actualParent != parent {
			return false
		}
	} else if c.dbFailed(lookup) || cm.RemoteAuthorURL != authorID || !c.conversationAnswer(&cm, actualParent) {
		return false
	}
	if authorID == "" || !sameHost(authorID, id) {
		return false
	}
	if blocked, err := lookupBlockedActor(authorID); c.dbFailed(err) || blocked {
		return false
	}
	author, err := remoteActor(c.ctx, authorID, false)
	if c.failed(err) {
		return false
	}
	if lookup == nil {
		// Keep the inbox copy authoritative and traverse its children only
		// if applying the edit left a visible comment in this discussion.
		if blocked, err := remoteCreateConflict(db, authorID, id, false); c.dbFailed(err) || blocked {
			return false
		}
		if c.dbFailed(applyRemotePostEdit(object, author)) {
			return false
		}
		var current model.Comment
		err := db.Take(&current, "id=?", cm.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || c.dbFailed(err) || !c.conversationAnswer(&current, actualParent) {
			return false
		}
		c.stored++
		return true
	}
	var existing model.RemotePost
	err = db.Take(&existing, "object_id = ?", id).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		post, ok := remotePostFromObject(object, author)
		if !ok || post.IsPrivate() {
			return false
		}
		post.ThreadRootID = &c.root.ID
		if saved, err := saveOriginPost(post, object, author); c.dbFailed(err) || saved == "" {
			if err != nil {
				log.Printf("discussion reply %s: %v", id, err)
			}
			return false
		}
	case c.dbFailed(err):
		return false
	// A private message or followers-only post stored here is left as it
	// was delivered: rewritten from a public discussion that listed its
	// id, its text changed and it joined a discussion other members read.
	case existing.AuthorID != authorID || existing.ThreadRootID != nil && *existing.ThreadRootID != c.root.ID || existing.ID == c.root.ID || existing.DeletedAt != nil || existing.IsPrivate():
		return false
	default:
		if live, err := refreshDiscussionPost(db, &existing, author, object, c.root.ID); c.dbFailed(err) || !live {
			return false
		}
	}
	c.stored++
	return true
}

// recheckMissing rotates both public copies through one fetch budget. A
// missing collection entry alone proves nothing. Only an authoritative
// 404/410 or a matching author's restriction withdraws the object.
func (c *threadCrawl) recheckMissing() {
	db := solitudes.System.DB
	type candidate struct {
		ID, ObjectID, AuthorID, InReplyTo string
		Comment                           bool
		CheckedAt, UpdatedAt              time.Time
	}
	// Keep a stable cursor across the two tables. An ineligible row must
	// not consume a fetch slot or strand all the rows behind the first page.
	const history = `SELECT *,coalesce(thread_fetched_at,'epoch') AS checked_at FROM (SELECT id,object_id,author_id,in_reply_to, false AS comment,thread_fetched_at,updated_at FROM remote_posts p
 WHERE thread_root_id=? AND deleted_at IS NULL AND visibility IN ('public','unlisted')
 AND NOT EXISTS (SELECT 1 FROM comments c WHERE c.remote_id=p.object_id AND c.private)
 UNION ALL
 SELECT c.id,c.remote_id,c.remote_author_url,'',true,c.thread_fetched_at,c.created_at FROM comments c
 JOIN remote_posts parent ON parent.id=c.remote_post_id
 WHERE (parent.id=? OR parent.thread_root_id=?) AND parent.visibility IN ('public','unlisted')
 AND NOT c.private AND c.remote_id IS NOT NULL AND c.remote_id<>''
 AND NOT EXISTS (SELECT 1 FROM remote_posts p WHERE p.object_id=c.remote_id AND
 (p.visibility IN ('direct','followers') OR p.thread_root_id=? AND p.deleted_at IS NULL))) history WHERE `
	read := func(condition string, args ...any) []candidate {
		var rows []candidate
		params := []any{c.root.ID, c.root.ID, c.root.ID, c.root.ID}
		if c.dbFailed(db.Raw(history+condition, append(params, args...)...).Scan(&rows).Error) {
			return nil
		}
		return rows
	}
	// Confirmed withdrawals do not compete with ordinary rechecks for slots.
	var withdrawn []string
	for id := range c.withdrawn {
		withdrawn = append(withdrawn, id)
	}
	for ids := range slices.Chunk(withdrawn, maxThreadRechecks) {
		for _, reply := range read("object_id = ANY(?::text[])", pq.Array(ids)) {
			author := c.withdrawn[reply.ObjectID]
			if sameHost(reply.AuthorID, reply.ObjectID) && (author == "" || author == reply.AuthorID) {
				if c.dbFailed(withdrawRemoteObject(reply.ObjectID, &model.RemoteActor{ID: reply.AuthorID})) {
					return
				}
			}
		}
	}
	excluded := append([]string{}, withdrawn...)
	for id, seen := range c.seen {
		if seen {
			excluded = append(excluded, id)
		}
	}
	var posts, comments []string
	// A slow later origin must not undo completed checks in this pass.
	defer func() {
		now := time.Now()
		if len(posts) > 0 {
			c.dbFailed(db.Model(&model.RemotePost{}).Where("id IN ?", posts).UpdateColumn("thread_fetched_at", now).Error)
		}
		if len(comments) > 0 {
			c.dbFailed(db.Model(&model.Comment{}).Where("id IN ?", comments).UpdateColumn("thread_fetched_at", now).Error)
		}
	}()
	checked := 0
	var cursor *candidate
	for checked < maxThreadRechecks && c.ctx.Err() == nil && c.localErr == nil {
		clause := "object_id <> ALL(?::text[])"
		args := []any{pq.Array(excluded)}
		if cursor != nil {
			clause += " AND (coalesce(thread_fetched_at,'epoch'),updated_at,id,comment) > (?,?,?,?)"
			args = append(args, cursor.CheckedAt, cursor.UpdatedAt, cursor.ID, cursor.Comment)
		}
		limit := maxThreadRechecks - checked
		stored := read(clause+" ORDER BY checked_at,updated_at,id,comment LIMIT ?", append(args, limit)...)
		for _, reply := range stored {
			id := reply.ObjectID
			if c.ctx.Err() != nil || c.localErr != nil {
				return
			}
			if !sameHost(reply.AuthorID, id) || !c.allowed(id) {
				continue
			}
			checked++
			// Saving an edit can move the same object past the cursor.
			excluded = append(excluded, id)
			obj, status, err := signedFetch(c.ctx, id)
			c.failed(err)
			if err != nil && c.ctx.Err() != nil {
				return
			}
			// A successful authoritative recheck is an edit too. Never move a
			// post to a different parent on the strength of that fetch.
			parent := activitypub.ID(obj["inReplyTo"])
			if err == nil && obj.String("id") == id && activitypub.ID(obj["attributedTo"]) == reply.AuthorID && obj.IsPublic() && (reply.Comment || parent == reply.InReplyTo) {
				c.store(obj, parent)
			}
			if c.localErr != nil {
				return
			}
			gone := status == http.StatusNotFound || status == http.StatusGone || err == nil && obj.String("id") == id && activitypub.ID(obj["attributedTo"]) == reply.AuthorID && makesPrivate(obj)
			if gone {
				// A revocation prevents replay. It does not prove that deletion
				// committed, so retry the idempotent cleanup after local failures.
				if err := withdrawRemoteObject(id, &model.RemoteActor{ID: reply.AuthorID}); c.dbFailed(err) {
					log.Printf("withdraw discussion reply: %v", err)
				}
				continue
			}
			// Rotate inconclusive answers so one unavailable origin cannot
			// monopolize the next pass. Failed deletions retain their place.
			if reply.Comment {
				comments = append(comments, reply.ID)
			} else {
				posts = append(posts, reply.ID)
			}
		}

		if len(stored) < limit {
			break
		}
		cursor = &stored[len(stored)-1]
	}
}

// sameHost reports whether two addresses are on the same server.
func sameHost(a, b string) bool {
	first, err := url.Parse(a)
	if err != nil || first.Host == "" {
		return false
	}
	second, err := url.Parse(b)
	// A cleartext endpoint cannot speak for an HTTPS actor, even on the same host.
	if err != nil || first.Scheme != second.Scheme || first.User != nil || second.User != nil {
		return false
	}
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return strings.EqualFold(first.Hostname(), second.Hostname()) && port(first) == port(second)
}

// Refresh through the inbox edit path, including its locked revision check.
// Matching an existing revision still proves membership and says nothing
// about changes to its children.
func refreshDiscussionPost(db *gorm.DB, stored *model.RemotePost, author *model.RemoteActor, object activitypub.Object, rootID string) (bool, error) {
	if stored.IsPrivate() || stored.Kind != model.FollowKindFediverse || !object.IsPublic() {
		return false, nil
	}
	if _, typed := object["type"]; typed && !followedObjectTypes[object.Type()] {
		return false, nil
	}
	if err := applyRemotePostEdit(object, author); err != nil {
		return false, err
	}
	public := func() *gorm.DB {
		return db.Model(&model.RemotePost{}).Where("id=? AND author_id=? AND deleted_at IS NULL AND visibility IN ?", stored.ID, author.ID, []string{model.AudiencePublic, model.AudienceUnlisted})
	}
	q := public()
	if rootID != "" {
		parent := activitypub.ID(object["inReplyTo"])
		if stored.ThreadRootID == nil {
			// Never steal another discussion or reparent a newer revision.
			if err := public().Where("thread_root_id IS NULL AND in_reply_to=? AND NOT EXISTS (SELECT 1 FROM remote_posts child WHERE child.thread_root_id=remote_posts.id)", parent).UpdateColumn("thread_root_id", rootID).Error; err != nil {
				return false, err
			}
		}
		q = q.Where("thread_root_id=? AND in_reply_to=?", rootID, parent)
	}
	var n int64
	err := q.Count(&n).Error
	return n > 0, err
}
