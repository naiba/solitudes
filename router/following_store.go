package router

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mmcdole/gofeed"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/akismet"
	"github.com/naiba/solitudes/pkg/usercontent"
	"github.com/naiba/solitudes/pkg/webmention"
)

// followedObjectTypes are the fediverse post types kept for the reading page.
var followedObjectTypes = map[string]bool{"Note": true, "Article": true, "Page": true, "Question": true}

// Bounds of what one remote post keeps.
const (
	maxRemotePostHTML     = 200 << 10
	maxRemoteAttachments  = 4
	maxFeedItemsPerFetch  = 50
	remoteSummaryMaxRunes = 500
	// Bound the original link or GUID before deriving a fixed-size storage key.
	maxFeedEntryIDBytes = 2048
)

type remoteAttachment = model.RemoteAttachment

// keepImageAddress keeps image addresses as written when a post is stored;
// they go through the image proxy when the post is shown.
func keepImageAddress(raw string) string { return raw }

// activeFollowerCondition keeps follows of accounts that can use them:
// authors in the fediverse, not disabled. An author whose fediverse account
// is paused keeps their list (it resumes with the account) but nothing is
// stored for it meanwhile.
const activeFollowerCondition = `EXISTS (SELECT 1 FROM accounts a WHERE a.id = f.account_id AND a.disabled_at IS NULL
	AND a.username IS NOT NULL AND a.username <> '' AND a.role IN ('admin', 'editor'))`

// Only an actor follow requests inbox posts. A feed may use the same URL. A lookup that failed is an
// error: taken for "nobody", the inbox answered 202 and the post was lost.
func followedBy(target string) (bool, error) {
	var count int64
	if err := solitudes.System.DB.Table("followed_sources AS f").
		Where("f.kind = ? AND f.target = ? AND f.state IN ?", model.FollowKindFediverse, target, []string{model.FollowStateActive, model.FollowStatePending, model.FollowStateFailing}).
		Where(activeFollowerCondition).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// remotePostFromObject reads a public or unlisted fediverse post. Posts for
// a narrower audience go through storePrivateNote, which records who may
// see them.
func remotePostFromObject(object activitypub.Object, author *model.RemoteActor) (*model.RemotePost, bool) {
	if !object.IsPublic() {
		return nil, false
	}
	return readRemotePost(object, author)
}

// readRemotePost reads a fediverse post whatever its audience; the caller
// decides who may see it.
func readRemotePost(object activitypub.Object, author *model.RemoteActor) (*model.RemotePost, bool) {
	id := object.String("id")
	// A post is named by its author's server only: a forged id could be
	// stored over somebody else's private post (see errForeignObject).
	if validateFetchURL(id) != nil || !followedObjectTypes[object.Type()] || !sameHost(id, author.ID) {
		return nil, false
	}
	content := object.String("content")
	content = cutUTF8(content, maxRemotePostHTML)
	post := &model.RemotePost{ObjectID: id, Kind: model.FollowKindFediverse, RemoteUpdatedAt: remoteRevision(object), AuthorID: author.ID, AuthorName: remoteDisplayName(author),
		AuthorHandle: remoteHandle(author), AuthorURL: author.URL, AuthorIcon: author.Icon,
		URL:       webURLOrEmpty(activitypub.ID(object["url"])),
		Summary:   activitypub.HTMLToText(object.String("summary"), remoteSummaryMaxRunes),
		Content:   usercontent.RemoteHTML(content, keepImageAddress),
		InReplyTo: activitypub.ID(object["inReplyTo"]), Visibility: audienceOf(object, author), PublishedAt: time.Now()}
	post.Emojis, post.AuthorEmojis = emojiTags(object), author.Emojis
	observeCounts(post, object, time.Now().UTC())
	post.Poll = encodePoll(object)
	post.QuotePolicy = remoteQuotePolicy(object, author)
	if !object.IsPublic() {
		post.AudienceUpdatedAt = post.RemoteUpdatedAt
		post.Addressees, post.BatchAddressees = remoteAddressees(object, author)
	}
	if post.URL == "" {
		post.URL = id
	}
	if object.Type() == "Article" || object.Type() == "Page" {
		post.Title = truncateRunes(strings.TrimSpace(object.String("name")), 300)
	}
	if sensitive, ok := object["sensitive"].(bool); ok {
		post.Sensitive = sensitive
	}
	if published, err := time.Parse(time.RFC3339, object.String("published")); err == nil && published.Before(post.PublishedAt) {
		post.PublishedAt = published
	}
	var attachments []remoteAttachment
	list, ok := object["attachment"].([]any)
	if !ok && object["attachment"] != nil {
		list = []any{object["attachment"]}
	}
	for _, item := range list {
		media, ok := item.(map[string]any)
		if !ok || len(attachments) >= maxRemoteAttachments {
			continue
		}
		entry := activitypub.Object(media)
		address := webURLOrEmpty(activitypub.ID(entry["url"]))
		kind := strings.ToLower(entry.String("mediaType"))
		if address == "" {
			continue
		}
		switch {
		case strings.HasPrefix(kind, "image/") || entry.Type() == "Image":
			attachments = append(attachments, remoteAttachment{URL: address, Name: truncateRunes(entry.String("name"), 500)})
		case strings.HasPrefix(kind, "video/") || strings.HasPrefix(kind, "audio/") || entry.Type() == "Video" || entry.Type() == "Audio":
			attachments = append(attachments, remoteAttachment{URL: address, Name: truncateRunes(entry.String("name"), 500), Video: true})
		}
	}
	post.Attachments = model.EncodeAttachments(attachments)
	return post, readablePost(post)
}

func readablePost(post *model.RemotePost) bool {
	return post.Poll != "" || post.Attachments != "" || post.Title != "" || strings.Contains(post.Content, "<img ") || strings.TrimSpace(usercontent.RemoteText(post.Content)) != ""
}

// maxRemoteAddressees bounds replies, never the comparison of two deliveries.
const maxRemoteAddressees = 20

// remoteAddressees lists the other accounts a private post was sent to:
// its audience without its author, collections (followers, the public)
// and the members of this site, who received it themselves.
func remoteAddressees(object activitypub.Object, author *model.RemoteActor) (string, string) {
	seen := map[string]bool{author.ID: true}
	var addressees []string
	for _, id := range append(activitypub.IDs(object["to"]), activitypub.IDs(object["cc"])...) {
		if seen[id] || id == activitypub.PublicAudience || id == "as:Public" || id == "Public" ||
			(author.Followers != "" && id == author.Followers) || strings.HasSuffix(id, "/followers") ||
			strings.HasPrefix(id, publicBaseURL()+"/") || validateFetchURL(id) != nil || strings.ContainsAny(id, " \t\n") {
			continue
		}
		seen[id] = true
		addressees = append(addressees, id)
	}
	cut := min(len(addressees), maxRemoteAddressees)
	return strings.Join(addressees[:cut], " "), strings.Join(addressees[cut:], " ")
}

// cutUTF8 shortens text to at most max bytes without splitting a
// character. Cut at the byte, a long Chinese post or feed entry ended in
// half a character, which PostgreSQL refuses to store: the whole feed
// failed to update.
func cutUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// A boost can precede the reply. Moderate the winning body before a
// redundant crawl copy disappears, then recheck it under the object lock.
func publicReplyBody(db *gorm.DB, note activitypub.Object, author string) (string, *time.Time, error) {
	var post model.RemotePost
	err := db.Take(&post, "object_id=? AND author_id=? AND kind='fediverse' AND visibility IN ('public','unlisted') AND deleted_at IS NULL", note.String("id"), author).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil, err
	}
	revision := remoteRevision(note)
	if err == nil && (revision == nil || staleRevision(post.RemoteUpdatedAt, revision)) {
		return activitypub.HTMLToText(post.Content, maxRemoteCommentRunes), post.RemoteUpdatedAt, nil
	}
	return activitypub.HTMLToText(note.String("content"), maxRemoteCommentRunes), revision, nil
}

func confirmReplyBody(tx *gorm.DB, note activitypub.Object, cm *model.Comment) error {
	// A conversation reply can replace a crawl copy. Wait for pending saves
	// before the subsequent DELETE takes its snapshot of the bookmarks.
	db := tx
	if cm.RemotePostID != nil {
		db = tx.Clauses(lockForUpdate)
	}
	content, revision, err := publicReplyBody(db, note, cm.RemoteAuthorURL)
	if err != nil {
		return err
	}
	if content != cm.Content || (revision == nil) != (cm.RemoteUpdatedAt == nil) || revision != nil && !revision.Equal(*cm.RemoteUpdatedAt) {
		return errChangedMeanwhile
	}
	if incoming := remoteRevision(note); revision != nil && incoming != nil && revision.Equal(*incoming) {
		_, _, _, err = editPublicCommentPost(tx, cm.RemoteAuthorURL, &publicPostEdit{object: note})
	}
	return err
}

