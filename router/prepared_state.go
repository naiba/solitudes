package router

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// preparedState is what an outgoingWork was prepared from: an article (as
// the preparation read it), optionally the set of its comments published
// to the fediverse, and a comment. What a save sends is prepared before
// its transaction (see outgoingWork), so the transaction checks this
// state again, locked (outgoingWork.confirm), before it saves anything.
// Unchecked, a change committed in between went unannounced: an article
// made public meanwhile stayed on other servers once deleted here, a
// comment written while its article was withdrawn was neither withdrawn
// nor sent under the article's new ids, and a hidden comment restored
// meanwhile stayed on other servers once deleted.
//
// It holds the account the work speaks for too (the article's author, a
// comment's writer): paused meanwhile (see syncFederationState), its
// Create went out under a paused account.
//
// The state must be taken no later than the reads the preparation makes:
// a change after it is found, one before it is what the preparation saw.
type preparedState struct {
	replyPost *model.RemotePost
	accountID string
	account   string
	articleID string
	article   string
	// comments is the article's published comment set, when it counts.
	withComments bool
	comments     string
	commentID    string
	comment      string
}

func sameReplyTarget(prepared, locked *model.RemotePost) bool {
	return prepared.Kind == locked.Kind && prepared.ObjectID == locked.ObjectID && prepared.URL == locked.URL
}

// accountState is the state of the account a work speaks for, read now.
func accountState(accountID string) (*preparedState, error) {
	account, err := readPreparedAccount(solitudes.System.DB, accountID, false)
	if err != nil {
		return nil, err
	}
	return &preparedState{accountID: accountID, account: accountFingerprint(account)}, nil
}