// saveOriginPost stores a fediverse post once and returns its id; a post
// already stored keeps its row. Someone followed both by fediverse account
// and by feed (Mastodon and GoToSocial publish one) has each post once: a
// feed entry links to the post's web address, which the fediverse copy
// holds as its url. The fediverse copy wins, as it can be answered and
// liked; an entry of the author's own feed stored first becomes it,
// keeping its replies and origins.
func saveOriginPost(post *model.RemotePost, object activitypub.Object, author *model.RemoteActor) (string, error) {
	var id string
	err := untilUnchanged(func() error {
		copy := *post
		// An omitted body has no revision. A new illustrated post can also
		// explicitly clear a comment. Insert it inside the moderated edit so
		// a failed insert cannot leave the comment withdrawn on its own.
		if _, present := object["content"]; !present {
			copy.DisplayRevisions = map[string]*time.Time{"initial": post.RemoteUpdatedAt}
			copy.RemoteUpdatedAt = nil
		} else if post.RemoteUpdatedAt != nil {
			var cm model.Comment
			err := solitudes.System.DB.Take(&cm, "remote_id=? AND remote_author_url=?", post.ObjectID, author.ID).Error
			if err == nil && !staleRevision(cm.RemoteUpdatedAt, post.RemoteUpdatedAt) {
				edit := &publicPostEdit{object: object, origin: &copy}
				content := activitypub.HTMLToText(object.String("content"), maxRemoteCommentRunes)
				if content == "" {
					err = removeCommentUnderLock(cm, nil, edit, false)
				} else {
					err = editRemoteCopies(&cm, content, author, post.RemoteUpdatedAt, edit)
				}
				id = edit.postID
				return err
			} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		var err error
		id, err = saveRemotePost(&copy)
		return err
	})
	return id, err
}

func postCopyRevoked(tx *gorm.DB, post *model.RemotePost) (bool, error) {
	var revoked bool
	err := tx.Raw("SELECT EXISTS(SELECT 1 FROM remote_object_revocations WHERE key=?) OR EXISTS(SELECT 1 FROM remote_posts WHERE object_id=? AND deleted_at IS NOT NULL)", remoteObjectKey(post.AuthorID, "post:"+post.ObjectID), post.ObjectID).Row().Scan(&revoked)
	return revoked, err
}

func saveRemotePost(post *model.RemotePost) (string, error) {
	// The lock covers the absence of a row too: a Delete can otherwise
	// race a new insert and leave the old object visible again.
	var id string
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if post.Kind == model.FollowKindFediverse {
			blocked, err := remoteCreateBlocked(tx, post.AuthorID, post.ObjectID, post.IsPrivate())
			if err != nil || blocked {
				return err
			}
			if revoked, err := postCopyRevoked(tx, post); err != nil || revoked {
				return err
			}
			if !post.IsPrivate() {
				var cm model.Comment
				err := tx.Take(&cm, "remote_id=? AND remote_author_url=?", post.ObjectID, post.AuthorID).Error
				if err == nil {
					if post.RemoteUpdatedAt != nil && !staleRevision(cm.RemoteUpdatedAt, post.RemoteUpdatedAt) {
						return errChangedMeanwhile
					}
					if post.DisplayRevisions == nil {
						post.DisplayRevisions = map[string]*time.Time{"initial": post.RemoteUpdatedAt}
					}
					// Equal timestamps must not let a replay replace moderated text.
					if activitypub.HTMLToText(post.Content, maxRemoteCommentRunes) != cm.Content {
						post.Content = html.EscapeString(cm.Content)
					}
					post.RemoteUpdatedAt = cm.RemoteUpdatedAt
				} else if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			}
		}
		var err error
		id, err = storeRemotePost(tx, post, "")
		return err
	})
	return id, err
}

func feedDestinationDigest(destination string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("content-and-attachments\x00"+destination)))
}

func feedEntryID(source, identity string) string {
	return fmt.Sprintf("feed:%x", sha256.Sum256([]byte(source+"\x00"+identity)))
}

func saveFeedEntry(db *gorm.DB, post *model.RemotePost, feedURL, previousIdentity string, refreshOnly bool) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if previousIdentity != "" {
			// A publisher can add GUIDs to entries previously identified by a
			// fragment. Require identical content unless a redirected permalink
			// and its GUID still match the redacted copy in this subscription.
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,2))", post.ObjectID).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.RemotePost{}).Where(`kind='feed' AND feed_digest=? AND deleted_at IS NULL AND coalesce(url,'')=''
 AND ((feed_guid<>'' AND feed_guid=? AND (object_id=? OR object_id=feed_guid))
 OR (object_id=? AND coalesce(feed_guid,'')='' AND coalesce(title,'')=? AND coalesce(content,'')=? AND coalesce(nullif(attachments,'[]'),'')=?))
 AND NOT EXISTS(SELECT 1 FROM remote_posts WHERE object_id=?)`, post.FeedDigest, post.FeedGUID, previousIdentity, previousIdentity, post.Title, post.Content, post.Attachments, post.ObjectID).UpdateColumn("object_id", post.ObjectID).Error; err != nil {
				return err
			}
		}
		id, err := storeRemotePostIn(tx, post, feedURL, refreshOnly)
		if err != nil || id == "" {
			return err
		}
		// The matching ActivityPub delivery needs proof of ownership as soon as the entry is visible.
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.RemotePostOrigin{PostID: id, Source: feedURL, ReceivedAt: post.PublishedAt}).Error
	})
}

func storeRemotePost(db *gorm.DB, post *model.RemotePost, feedURL string) (string, error) {
	return storeRemotePostIn(db, post, feedURL, false)
}

func storeRemotePostIn(db *gorm.DB, post *model.RemotePost, feedURL string, refreshOnly bool) (string, error) {
	// Serialize imports against adoption by URL, including when no row
	// exists yet. Two AP claimants still compete via the conditional UPDATE.
	if post.URL != "" && (post.Kind == model.FollowKindFeed || sameFeedEntry(post)) {
		lock := "SELECT pg_advisory_xact_lock_shared(hashtextextended(?,1))"
		if post.Kind == model.FollowKindFeed {
			lock = "SELECT pg_advisory_xact_lock(hashtextextended(?,1))"
		}
		if err := db.Exec(lock, post.URL).Error; err != nil {
			return "", err
		}
	}
	var stored model.RemotePost
	if post.Kind == model.FollowKindFeed {
		err := db.Select("id, kind, feed_guid").Where("object_id = ?", post.ObjectID).Take(&stored).Error
		if err == nil {
			// Feed keys are scoped hashes. Only a public URL match below
			// can establish ownership of a federated copy.
			if stored.Kind != model.FollowKindFeed {
				return "", errForeignObject
			}
			// A missing GUID is not evidence that the last one changed.
			// We will need it if another entry starts sharing this permalink.
			if post.FeedGUID == "" {
				post.FeedGUID = stored.FeedGUID
			}
			// Refresh only this typed subscription identity. Adoption or deletion
			// between lookup and update must never revive or overwrite another copy.
			result := db.Model(&stored).Where("kind='feed' AND object_id=? AND deleted_at IS NULL AND feed_digest=?", post.ObjectID, post.FeedDigest).Select("FeedGUID", "FeedSharedLink", "FeedDigest", "FeedHost", "URL", "AuthorURL", "AuthorName", "AuthorIcon", "Title", "Content", "Attachments").Updates(post)
			if result.Error != nil || result.RowsAffected == 0 {
				return "", result.Error
			}
			return stored.ID, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return "", err
		}
		// An aged entry may refresh an existing row, never recreate one after pruning.
		if refreshOnly {
			return "", nil
		}
		if post.URL != "" && !post.FeedSharedLink {
			var copies []model.RemotePost
			if err := db.Select("id, kind, object_id, author_id, url, visibility").Where("url = ? AND kind = ? AND deleted_at IS NULL", post.URL, model.FollowKindFediverse).Find(&copies).Error; err != nil {
				return "", err
			}
			for _, candidate := range copies {
				// Any account of the server may name this address as its
				// post's url; only the feed's own account is its author.
				if !sameFeedEntry(&candidate) {
					continue
				}
				owned, err := feedOwnedBy(db, feedURL, candidate.AuthorID)
				if err != nil {
					return "", err
				}
				if owned {
					// AP imports lock the object before the URL. We hold the URL
					// already, so defer a competing poll without saving its validator.
					var locked bool
					if err := db.Raw("SELECT pg_try_advisory_xact_lock(hashtextextended(?,0))", remoteObjectKey(candidate.AuthorID, candidate.ObjectID)).Row().Scan(&locked); err != nil {
						return "", err
					}
					if !locked {
						return "", errChangedMeanwhile
					}
					if ok, err := canGrantPostOrigin(db, &candidate); err != nil || !ok {
						return "", err
					}
					return candidate.ID, nil
				}
			}
		}
	} else if post.URL != "" && sameFeedEntry(post) {
		// The post's own feed entry, also when its id is its address (as
		// WordPress publishes): the fediverse copy takes it over.
		var candidates []model.RemotePost
		if err := db.Where("kind=? AND url=? AND NOT feed_shared_link AND deleted_at IS NULL", model.FollowKindFeed, post.URL).Order("id").Find(&candidates).Error; err != nil {
			return "", err
		}
		// Several independent editions may name the same URL. Only a
		// verifiably owned feed is eligible for cross-protocol merging.
		for _, candidate := range candidates {
			owned, err := feedEntryOwnedBy(db, candidate.ID, post.AuthorID)
			if err != nil {
				return "", err
			}
			if owned {
				stored = candidate
				break
			}
		}
		if stored.ID != "" {
			var taken int64
			if err := db.Model(&model.RemotePost{}).Where("object_id = ? AND id <> ?", post.ObjectID, stored.ID).Count(&taken).Error; err != nil {
				return "", err
			}
			if taken == 0 {
				updates := map[string]any{"like_count": post.LikeCount, "share_count": post.ShareCount, "reply_count": post.ReplyCount, "quote_count": post.QuoteCount, "like_count_at": post.LikeCountAt, "share_count_at": post.ShareCountAt, "reply_count_at": post.ReplyCountAt, "quote_count_at": post.QuoteCountAt, "remote_updated_at": post.RemoteUpdatedAt, "object_id": post.ObjectID, "kind": post.Kind, "author_id": post.AuthorID,
					"author_name": post.AuthorName, "author_handle": post.AuthorHandle, "author_url": post.AuthorURL,
					"poll": post.Poll, "emojis": post.Emojis, "author_emojis": post.AuthorEmojis, "author_icon": post.AuthorIcon, "url": post.URL, "title": post.Title, "summary": post.Summary,
					"content": post.Content, "attachments": post.Attachments, "sensitive": post.Sensitive, "in_reply_to": post.InReplyTo}
				if post.DisplayRevisions != nil {
					data, _ := json.Marshal(post.DisplayRevisions)
					updates["display_revisions"] = string(data)
				}
				if post.ThreadRootID != nil {
					updates["thread_root_id"] = *post.ThreadRootID
				}
				// Different object locks can race for one feed row. Only its first
				// claimant may adopt it. Other objects need independent rows.
				claim := db.Model(&model.RemotePost{}).Where("id=? AND kind=? AND object_id=? AND deleted_at IS NULL", stored.ID, model.FollowKindFeed, stored.ObjectID).Updates(updates)
				if claim.Error != nil {
					return "", claim.Error
				}
				if claim.RowsAffected != 0 {
					return stored.ID, nil
				}
			}
		}
	}
	if err := db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "object_id"}}, DoNothing: true}).Create(post).Error; err != nil {
		return "", err
	}
	// A different owner may already have a feed row at this URL. GORM
	// otherwise adds that row’s primary key to the object lookup.
	stored = model.RemotePost{}
	if err := db.Select("id, kind, author_id").Take(&stored, "object_id = ?", post.ObjectID).Error; err != nil {
		return "", err
	}
	// A post stored under this id by another author, or a feed entry that
	// claimed the id first, is not this one: its row, and who may see it,
	// are not the sender's to extend. Taken as the same, a feed naming a
	// coming followers-only post held it, and its readers were given it.
	if post.Kind == model.FollowKindFediverse && (stored.Kind != model.FollowKindFediverse || stored.AuthorID != post.AuthorID) {
		return "", errForeignObject
	}
	return stored.ID, nil
}

// sameFeedEntry reports whether a fediverse post may be the same post as a
// feed entry with its url: a public post whose url is on its author's
// server, as Mastodon and GoToSocial publish both. The url is the sender's
// word only; merging on any url once let an account take over a followed
// blog's entry, rewriting its text and author for all who follow the blog.
// A private post never becomes a public entry. The same server is not the
// same person: feedOwnedBy says whose feed it is.
func sameFeedEntry(post *model.RemotePost) bool {
	return !post.IsPrivate() && sameHost(post.URL, post.AuthorID)
}

// feedOwnedBy reports whether a feed is a fediverse account's own: on its
// server at the exact Mastodon (/@name.rss) or GoToSocial
// (/@name/feed.rss) path derived from its actor id.
//
// A lookup of the account that fails is an error: taken for "not the
// owner", the entry was stored a second time beside the fediverse copy.
func feedOwnedBy(db *gorm.DB, feedURL, actorID string) (bool, error) {
	if feedURL == "" || actorID == "" || !sameHost(feedURL, actorID) {
		return false, nil
	}
	feed, err := url.Parse(feedURL)
	if err != nil {
		return false, nil
	}
	var actor model.RemoteActor
	if err := db.Select("id").Take(&actor, "id = ?", actorID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	// Derive the profile route from the stable actor id. A display URL
	// can point at a different member of the very same instance.
	identity, err := url.Parse(actor.ID)
	if err != nil || feed.Scheme != identity.Scheme || feed.RawQuery != "" || feed.Fragment != "" || identity.RawQuery != "" || identity.Fragment != "" {
		return false, nil
	}
	profile := strings.TrimSuffix(identity.EscapedPath(), "/")
	if user, ok := strings.CutPrefix(profile, "/users/"); ok && user != "" && !strings.Contains(user, "/") {
		profile = "/@" + user
	}
	// Prefix matching also admitted /@alice.other.rss for /@alice.
	return profile != "" && (feed.EscapedPath() == profile+".rss" || feed.EscapedPath() == profile+"/feed.rss"), nil
}

// feedEntryOwnedBy reports whether every feed that brought an entry is the
// account's own.
// Keep ownership reads on the caller’s transaction: borrowing a second
// connection here deadlocks a saturated pool.
func feedEntryOwnedBy(db *gorm.DB, postID, actorID string) (bool, error) {
	var sources []string
	if err := db.Model(&model.RemotePostOrigin{}).Where("post_id = ?", postID).Pluck("source", &sources).Error; err != nil {
		return false, err
	}
	for _, source := range sources {
		owned, err := feedOwnedBy(db, source, actorID)
		if err != nil || !owned {
			return false, err
		}
	}
	return len(sources) > 0, nil
}

// Remote IDs belong to their authors. A revocation must not let a different
// actor reserve an ID or require retaining the original message or address.
func remoteObjectKey(author, id string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(author+"\x00"+id)))
}

func lockRemoteObject(tx *gorm.DB, author, id string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", remoteObjectKey(author, id)).Error
}

func revokeRemoteCreate(tx *gorm.DB, author, id string) error {
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.RemoteObjectRevocation{Key: remoteObjectKey(author, id)}).Error
}

// Clearing comment text can leave an illustrated post alive. Refuse
// replay of the original reply without blocking edits to that post.
func remoteCommentBlocked(tx *gorm.DB, author, id string) (bool, error) {
	if blocked, err := remoteCreateBlocked(tx, author, id, false); err != nil || blocked {
		return blocked, err
	}
	var revoked bool
	err := tx.Raw("SELECT EXISTS(SELECT 1 FROM remote_object_revocations WHERE key=?)", remoteObjectKey(author, "comment:"+id)).Row().Scan(&revoked)
	return revoked, err
}

// Only a confirmed actor deletion seals the actor URI. Cache eviction,
// temporary lookup errors and unsigned 404 responses never set this key.
const deletedActorKey = "deleted actor"

func deletedActor(tx *gorm.DB, author string) (bool, error) {
	key := remoteObjectKey(author, deletedActorKey)
	if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(hashtextextended(?,0))", key).Error; err != nil {
		return false, err
	}
	var gone bool
	err := tx.Raw("SELECT EXISTS(SELECT 1 FROM remote_object_revocations WHERE key=?)", key).Row().Scan(&gone)
	return gone, err
}

func remoteCreateBlocked(tx *gorm.DB, author, id string, private bool) (bool, error) {
	// Public inbox checks precede moderation and discovery. Serialize the final
	// acceptance of both copies with actor and domain blocks, like private grants.
	if !private {
		blocks, err := lockRecipientBlocks(tx)
		if err != nil || blocks.actor(author) {
			return true, err
		}
	}
	if gone, err := deletedActor(tx, author); err != nil || gone {
		return gone, err
	}
	if err := lockRemoteObject(tx, author, id); err != nil {
		return false, err
	}
	if private {
		var revoked bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM remote_object_revocations WHERE key=?)", remoteObjectKey(author, "post:"+id)).Row().Scan(&revoked); err != nil || revoked {
			return revoked, err
		}
	}
	blocked, err := remoteCreateConflict(tx, author, id, private)
	if err != nil || !blocked || !private {
		return blocked, err
	}
	// A conflicting private Create supersedes the public audience even when
	// we reject its body. Otherwise an Update without to/cc could publish it.
	// Only the original author may close this object's public delivery.
	var public bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM comments WHERE remote_id=? AND remote_author_url=?) OR EXISTS(SELECT 1 FROM remote_posts WHERE object_id=? AND author_id=? AND visibility NOT IN ('direct','followers'))`, id, author, id, author).Row().Scan(&public); err != nil {
		return false, err
	}
	if public {
		return true, revokeRemoteCreate(tx, author, id)
	}
	return true, nil
}