// readPreparedAccount reads what decides whether an account may speak in
// the fediverse (see isFederated), share-locked when lock; nil when gone.
func readPreparedAccount(db *gorm.DB, id string, lock bool) (*model.Account, error) {
	if lock {
		db = db.Clauses(clause.Locking{Strength: "SHARE"})
	}
	var account model.Account
	if err := db.Select("id", "role", "username", "disabled_at", "federation_paused_at", "reader_identity", "email_verified_at").Take(&account, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &account, nil
}

// commentWriterState reads the account a comment is written under, whole,
// with its state from the same read: what the comment's activity is built
// from (whether it is a fediverse post) is what is checked again.
func commentWriterState(accountID string) (*model.Account, *preparedState, error) {
	var account model.Account
	if err := solitudes.System.DB.Take(&account, "id = ?", accountID).Error; err != nil {
		return nil, nil, err
	}
	return &account, &preparedState{accountID: accountID, account: accountFingerprint(&account)}, nil
}

func accountFingerprint(account *model.Account) string {
	if account == nil {
		return "gone"
	}
	return fmt.Sprintf("%t %t %s %q %t %t", account.ReaderIdentity, account.EmailVerifiedAt != nil, account.Role, derefOrEmpty(account.Username), account.DisabledAt != nil, account.FederationPausedAt != nil)
}

// errChangedMeanwhile rolls back a save whose prepared state changed
// before it was saved (see preparedState): nothing was saved.
var errChangedMeanwhile = newHTTPError(http.StatusConflict, "it was changed by another request meanwhile; nothing was saved, try again")

// The lock order. A transaction that locks rows of several of these
// tables locks them in this order: the redirect rules (lockRedirectRules,
// taken first by the article saves and deletions that change addresses),
// accounts, articles, comments (lockComment), then confirmation links
// (email_actions). OIDC transactions lock accounts (lockOIDCAccounts),
// then the client (lockOIDCClient), then its requests and grants. Two
// transactions locking the same
// rows in opposite orders each waited for the other: PostgreSQL aborted
// one (40P01), and a member's comment failed, an inbox answered 503 or a
// valid confirmation link was reported expired. Writing a comment takes
// its article's lock too (its foreign key, the article's count), so a
// comment is never locked before its article.
var lockForUpdate = clause.Locking{Strength: "UPDATE"}

// lockComment locks a comment after its article (see the lock order) and
// reads columns (with id and article_id) from it; gorm.ErrRecordNotFound
// when it is gone. A comment's article never changes, so it is read first
// without a lock.
func lockComment(tx *gorm.DB, id string, columns ...string) (model.Comment, error) {
	var located model.Comment
	if err := tx.Select("id", "article_id").Take(&located, "id = ?", id).Error; err != nil {
		return located, err
	}
	if located.ArticleID != nil {
		if _, err := readPreparedArticle(tx, *located.ArticleID, true); err != nil {
			return located, err
		}
	}
	var comment model.Comment
	err := tx.Clauses(lockForUpdate).Select(append([]string{"id", "article_id"}, columns...)).Take(&comment, "id = ?", id).Error
	return comment, err
}

// articleState is the state of an article as read (article holds the
// columns preparedArticle names), with its published comments when the
// save withdraws or sends them again (withComments), read now.
func articleState(article *model.Article, withComments bool) (*preparedState, error) {
	state := &preparedState{articleID: article.ID, article: articleFingerprint(article), withComments: withComments}
	if article.AuthorID != nil {
		author, err := accountState(*article.AuthorID)
		if err != nil {
			return nil, err
		}
		state.accountID, state.account = author.accountID, author.account
	}
	if withComments {
		comments, err := publishedCommentSet(solitudes.System.DB, article.ID)
		if err != nil {
			return nil, err
		}
		state.comments = comments
	}
	return state, nil
}

// commentState is the state of a comment as read, with its article's
// (read here, when it has one): what the comment's activity is built from.
func commentState(comment *model.Comment) (*preparedState, error) {
	state := &preparedState{commentID: comment.ID, comment: commentFingerprint(comment)}
	if comment.ArticleID != nil {
		article, err := readPreparedArticle(solitudes.System.DB, *comment.ArticleID, false)
		if err != nil {
			return nil, err
		}
		state.articleID, state.article = *comment.ArticleID, articleFingerprint(article)
	}
	return state, nil
}

// preparedArticleColumns are the columns of an article its activities and
// its comments' activities depend on. The tags are among them: changed by
// a rename (retag) or a save meanwhile, an Update went out with the tags
// as they were before, and an editor's save wrote a renamed tag back.
var preparedArticleColumns = []string{"id", "visibility", "federation_generation", "slug", "version", "updated_at", "author_id", "template_id", "object_type", "tags", "disable_comment", "pinned"}

// readPreparedArticle reads an article's prepared columns, locked when
// lock; nil when it is gone.
func readPreparedArticle(db *gorm.DB, id string, lock bool) (*model.Article, error) {
	if lock {
		db = db.Clauses(lockForUpdate)
	}
	var article model.Article
	if err := db.Select(preparedArticleColumns).Take(&article, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &article, nil
}

func articleFingerprint(article *model.Article) string {
	if article == nil {
		return "gone"
	}
	author := ""
	if article.AuthorID != nil {
		author = *article.AuthorID
	}
	return fmt.Sprintf("%t %t %d %q %d %d %s %d %q %q", article.Pinned, article.Public(), article.FederationGeneration, article.Slug, article.Version, article.UpdatedAt.UnixMicro(), author,
		article.TemplateID, article.ObjectType, []string(article.Tags))
}

func commentFingerprint(comment *model.Comment) string {
	if comment == nil {
		return "gone"
	}
	replyTo := ""
	if comment.ReplyTo != nil {
		replyTo = *comment.ReplyTo
	}
	// A hide and restore can leave the same visibility but a new object URI.
	// A block can narrow either audience after a restore was prepared.
	return fmt.Sprintf("%t %s %d %q %q", comment.IsSpam, replyTo, comment.FederationGeneration, comment.DirectTo, comment.PrivateTo)
}

// A removed remote ancestor promotes its children without changing their
// generation or the article's edit time. Snapshot the tree, including hidden
// ancestors that determine which members' comments may be published.
func publishedCommentSet(db *gorm.DB, articleID string) (string, error) {
	var ids []string
	if err := db.Model(&model.Comment{}).Where("article_id = ?", articleID).
		Order("id").Pluck("concat_ws(':', id, coalesce(reply_to::text,''), federation_generation, is_spam, held_while_closed, private, coalesce(account_id::text,''))", &ids).Error; err != nil {
		return "", err
	}
	return strings.Join(ids, ","), nil
}

// dependsOn records the states work was prepared from; nil adds nothing.
func (w *outgoingWork) dependsOn(states ...*preparedState) {
	for _, state := range states {
		if state != nil {
			w.states = append(w.states, state)
		}
	}
}

// confirm locks the rows work was prepared from and checks they are as
// they were read, errChangedMeanwhile when not. It runs first in the
// save's transaction. Articles are locked before comments, everywhere:
// locked in either order, two saves waited for each other.
func (w *outgoingWork) confirm(tx *gorm.DB) error {
	// Accounts first (see the lock order), in the order of their ids.
	var accounts []*preparedState
	for _, state := range w.states {
		if state.accountID != "" {
			accounts = append(accounts, state)
		}
	}
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].accountID < accounts[j].accountID })
	for _, state := range accounts {
		account, err := readPreparedAccount(tx, state.accountID, true)
		if err != nil {
			return err
		}
		if accountFingerprint(account) != state.account {
			return errChangedMeanwhile
		}
	}
	for _, state := range w.states {
		if state.articleID == "" {
			continue
		}
		article, err := readPreparedArticle(tx, state.articleID, true)
		if err != nil {
			return err
		}
		if articleFingerprint(article) != state.article {
			return errChangedMeanwhile
		}
		if state.withComments {
			// The article's lock holds new comments back (their foreign
			// key waits for it), and hiding, restoring or deleting one
			// takes it first (see commentState).
			comments, err := publishedCommentSet(tx, state.articleID)
			if err != nil {
				return err
			}
			if comments != state.comments {
				return errChangedMeanwhile
			}
		}
	}
	// As on new submissions, a restored reply cannot requeue an address
	// already scrubbed from the feed and both outgoing queues.
	for _, state := range w.states {
		if post := state.replyPost; post != nil {
			var locked model.RemotePost
			if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("kind,object_id,url").Take(&locked, "id=?", post.ID).Error; err != nil {
				return err
			}
			if !sameReplyTarget(post, &locked) {
				return errChangedMeanwhile
			}
		}
	}
	for _, state := range w.states {
		if state.commentID == "" {
			continue
		}
		comment, err := lockComment(tx, state.commentID, "is_spam", "reply_to", "federation_generation", "direct_to", "private_to")
		current := &comment
		if errors.Is(err, gorm.ErrRecordNotFound) {
			current = nil
		} else if err != nil {
			return err
		}
		if commentFingerprint(current) != state.comment {
			return errChangedMeanwhile
		}
	}
	if w.checkAncestors != nil {
		if err := w.checkAncestors(tx); err != nil {
			return err
		}
	}
	w.confirmed = true
	return nil
}

// untilUnchanged runs attempt, which prepares a save and makes it, again
// while what it was prepared from changed meanwhile (errChangedMeanwhile),
// three times at most: prepared again, it sends what the new state calls
// for.
func untilUnchanged(attempt func() error) error {
	var err error
	for range 3 {
		if err = attempt(); !errors.Is(err, errChangedMeanwhile) {
			return err
		}
	}
	return err
}