// Check before moderation as well as under lock: even a rejected public
// duplicate must not disclose the contents of a private object to Akismet.
func remoteCreateConflict(tx *gorm.DB, author, id string, private bool) (bool, error) {
	var blocked bool
	// A public duplicate must never turn a private reply into a comment,
	// nor should a private duplicate grant access to a public post.
	err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM remote_object_revocations WHERE key=?) OR EXISTS(SELECT 1 FROM remote_posts WHERE object_id=? AND ((? AND deleted_at IS NOT NULL) OR (visibility IN ('direct','followers'))<>?)) OR (? AND EXISTS(SELECT 1 FROM comments WHERE remote_id=?))`, remoteObjectKey(author, id), id, private, private, private, id).Row().Scan(&blocked)
	return blocked, err
}

// Called under the transaction that is about to publish a reaction or boost.
func reactionRevoked(tx *gorm.DB, actor, id string) (bool, error) {
	// Discovery precedes the locked article write and can race a new block.
	if blocks, err := lockRecipientBlocks(tx); err != nil || blocks.actor(actor) {
		return true, err
	}
	if gone, err := deletedActor(tx, actor); err != nil || gone {
		return gone, err
	}
	key := "reaction:" + id
	if err := lockRemoteObject(tx, actor, key); err != nil {
		return false, err
	}
	var revoked bool
	err := tx.Raw("SELECT EXISTS (SELECT 1 FROM remote_object_revocations WHERE key=?)", remoteObjectKey(actor, key)).Row().Scan(&revoked)
	return revoked, err
}

func canGrantPostOrigin(tx *gorm.DB, post *model.RemotePost) (bool, error) {
	if post.Kind == model.FollowKindFediverse {
		// A cached body may survive a failed withdrawal. Granting readership
		// needs the same object and author barriers as saving the body.
		if blocked, err := remoteCreateBlocked(tx, post.AuthorID, post.ObjectID, false); err != nil || blocked {
			return false, err
		}
		if revoked, err := postCopyRevoked(tx, post); err != nil || revoked {
			return false, err
		}
	}
	var current bool
	err := tx.Raw("SELECT EXISTS(SELECT 1 FROM remote_posts WHERE id=? AND object_id=? AND kind=? AND coalesce(author_id,'')=? AND deleted_at IS NULL FOR SHARE)", post.ID, post.ObjectID, post.Kind, post.AuthorID).Row().Scan(&current)
	return current, err
}

func addPostOrigin(postID, source, boostedBy, announceID string, receivedAt time.Time) error {
	if postID == "" {
		return nil
	}
	origin := model.RemotePostOrigin{PostID: postID, Source: source, BoostedBy: boostedBy, AnnounceID: announceID, ReceivedAt: receivedAt}
	if announceID != "" {
		origin.AnnounceKey = announceKey(announceID)
	}
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var post model.RemotePost
		err := tx.Select("id,kind,object_id,author_id").Take(&post, "id=?", postID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if ok, err := canGrantPostOrigin(tx, &post); err != nil || !ok {
			return err
		}
		if announceID != "" {
			if revoked, err := reactionRevoked(tx, source, announceID); err != nil || revoked {
				return err
			}
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&origin).Error
	})
}

// storeFollowedPost keeps a public post of a followed account. Its replies
// to other accounts are left out, as on a home timeline; a thread it
// continues itself is kept.
func storeFollowedPost(activity activitypub.Object, sender *model.RemoteActor) error {
	note := activity.Embedded("object")
	if note == nil || activitypub.ID(note["attributedTo"]) != sender.ID {
		return nil
	}
	if followed, err := followedBy(sender.ID); err != nil || !followed {
		return err
	}
	if inReplyTo := activitypub.ID(note["inReplyTo"]); inReplyTo != "" {
		var parent model.RemotePost
		if err := solitudes.System.DB.Select("id").Take(&parent, "object_id = ? AND author_id = ?", inReplyTo, sender.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
	}
	post, ok := remotePostFromObject(note, sender)
	if !ok {
		return nil
	}
	id, err := saveOriginPost(post, note, sender)
	if err != nil {
		return err
	}
	return addPostOrigin(id, sender.ID, "", "", time.Now())
}

// storeBoostedPost keeps a post a followed account boosted. The post is
// fetched from its own server: the copy embedded in the Announce is only
// the booster's word for it.
func storeBoostedPost(ctx context.Context, activity activitypub.Object, sender *model.RemoteActor) error {
	objectID := activitypub.ID(activity["object"])
	if objectID == "" || !sameHost(activity.String("id"), sender.ID) || !activity.IsPublic() || strings.HasPrefix(objectID, publicBaseURL()+"/") {
		return nil
	}
	if followed, err := followedBy(sender.ID); err != nil || !followed {
		return err
	}
	if blocked, err := lookupBlockedURL(objectID); err != nil || blocked {
		// A failed lookup is the inbox's error: the sender tries again.
		return err
	}
	var existing model.RemotePost
	if err := solitudes.System.DB.Select("id, visibility, deleted_at").Take(&existing, "object_id = ? AND kind = ?", objectID, model.FollowKindFediverse).Error; err == nil {
		if existing.IsPrivate() || existing.DeletedAt != nil {
			return nil
		}
		return addPostOrigin(existing.ID, sender.ID, sender.ID, activity.String("id"), time.Now())
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	document, _, err := signedFetch(ctx, objectID)
	// Ask the sender to retry temporary failures of either dependency.
	// The inbox keeps no local retry job for an unverified boost.
	if err != nil && retryDocumentFetch(err) {
		return err
	}
	if err != nil || document.String("id") != objectID {
		return nil
	}
	authorID := activitypub.ID(document["attributedTo"])
	// A tombstone, restricted object or mismatched origin is already
	// terminal. An unavailable author cannot make that object retryable.
	if !document.IsPublic() || !followedObjectTypes[document.Type()] || !sameHost(objectID, authorID) {
		return nil
	}
	if blocked, err := lookupBlockedActor(authorID); err != nil || blocked {
		return err
	}
	author, err := remoteActor(ctx, authorID, false)
	if err != nil && retryDocumentFetch(err) {
		return err
	}
	if err != nil {
		return nil
	}
	post, ok := remotePostFromObject(document, author)
	if !ok {
		return nil
	}
	id, err := saveOriginPost(post, document, author)
	if err != nil {
		return err
	}
	return addPostOrigin(id, sender.ID, sender.ID, activity.String("id"), time.Now())
}

// A local write timestamp cannot order remote edits. Match PostgreSQL
// precision and never replace a dated revision with an undated copy.
func remoteRevision(object activitypub.Object) *time.Time {
	at, err := time.Parse(time.RFC3339Nano, object.String("updated"))
	if err != nil {
		return nil
	}
	at = at.UTC().Truncate(time.Microsecond)
	return &at
}
func staleRevision(saved, incoming *time.Time) bool {
	return saved != nil && (incoming == nil || !incoming.After(*saved))
}

// Only trust inline totals. Fetching an arbitrary collection URL here would
// turn a timeline refresh into an unbounded set of outbound requests.
func collectionCount(object activitypub.Object, key string) *int64 {
	coll := object.Embedded(key)
	// Embedded collection IDs and audiences have the same trust boundary
	// as a fetched collection. A foreign or restricted total is unknown.
	if !publicCollection(object.String("id"), coll) {
		return nil
	}
	n, ok := coll["totalItems"].(float64)
	if !ok || n < 0 || n > 9007199254740991 || n != math.Trunc(n) {
		return nil
	}
	count := int64(n)
	return &count
}

// A partial Update can omit the body, attachments or permalink. Only
// apply fields actually supplied, also when refreshing discussion copies.
func remotePostChanges(object activitypub.Object, stored, post *model.RemotePost) map[string]any {
	// A newer attachment cannot date an omitted body, or vice versa. Snapshot
	// the old baseline on first edit, including an explicitly undated baseline.
	// An expired body rejects the accompanying snapshot too. Private
	// messages have one moderated display and no public comment copy.
	// Counts may increase or decrease without editing the post. A snapshot
	// from before the saved revision cannot roll them back.
	changes := map[string]any{}
	clocks := maps.Clone(stored.DisplayRevisions)
	if clocks == nil {
		clocks = map[string]*time.Time{"initial": stored.RemoteUpdatedAt}
	}
	// Partial collection refreshes can be newer than the body. Track their
	// clocks separately, allowing a different tally for an unchanged post.
	applyCounts(stored, post, changes, clocks)
	_, body := object["content"]
	if (body || stored.IsPrivate()) && staleRevision(stored.RemoteUpdatedAt, post.RemoteUpdatedAt) {
		return changes
	}

	// A closing Update may omit all options. Preserve the original choices and
	// apply only newer poll metadata, independently of partial body edits.
	if next, changed := updatedPoll(stored.Poll, object); changed {
		prior, ok := clocks["poll"]
		if !ok {
			prior = clocks["initial"]
		}
		if !staleRevision(prior, post.RemoteUpdatedAt) {
			changes["poll"] = next
			if post.RemoteUpdatedAt != nil {
				clocks["poll"] = post.RemoteUpdatedAt
				if stored.IsPrivate() {
					changes["remote_updated_at"] = post.RemoteUpdatedAt
				}
			}
		}
	}
	for _, field := range []struct {
		key, column string
		value       any
	}{
		{"interactionPolicy", "quote_policy", post.QuotePolicy}, {"content", "content", post.Content}, {"summary", "summary", post.Summary}, {"name", "title", post.Title},
		{"tag", "emojis", post.Emojis}, {"attachment", "attachments", post.Attachments}, {"sensitive", "sensitive", post.Sensitive}, {"url", "url", post.URL},
	} {
		if _, ok := object[field.key]; !ok {
			continue
		}
		prior, ok := clocks[field.column]
		if !ok {
			prior = clocks["initial"]
		}
		if field.column == "content" {
			prior = stored.RemoteUpdatedAt
		}
		if staleRevision(prior, post.RemoteUpdatedAt) {
			continue
		}
		changes[field.column] = field.value
		if post.RemoteUpdatedAt != nil {
			if field.column == "content" || stored.IsPrivate() {
				changes["remote_updated_at"] = post.RemoteUpdatedAt
			} else {
				clocks[field.column] = post.RemoteUpdatedAt
			}
		}
	}
	if len(changes) != 0 && post.RemoteUpdatedAt != nil {
		if stored.IsPrivate() {
			return changes
		}
		data, _ := json.Marshal(clocks)
		changes["display_revisions"] = string(data)
	}
	return changes
}

// Review the text actually shown, including title-only articles, content
// warnings and media descriptions. Partial edits keep the omitted fields.
func messageReviewText(p *model.RemotePost) string {
	// Review the entire stored message, including edits beyond the comment limit.
	parts := []string{p.Title, p.Summary, activitypub.HTMLToText(p.Content, maxRemotePostHTML)}
	if poll := decodePoll(p.Poll); poll != nil {
		for _, option := range poll.Options {
			parts = append(parts, option.Name)
		}
	}
	var attachments []remoteAttachment
	if p.Attachments != "" && json.Unmarshal([]byte(p.Attachments), &attachments) == nil {
		for _, a := range attachments {
			parts = append(parts, a.Name)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func mergedDisplay(stored, post *model.RemotePost, changes map[string]any) *model.RemotePost {
	merged := *stored
	if poll, ok := changes["poll"].(string); ok {
		merged.Poll = poll
	}
	if _, ok := changes["content"]; ok {
		merged.Content = post.Content
	}
	if _, ok := changes["title"]; ok {
		merged.Title = post.Title
	}
	if _, ok := changes["summary"]; ok {
		merged.Summary = post.Summary
	}
	if _, ok := changes["attachments"]; ok {
		merged.Attachments = post.Attachments
	}
	return &merged
}

// Resolve the two clocks independently both before moderation and under the
// object lock. An expired blank body cannot cancel a valid restriction, and
// a newer recipient list says nothing about the freshness of the body.
func applicablePostEdit(stored, post *model.RemotePost, object activitypub.Object) (changes map[string]any, narrow, withdraw bool) {
	changes = remotePostChanges(object, stored, post)
	// Only a display change leaving the merged object empty withdraws it.
	_, body := changes["content"]
	_, title := changes["title"]
	_, media := changes["attachments"]
	withdraw = (body || title || media) && !readablePost(mergedDisplay(stored, post, changes))
	if makesPrivate(object) {
		if !stored.IsPrivate() {
			withdraw = true
		} else {
			narrow = post.RemoteUpdatedAt == nil || !staleRevision(stored.AudienceUpdatedAt, post.RemoteUpdatedAt)
		}
	}
	return
}

func normalizePostEdit(object activitypub.Object) activitypub.Object {
	// Partial Updates can omit type. Only infer it after matching the stored
	// object's owner and protocol, never for a Create.
	if _, typed := object["type"]; !typed {
		object = maps.Clone(object)
		object["type"] = "Note"
		if _, named := object["name"]; named {
			object["type"] = "Article"
		}
	}
	// Unsupported representations cannot replace content, but the verified
	// owner can still narrow access to a known object independently of type.
	if !followedObjectTypes[object.Type()] && makesPrivate(object) {
		addresses := activitypub.Object{"id": object.String("id"), "type": "Note"}
		for _, key := range []string{"updated", "to", "cc", "audience", "bto", "bcc"} {
			if value, ok := object[key]; ok {
				addresses[key] = value
			}
		}
		object = addresses
	}
	return object
}

type publicPostEdit struct {
	object activitypub.Object
	origin *model.RemotePost // Optional first copy from a verified origin document.
	postID string
}

// Apply a shared object's edits under the same lock as the comment.
// Even a blank body may leave an independently readable title or media.
func editPublicCommentPost(tx *gorm.DB, author string, edit *publicPostEdit) (bool, bool, []string, error) {
	object := edit.object
	var stored model.RemotePost
	err := tx.Clauses(lockForUpdate).Take(&stored, "object_id=? AND author_id=? AND kind='fediverse' AND deleted_at IS NULL AND visibility IN ('public','unlisted')", object.String("id"), author).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if edit.origin == nil {
			return false, false, nil, nil
		}
		if revoked, err := postCopyRevoked(tx, edit.origin); err != nil || revoked {
			return false, false, nil, err
		}
		var cm model.Comment
		err = tx.Select("remote_updated_at").Take(&cm, "remote_id=? AND remote_author_url=?", edit.origin.ObjectID, author).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || staleRevision(cm.RemoteUpdatedAt, edit.origin.RemoteUpdatedAt) {
			return false, true, nil, errChangedMeanwhile
		}
		if err != nil {
			return false, false, nil, err
		}
		edit.postID, err = storeRemotePost(tx, edit.origin, "")
		return true, false, nil, err
	}
	if err != nil {
		return false, false, nil, err
	}
	edit.postID = stored.ID
	if blocked, err := remoteCreateConflict(tx, author, stored.ObjectID, false); err != nil || blocked {
		return true, true, nil, err
	}
	object = normalizePostEdit(object)
	post, _ := readRemotePost(object, &model.RemoteActor{ID: author})
	if post == nil {
		return true, true, nil, nil
	}
	// Copies can arrive in either order. Use the latest body revision across
	// both, while other fields keep their own clocks.
	var cm model.Comment
	err = tx.Select("remote_updated_at").Take(&cm, "remote_id=? AND remote_author_url=?", stored.ObjectID, author).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, false, nil, err
	}
	stale := staleRevision(stored.RemoteUpdatedAt, post.RemoteUpdatedAt) || staleRevision(cm.RemoteUpdatedAt, post.RemoteUpdatedAt)
	if stale {
		return true, true, nil, nil
	}
	changes, _, withdraw := applicablePostEdit(&stored, post, object)
	if withdraw {
		return true, stale, remotePostImages(stored), withdrawLockedPost(tx, stored, nil, remoteWithdrawal)
	}
	if len(changes) > 0 {
		return true, stale, nil, tx.Model(&stored).Updates(changes).Error
	}
	return true, true, nil, nil
}

func updateFollowedPost(object activitypub.Object, sender *model.RemoteActor) error {
	var stored model.RemotePost
	if err := solitudes.System.DB.Take(&stored, "object_id=? AND author_id=? AND kind=? AND deleted_at IS NULL", object.String("id"), sender.ID, model.FollowKindFediverse).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	object = normalizePostEdit(object)
	post, _ := readRemotePost(object, sender)
	if post == nil {
		return nil
	}
	changes, narrow, withdraw := applicablePostEdit(&stored, post, object)
	if len(changes) == 0 && !narrow && !withdraw {
		return nil
	}
	// A message was checked for the members not following its author when
	// it came; its edits are checked too, or it could be edited into spam
	// once it was shown. Held for them only, in the same transaction as the
	// new text, which they never see.
	check := stored.IsPrivate() && !withdraw && len(changes) > 0 && solitudes.System.Config().Akismet != ""
	text := ""
	hold := false
	if check {
		text = messageReviewText(mergedDisplay(&stored, post, changes))
	}
	if text != "" && text != messageReviewText(&stored) {
		// Only the intersection of existing grants and the new audience counts.
		// Sending every edit to a third party exposed follower-only messages.
		q := privateStrangers(solitudes.System.DB, stored.ID, sender.ID)
		if narrow {
			allowed, err := privateRecipients(solitudes.System.DB, object, sender)
			if err != nil {
				return err
			}
			var ids []string
			for id := range allowed {
				ids = append(ids, id)
			}
			q = q.Where("account_id IN ?", ids)
		}
		var count int64
		if err := q.Count(&count).Error; err != nil {
			return err
		}
		// With no check, hold any stranger who appears during the edit.
		hold = count == 0 || akismetSaysSpam(&akismet.Comment{Blog: publicBaseURL(), UserIP: "0.0.0.0", UserAgent: "ActivityPub", CommentType: "message", CommentAuthor: remoteDisplayName(sender), CommentAuthorURL: sender.URL, CommentContent: text})
	}
	var images []string
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockRemoteObject(tx, sender.ID, stored.ObjectID); err != nil {
			return err
		}
		var latest model.RemotePost
		// NO KEY UPDATE serializes edits without blocking concurrent recipient FKs.
		err := tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).Take(&latest, "id=? AND author_id=? AND deleted_at IS NULL", stored.ID, sender.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !latest.IsPrivate() {
			if _, body := object["content"]; body {
				var exists bool
				if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM comments WHERE remote_id=? AND remote_author_url=?)", latest.ObjectID, sender.ID).Row().Scan(&exists); err != nil {
					return err
				}
				if exists {
					return errChangedMeanwhile
				}
			}
		}
		updates, narrow, withdraw := applicablePostEdit(&latest, post, object)
		if withdraw {
			images = remotePostImages(latest)
			return withdrawLockedPost(tx, latest, nil, remoteWithdrawal)
		}
		if !latest.IsPrivate() {
			if blocked, err := remoteCreateConflict(tx, sender.ID, stored.ObjectID, false); err != nil || blocked {
				return err
			}
		}
		if len(updates) == 0 && !narrow {
			return nil
		}
		// An older body can lose the race while its audience restriction still
		// applies. Only moderate changes to the text actually accepted under lock.
		if check {
			acceptedText := messageReviewText(mergedDisplay(&latest, post, updates))
			hold = acceptedText != messageReviewText(&latest) && (hold || acceptedText != text)
		}
		if narrow {
			if post.RemoteUpdatedAt != nil {
				updates["audience_updated_at"] = post.RemoteUpdatedAt
			}
			// Intersect the external reply list just like the local grants.
			prior := strings.Fields(latest.Addressees)
			next := strings.Fields(post.Addressees + " " + post.BatchAddressees)
			next = slices.DeleteFunc(next, func(id string) bool { return !slices.Contains(prior, id) })
			if latest.Visibility == model.AudienceDirect {
				post.Visibility = model.AudienceDirect
			}
			updates["visibility"], updates["addressees"] = post.Visibility, strings.Join(next, " ")
		}
		if stored.IsPrivate() {
			// An Update seals initial delivery, so the comparison-only list expires.
			updates["batch_addressees"] = ""
		}
		result := tx.Model(&latest).Updates(updates)
		if result.Error != nil || result.RowsAffected == 0 || !stored.IsPrivate() {
			return result.Error
		}
		// Even a body-only edit ends initial delivery. The earlier Create
		// cannot grant a new recipient access to the revised text.
		if err := revokeRemoteCreate(tx, sender.ID, stored.ObjectID); err != nil {
			return err
		}
		if narrow {
			recipients, err := privateRecipients(tx, object, sender)
			if err != nil {
				return err
			}
			var keep, named []string
			for id, mentioned := range recipients {
				keep = append(keep, id)
				if mentioned || post.Visibility == model.AudienceDirect {
					named = append(named, id)
				}
			}
			q := tx.Where("post_id=?", stored.ID)
			if len(keep) > 0 {
				q = q.Where("account_id NOT IN ?", keep)
			}
			if err := q.Delete(&model.RemotePostRecipient{}).Error; err != nil {
				return err
			}
			// Mentioned drives the messages tab and retention. It must change with
			// visibility, even when the recipient already had follower access.
			if err := tx.Model(&model.RemotePostRecipient{}).Where("post_id=?", stored.ID).Update("mentioned", gorm.Expr("COALESCE(account_id IN ?,false)", named)).Error; err != nil {
				return err
			}
			if post.Visibility == model.AudienceDirect {
				if err := tx.Where("post_id=?", stored.ID).Delete(&model.RemotePostOrigin{}).Error; err != nil {
					return err
				}
			} else if latest.InReplyTo == "" || latest.ThreadRootID != nil {
				// An edit cannot enroll an unrelated reply in the timeline.
				if err := ensureFollowerOrigin(tx, stored.ID, sender.ID, stored.PublishedAt); err != nil {
					return err
				}
			}
		}
		if hold {
			return privateStrangers(tx, stored.ID, sender.ID).Update("held_as_spam", true).Error
		}
		return nil
	})
	if err == nil && len(images) > 0 {
		forgetCachedImages(images)
	}
	return err
}

func privateStrangers(db *gorm.DB, post, author string) *gorm.DB {
	return db.Model(&model.RemotePostRecipient{}).Where("post_id = ? AND NOT EXISTS (SELECT 1 FROM followed_sources f WHERE f.kind='fediverse' AND f.account_id=remote_post_recipients.account_id AND f.target=? AND f.state=?)", post, author, model.FollowStateActive)
}

func ensureFollowerOrigin(tx *gorm.DB, post, author string, at time.Time) error {
	var count int64
	// Being named also puts a follower in Messages. It must not cancel their timeline entry.
	if err := tx.Table("remote_post_recipients r").Joins("JOIN followed_sources f ON f.account_id=r.account_id").Where("r.post_id=? AND f.kind=? AND f.target=? AND f.state=?", post, model.FollowKindFediverse, author, model.FollowStateActive).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return tx.Where("post_id=? AND source=?", post, author).Delete(&model.RemotePostOrigin{}).Error
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.RemotePostOrigin{PostID: post, Source: author, ReceivedAt: at}).Error
}

func makesPrivate(object activitypub.Object) bool {
	return object.HasAudience() && !object.IsPublic()
}

// deleteFollowedPost honours a deletion at the post's origin.
func deleteFollowedPost(objectID string, sender *model.RemoteActor) error {
	var posts []model.RemotePost
	if err := solitudes.System.DB.Where("object_id = ? AND author_id = ?", objectID, sender.ID).Find(&posts).Error; err != nil {
		return err
	}
	for i := range posts {
		if err := withdrawRemotePost(&posts[i]); err != nil {
			return err
		}
	}
	return nil
}

// withdrawRemotePost removes a post. One a member answered or reacted to
// stays as an empty marker, so the reply page still says what it answered
// (and that it was deleted).
func withdrawRemotePost(post *model.RemotePost) error {
	return removePostCopy(post, nil, remoteWithdrawal)
}

// withdrawRemotePostRecorded is withdrawRemotePost with the audit record of
// a moderator's removal, written with it (see moderationRecord).
func withdrawRemotePostRecorded(post *model.RemotePost, record moderationRecord) error {
	return removePostCopy(post, record, moderatedCopy)
}

// A block revokes the entire remote object like a remote deletion,
// but also removes local controls like a moderator's single-copy removal.
type postRemoval int

const (
	remoteWithdrawal postRemoval = iota
	moderatedCopy
	blockedPost
)

func removePostCopy(post *model.RemotePost, record moderationRecord, cause postRemoval) error {
	var images []string
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if post.AuthorID != "" {
			if err := lockRemoteObject(tx, post.AuthorID, post.ObjectID); err != nil {
				return err
			}
		}
		var stored model.RemotePost
		// Repeated removals must not audit a tombstone or erase it again.
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&stored, "id = ?", post.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && stored.DeletedAt != nil {
			if record != nil {
				return errBatchUnchanged
			}
			return nil
		}
		if err != nil {
			return err
		}
		images = remotePostImages(stored)
		return withdrawLockedPost(tx, stored, record, cause)
	})
	if err == nil {
		forgetCachedImages(images)
		if cause != remoteWithdrawal {
			wakeDeliveryWorker()
		}
	}
	return err
}

// The caller holds the object and row locks for both Deletes and blank edits.
func withdrawLockedPost(tx *gorm.DB, stored model.RemotePost, record moderationRecord, cause postRemoval) error {
	if stored.Kind == model.FollowKindFediverse && stored.AuthorID != "" {
		// Removing a reading-list copy cannot revoke an independent comment.
		key := stored.ObjectID
		if cause == moderatedCopy {
			key = "post:" + key
		}
		if err := revokeRemoteCreate(tx, stored.AuthorID, key); err != nil {
			return err
		}
	}
	if stored.Kind == model.FollowKindFediverse {
		if err := withdrawPostInteractions(tx, &stored, cause); err != nil {
			return err
		}
	}
	// A withdrawn post must not be advertised by pending or failed reactions.
	if err := tx.Where("object_id=? AND activity IN ?", stored.ObjectID, []string{"Like", "Announce", "Vote"}).Delete(&model.FediverseDelivery{}).Error; err != nil {
		return err
	}

	if err := record.writeIn(tx); err != nil {
		return err
	}
	if err := tx.Where("post_id = ?", stored.ID).Delete(&model.RemotePostOrigin{}).Error; err != nil {
		return err
	}
	// Keep a tombstone for replies or reactions. Check existence in the
	// deletion itself instead of counting every reference for each post.
	deleted := tx.Where("id = ?", stored.ID).
		Where("NOT EXISTS (SELECT 1 FROM comments WHERE remote_post_id = remote_posts.id)").
		Where("NOT EXISTS (SELECT 1 FROM remote_reactions WHERE post_id = remote_posts.id)").
		Delete(&model.RemotePost{})
	if deleted.Error != nil || deleted.RowsAffected != 0 {
		return deleted.Error
	}
	// Replies can keep a tombstone, which does not trigger ON DELETE CASCADE.
	// A withdrawn copy must release the saved slot for every reader too.
	if err := tx.Where("post_id=?", stored.ID).Delete(&model.SavedRemotePost{}).Error; err != nil {
		return err
	}
	return tx.Model(&model.RemotePost{}).Where("id = ?", stored.ID).Updates(map[string]any{"deleted_at": time.Now(), "content": "",
		"summary": "", "attachments": "", "title": "", "poll": "", "emojis": "", "author_emojis": ""}).Error
}

// Most posts removed by a server block have no local interactions. Check
// all three tables in one round trip, after taking the post lock so we see
// any quote or reaction that committed while we waited for it.
func withdrawPostInteractions(tx *gorm.DB, post *model.RemotePost, cause postRemoval) error {
	var quoted, reacted bool
	err := tx.Raw(`SELECT
		EXISTS (SELECT 1 FROM federated_statuses WHERE NOT rejected AND quote_author=? AND (quote=? OR quote_authorization=?))
		OR EXISTS (SELECT 1 FROM articles WHERE NOT outgoing_rejected AND outgoing_quote_author=? AND (outgoing_quote=? OR outgoing_quote_authorization=?)),
		? AND EXISTS (SELECT 1 FROM remote_reactions WHERE post_id=?)`,
		post.AuthorID, post.ObjectID, post.ObjectID, post.AuthorID, post.ObjectID, post.ObjectID,
		cause != remoteWithdrawal, post.ID).Row().Scan(&quoted, &reacted)
	if err != nil {
		return err
	}
	// A missing object ID must never turn a single removal into an
	// author-wide revocation. Both pending and approved quotes count.
	if quoted && post.ObjectID != "" && post.AuthorID != "" {
		work := &outgoingWork{}
		if err := retireQuotes(tx, work, "", post.AuthorID, post.ObjectID); err != nil {
			return err
		}
		if err := work.storeIn(tx); err != nil {
			return err
		}
	}
	if reacted {
		return withdrawPostReactions(tx, post, "")
	}
	return nil
}

// answerFollow records the remote answer (Accept or Reject) to a Follow a
// member sent.
func answerFollow(activity activitypub.Object, sender *model.RemoteActor, accepted bool) error {
	followID := activitypub.ID(activity["object"])
	// Actor-only answers cannot distinguish a replacement from a delayed request.
	if followID == "" {
		return nil
	}
	query := solitudes.System.DB.Model(&model.FollowedSource{}).Where("target=? AND kind=? AND follow_activity_id=?", sender.ID, model.FollowKindFediverse, followID)
	if follow := activity.Embedded("object"); follow != nil {
		if follow.Type() != "Follow" || activitypub.ID(follow["object"]) != sender.ID {
			return nil
		}
		query = query.Where("? || account_id::text = ?", actorID(""), activitypub.ID(follow["actor"]))
	}
	if accepted {
		query = query.Where("state=?", model.FollowStatePending)
	}
	state := model.FollowStateActive
	if !accepted {
		state = model.FollowStateRefused
	}
	return query.Updates(map[string]any{"state": state, "last_error": ""}).Error
}

// forgetFollowedAuthor removes what a deleted remote account left in
// members' reading lists.
func forgetFollowedAuthor(id string) error {
	db := solitudes.System.DB
	if err := db.Where("target = ? AND kind = ?", id, model.FollowKindFediverse).Delete(&model.FollowedSource{}).Error; err != nil {
		return err
	}
	// A feed on the actor URL still owns its independent entries.
	if err := db.Exec("DELETE FROM remote_post_origins o USING remote_posts p WHERE p.id=o.post_id AND o.source=? AND "+model.OriginKindSQL("p")+"=?", id, model.FollowKindFediverse).Error; err != nil {
		return err
	}
	var posts []model.RemotePost
	if err := db.Where("author_id = ? AND kind=?", id, model.FollowKindFediverse).Find(&posts).Error; err != nil {
		return err
	}
	for i := range posts {
		if err := withdrawRemotePost(&posts[i]); err != nil {
			return err
		}
	}
	return nil
}

// storeFeedItems refreshes live entries by source and identity, keeping replies.
// Use the GUID when the link is absent or points at the feed itself, even with a fragment.
// First reads can import old entries from a quiet feed. Later polls still
// refresh retained entries but must not recreate expired rows after pruning.
func storeFeedItems(feedURL string, feed *gofeed.Feed, now time.Time, firstRead bool) error {
	return storeFeedFrom(feedURL, feedURL, feed, now, firstRead)
}

// The source digest remains after an unsubscribe removes the reading grants.
func protectRedirectedFeedLinks(tx *gorm.DB, source, final string) error {
	var posts []model.RemotePost
	// The final URL may identify a different subscription. Lock in primary
	// key order before computing redactions or we can overwrite its next poll.
	return tx.Clauses(lockForUpdate).Order("id").Select("id,url,author_url,author_icon,content,attachments").Where(`kind='feed' AND (feed_digest IN ? OR EXISTS(SELECT 1 FROM remote_post_origins o WHERE o.post_id=remote_posts.id AND o.source IN ?))`, []string{model.FeedDigest(source), model.FeedDigest(final)}, []string{source, final}).FindInBatches(&posts, 200, func(batch *gorm.DB, _ int) error {
		var affected []string
		for _, p := range posts {
			changes := p.SubscriptionRedactions(source, final)
			// Earlier repairs may already have cleared URL but left a queued copy.
			affected = append(affected, p.ID)
			if len(changes) == 0 {
				continue
			}
			if err := batch.Model(&p).Where("kind='feed'").UpdateColumns(changes).Error; err != nil {
				return err
			}
		}
		if len(affected) == 0 {
			return nil
		}
		var replies []model.Comment
		return batch.Select("id,federation_generation").Where("remote_post_id IN ?", affected).FindInBatches(&replies, 200, func(db *gorm.DB, _ int) error {
			var ids, objects []string
			for _, reply := range replies {
				ids = append(ids, reply.ID)
				objects = append(objects, publishedCommentID(&reply, nil))
			}
			var notices []model.OutgoingWebmention
			if err := db.Where("comment_id IN ?", ids).Find(&notices).Error; err != nil {
				return err
			}
			for _, notice := range notices {
				if webmention.SameDocument(notice.Target, source) || webmention.SameDocument(notice.Target, final) {
					if err := db.Delete(&notice).Error; err != nil {
						return err
					}
				}
			}
			var deliveries []model.FediverseDelivery
			// Lock before reading and advance updated_at so workers holding an old
			// payload fail their final version check in allowQueuedDelivery.
			return db.Clauses(clause.Locking{Strength: "UPDATE"}).Where("object_id IN ? AND activity IN ?", objects, []string{"Create Note", "Update Note"}).FindInBatches(&deliveries, 100, func(b *gorm.DB, _ int) error {
				for _, d := range deliveries {
					var a activitypub.Object
					if err := json.Unmarshal([]byte(d.Payload), &a); err != nil {
						continue
					}
					note := a.Embedded("object")
					ref := note.String("inReplyTo")
					if !webmention.SameDocument(ref, source) && !webmention.SameDocument(ref, final) {
						continue
					}
					delete(note, "inReplyTo")
					data, err := json.Marshal(a)
					if err != nil {
						return err
					}
					// The queue dependency must match the rewritten Note, even on a failed poll.
					if err := b.Model(&d).Where("payload=?", d.Payload).Updates(map[string]any{"payload": string(data), "parent_object_id": ""}).Error; err != nil {
						return err
					}
				}
				return nil
			}).Error
		}).Error
	}).Error
}

func publicFeedLink(raw, source, final string) string {
	if webmention.SameDocument(raw, source) || webmention.SameDocument(raw, final) {
		return ""
	}
	return webURLOrEmpty(raw)
}

type feedEntryIdentity struct {
	guid             string
	shared           bool
	objectID         string
	link             string
	previousIdentity string
}

// Only link may be published. The other keys are scoped to this subscription.
func identifyFeedEntry(base *url.URL, feedURL, final string, item *gofeed.Item) (feedEntryIdentity, bool) {
	rawLink := strings.TrimSpace(item.Link)
	link := resolveAgainst(base, rawLink)
	resolvedLink := link
	kind, objectID := "link", link
	if strings.HasPrefix(rawLink, "#") || webmention.SameDocument(link, final) || webmention.SameDocument(link, feedURL) {
		link = ""
		objectID = rawLink
	}
	// A fragment is not a public article URL. Its length cannot invalidate
	// an independent GUID.
	if objectID == "" || link == "" && len(objectID) > maxFeedEntryIDBytes {
		rawLink = ""
		kind, objectID = "guid", strings.TrimSpace(item.GUID)
	}
	if objectID == "" {
		return feedEntryIdentity{}, false
	}
	// Same URL does not imply the same content, even on one site
	// (a subscriber edition and a public summary). Never expose credentials in the id.
	// Reject invalid IDs before hashing hides embedded NUL bytes.
	if len(objectID) > maxFeedEntryIDBytes || strings.ContainsRune(objectID, 0) {
		return feedEntryIdentity{}, false
	}
	var previousIdentity string
	if strings.HasPrefix(rawLink, "#") {
		kind = "fragment"
	}
	// A feed document, even with a fragment, can name several entries.
	// A newly supplied GUID may identify an existing fragment and its replies.
	if guid := strings.TrimSpace(item.GUID); link == "" && kind != "guid" && guid != "" && len(guid) <= maxFeedEntryIDBytes && !strings.ContainsRune(guid, 0) {
		previousIdentity = feedEntryID(feedURL, kind+"\x00"+objectID)
		kind, objectID = "guid", guid
	}
	objectID = feedEntryID(feedURL, kind+"\x00"+objectID)
	identity := feedEntryIdentity{objectID: objectID, link: link, previousIdentity: previousIdentity}
	if guid := strings.TrimSpace(item.GUID); resolvedLink != "" && kind != "fragment" && !strings.HasPrefix(rawLink, "#") && guid != "" && len(guid) <= maxFeedEntryIDBytes && !strings.ContainsRune(guid, 0) {
		identity.guid = feedEntryID(feedURL, "link-guid\x00"+resolvedLink+"\x00"+guid)
	}
	return identity, true
}

// A lone permalink survives GUID changes. Once different GUIDs share it
// in one response, keep matching by GUID even in later, partial responses.
// Preserve the first row's ID and discussion regardless of response order.
func feedEntryIdentities(db *gorm.DB, base *url.URL, source, final string, items []*gofeed.Item, blocks *fediverseBlockList) ([]feedEntryIdentity, error) {
	entries := make([]feedEntryIdentity, len(items))
	first := map[string]string{}
	shared := map[string]bool{}
	var links []string
	for i, item := range items {
		e, ok := identifyFeedEntry(base, source, final, item)
		if !ok || blocks.url(e.link) {
			continue
		}
		entries[i] = e
		if e.link == "" {
			continue
		}
		if guid, seen := first[e.link]; !seen {
			links = append(links, e.link)
		} else if guid != "" && e.guid != "" && guid != e.guid {
			shared[e.link] = true
		}
		if first[e.link] == "" {
			first[e.link] = e.guid
		}
	}
	if len(links) == 0 {
		return entries, nil
	}
	var prior []model.RemotePost
	if err := db.Select("id,url,feed_guid,feed_shared_link,object_id").Where("kind='feed' AND feed_digest=? AND url IN ?", model.FeedDigest(source), links).Find(&prior).Error; err != nil {
		return nil, err
	}
	for _, p := range prior {
		if p.FeedSharedLink {
			shared[p.URL] = true
			continue
		}
		if shared[p.URL] {
			changes := map[string]any{"feed_shared_link": true}
			if p.FeedGUID != "" {
				changes["object_id"] = p.FeedGUID
			}
			if err := db.Model(&p).Where("kind='feed' AND object_id=?", p.ObjectID).Updates(changes).Error; err != nil {
				return nil, err
			}
		}
	}
	for i, e := range entries {
		if shared[e.link] {
			entries[i].shared = true
			if e.guid != "" {
				entries[i].objectID = e.guid
			}
		}
	}
	return entries, nil
}

// Resolve entry links against the final feed URL. Relative body and media
// links use the article URL when available, otherwise the final feed URL.
func storeFeedFrom(feedURL, final string, feed *gofeed.Feed, now time.Time, firstRead bool) error {
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error { return storeFeedFromIn(tx, feedURL, final, feed, now, firstRead) })
}

func storeFeedFromIn(db *gorm.DB, feedURL, final string, feed *gofeed.Feed, now time.Time, firstRead bool) error {
	base, err := url.Parse(final)
	if err != nil {
		return err
	}
	// A fragment-only reference inherits the entire subscription query.
	// Compare documents, not strings: a default port or host case variation
	// otherwise turns the subscription token into a public reply target.
	base.User = nil
	base.RawQuery = ""
	base.Fragment = ""
	// The channel homepage is metadata, not the base URL of the feed.
	homepage := publicFeedLink(feed.Link, feedURL, final)
	authorName := truncateRunes(strings.TrimSpace(activitypub.HTMLToText(feed.Title, 120)), 120)
	if authorName == "" {
		authorName = base.Hostname()
	}
	icon := ""
	if feed.Image != nil {
		icon = publicFeedLink(feed.Image.URL, feedURL, final)
	}
	// An aggregator may remain allowed after one of its publishers is blocked.
	blocks, err := lockRecipientBlocks(db)
	if err != nil {
		return err
	}
	// A block added in flight must not commit validators for a skipped import.
	if blocks.url(feedURL) || blocks.url(final) {
		return errFollowBlocked
	}
	items := feed.Items[:min(len(feed.Items), maxFeedItemsPerFetch)]
	entries, err := feedEntryIdentities(db, base, feedURL, final, items, blocks)
	if err != nil {
		return err
	}
	for i, item := range items {
		identity := entries[i]
		if identity.objectID == "" {
			continue
		}
		link := identity.link
		published := now
		if item.PublishedParsed != nil && item.PublishedParsed.Before(now) {
			published = *item.PublishedParsed
		} else if item.UpdatedParsed != nil && item.UpdatedParsed.Before(now) {
			published = *item.UpdatedParsed
		}
		refreshOnly := !firstRead && published.Before(now.Add(-model.FollowedContentRetention))
		content := item.Content
		if strings.TrimSpace(content) == "" {
			content = item.Description
		}
		content = cutUTF8(content, maxRemotePostHTML)
		entryBase := base
		if parsed, err := url.Parse(link); err == nil && parsed.IsAbs() {
			entryBase = parsed
		}
		content = usercontent.RemoteHTML(model.ResolveHTMLLinks(content, func(raw string) string { return resolveAgainst(entryBase, raw) }, feedURL, final), keepImageAddress)
		author := authorName
		if item.Author != nil && strings.TrimSpace(item.Author.Name) != "" {
			author = truncateRunes(strings.TrimSpace(item.Author.Name), 120)
		}
		post := model.RemotePost{ObjectID: identity.objectID, FeedGUID: identity.guid, FeedSharedLink: identity.shared, FeedDigest: model.FeedDigest(feedURL), FeedHost: model.FeedHost(feedURL), Kind: model.FollowKindFeed, AuthorName: author, AuthorURL: homepage,
			AuthorIcon: icon, URL: link, Title: truncateRunes(strings.TrimSpace(activitypub.HTMLToText(item.Title, 300)), 300),
			Content: content, PublishedAt: published}
		// An inline image suppresses only its own duplicate, not independent enclosures.
		var attachments []remoteAttachment
		images := remotePostImages(post)
		addImage := func(raw, name string) {
			address := publicFeedLink(resolveAgainst(entryBase, raw), feedURL, final)
			if address != "" && !slices.Contains(images, address) {
				images = append(images, address)
				attachments = append(attachments, remoteAttachment{URL: address, Name: name})
			}
		}
		if item.Image != nil {
			addImage(item.Image.URL, item.Image.Title)
		}
		for _, enclosure := range item.Enclosures {
			if len(attachments) >= maxRemoteAttachments {
				break
			}
			if strings.HasPrefix(enclosure.Type, "image/") {
				addImage(enclosure.URL, "")
			}
		}
		post.Attachments = model.EncodeAttachments(attachments)
		// Image-only items still carry content; a subsequent 304 cannot recover them.
		if post.Title == "" && post.Attachments == "" && !strings.Contains(post.Content, "<img ") && strings.TrimSpace(usercontent.RemoteText(post.Content)) == "" {
			continue
		}
		err := saveFeedEntry(db, &post, feedURL, identity.previousIdentity, refreshOnly)
		if errors.Is(err, errForeignObject) {
			// One entry that is not the feed's own leaves the others.
			continue
		}
		if err != nil {
			return err
		}

	}
	return nil
}

func resolveAgainst(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || base == nil {
		return webURLOrEmpty(raw)
	}
	parsed, err := base.Parse(raw)
	if err != nil {
		return ""
	}
	return webURLOrEmpty(parsed.String())
}

func announceKey(id string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(id))) }
