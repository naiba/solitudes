package router

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/naiba/solitudes/pkg/akismet"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
)

// commentForm carries no author fields: the author is always the signed-in
// account.
type commentForm struct {
	WebmentionID *string `json:"webmention_id" validate:"omitempty,uuid4"`
	ReplyTo      *string `json:"reply_to" validate:"omitempty,uuid4"`
	Content      string  `json:"content" validate:"required" gorm:"text"`
	Slug         string  `json:"slug" validate:"required" gorm:"index"`
	Version      uint    `json:"version" validate:"required"`
}

func commentHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	// Guest commenting was removed: only accounts comment, so every comment
	// has an author who can be moderated, notified and federated.
	if account == nil {
		return newHTTPError(http.StatusUnauthorized, "sign in to comment")
	}

	var cf commentForm
	if err := decodeRequestBody(httpRequest, &cf); err != nil {
		return fmt.Errorf("failed to parse comment form: %w", err)
	}
	if err := validator.StructCtx(httpRequest.Context(), &cf); err != nil {
		return fmt.Errorf("comment form validation failed: %w", err)
	}

	if cf.WebmentionID != nil && cf.ReplyTo != nil {
		return newHTTPError(http.StatusBadRequest, "choose one reply target")
	}
	article, err := verifyArticle(account, &cf)
	if err != nil {
		return fmt.Errorf("article verification failed: %w", err)
	}

	commentType, replyTo, err := getCommentType(&cf, article.ID)
	if err != nil {
		return fmt.Errorf("failed to determine comment type: %w", err)
	}

	var cm model.Comment
	if err := fillCommentEntry(account, &cm, &cf, article); err != nil {
		return err
	}
	// Akismet's spam and ham reports (submitAkismetFeedback) need them.
	// They were set for guests only; with guests gone, no comment had them.
	cm.IP, cm.UserAgent = requestIP(httpRequest), httpRequest.UserAgent()

	// Saved with its activity for the fediverse, or not at all (see
	// saveAndSend): its id and time are set first, as the activity names
	// them. The form keeps the text when the request fails.
	cm.ID, cm.CreatedAt = uuid.NewString(), time.Now()
	attempt := 0
	err = untilUnchanged(func() error {
		// The article changed meanwhile (made private, published again
		// under new ids): read again, the comment goes where it is now.
		// It is read again by its id: read by slug, a slug moved to another
		// article meanwhile gave that article, and the comment, saved on the
		// first one (cm.ArticleID), went out answering the other.
		// The writer is read again with its state (see preparedState): a
		// comment saved while its writer was being paused went out under
		// the paused account.
		writer, writerState, err := commentWriterState(account.ID)
		if err != nil {
			log.Printf("comment on %s not sent: %v", article.ID, err)
			return errNotSent
		}
		// Access and the spam exemption must use the same role as the
		// transaction fingerprint, including on a retry after demotion.
		if writer.DisabledAt != nil {
			return newHTTPError(http.StatusForbidden)
		}
		if attempt++; attempt > 1 {
			if commentType, replyTo, err = getCommentType(&cf, *cm.ArticleID); err != nil {
				return err
			}
			if article, err = verifyArticleAgain(writer, &cf, *cm.ArticleID); err != nil {
				return err
			}
		} else if err := checkCommentable(writer, &cf, article); err != nil {
			return err
		}
		cm.Account, cm.Nickname, cm.Email = writer, writer.Nickname, writer.Email
		isSpam := false
		// akismet anti spam
		if solitudes.System.Config().Akismet != "" && !writer.Role.IsAdmin() {
			isSpam, err = akismet.Check(&akismet.Comment{
				Blog:               "https://" + solitudes.System.Config().Site.Domain, // required
				UserIP:             requestIP(httpRequest),                             // required
				UserAgent:          string(httpRequest.UserAgent()),                    // required
				CommentType:        commentType,
				Referrer:           string(httpRequest.Referer()),
				Permalink:          "https://" + solitudes.System.Config().Site.Domain + siteurl.ArticlePath(cf.Slug),
				CommentAuthor:      writer.Nickname,
				CommentAuthorEmail: writer.Email,
				CommentContent:     cf.Content,
			}, solitudes.System.Config().Akismet)
			if err != nil {
				// Unchecked, the comment waits for review like other text that
				// could not be checked. Failing the request lost the comment:
				// with no outgoing proxy set, every reader's comment was a 500.
				log.Printf("akismet check of a comment: %v", err)
				isSpam = true
			}
		}

		cm.IsSpam = isSpam
		// The comment's activity is built from the article as read here,
		// checked again, locked, when the comment is saved (see
		// preparedState): read before, then changed, the comment went out
		// answering ids the article no longer had, or left behind when the
		// article was withdrawn.
		state, err := articleState(article, false)
		if err != nil {
			log.Printf("comment on %s not sent: %v", article.ID, err)
			return errNotSent
		}
		// A later promotion or site-wide re-enable must never publish a
		// local reply retroactively. Recompute the decision on each retry.
		cm.ReaderReply, cm.LocalOnly = false, false
		if article.AuthorID != nil && (isReaderActor(writer) && federatesAsArticle(article) || strings.Contains(cm.Content, "@")) {
			if err := solitudes.System.DB.Take(&article.Author, "id=?", *article.AuthorID).Error; err != nil {
				return err
			}
		}
		if writer.Role == model.RoleUser {
			if isReaderActor(writer) && federatesAsArticle(article) && article.AuthorID != nil {
				cm.ReaderReply = isFederated(&article.Author) && article.Author.FederationPausedAt == nil
			}
			cm.LocalOnly = !cm.ReaderReply
		}
		if err := prepareCommentMentions(httpRequest.Context(), &cm, article); err != nil {
			return err
		}
		work := &outgoingWork{}
		work.dependsOn(writerState, state)
		if !cm.IsSpam {
			prepared, err := commentDelivery(&cm, article, "Create")
			if err != nil {
				log.Printf("comment on %s not sent: %v", article.ID, err)
				return errNotSent
			}
			work.deliver(prepared)
		}
		if cm.WebmentionID != nil && !cm.IsSpam {
			work.notify(func(tx *gorm.DB) error {
				return syncWebmentionReplies(tx, "comments.id=?", cm.ID, true)
			})
		}
		err = saveAndSend(work, func(tx *gorm.DB) error {
			// A hide and restore leaves the parent visible under a different URI.
			if ok, err := acceptsReplyToParent(tx, &cm, replyTo); err != nil {
				return err
			} else if !ok {
				return gorm.ErrRecordNotFound
			}
			if cm.WebmentionID != nil {
				if err := checkWebmentionReply(tx, &cm); err != nil {
					return err
				}
			}
			if cm.ReaderReply {
				if err := chargeOutgoing(tx, writer, 1); err != nil {
					return err
				}
			}
			if err := tx.Omit("Account").Create(&cm).Error; err != nil {
				return fmt.Errorf("failed to save comment: %w", err)
			}

			if cm.CountsTowardArticle() {
				if err := tx.Model(&model.Article{}).
					Where("id = ?", cm.ArticleID).
					UpdateColumn("comment_num", gorm.Expr("comment_num + ?", 1)).Error; err != nil {
					return fmt.Errorf("failed to update article comment count: %w", err)
				}
			}

			return refreshArticleWebmentions(tx, article, &cm)
		})
		if errors.Is(err, errOutgoingLimit) {
			return newHTTPError(http.StatusTooManyRequests, translatedOr(httpRequest, "reader_interaction_limit", "Comment limit reached."))
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		if err != nil && !errors.Is(err, errChangedMeanwhile) {
			log.Printf("comment on %s not saved: %v", article.ID, err)
			return errNotSent
		}
		return err
	})
	if err != nil {
		return err
	}
	if cm.IsSpam {
		return writeJSON(writer, http.StatusOK, viewData{"pending": true})
	}

	// Return only the new identifier, so paginated clients can navigate to the
	// posted comment without echoing email, IP or notification tracking data.
	return writeJSON(writer, http.StatusOK, viewData{"id": cm.ID})
}

func generateTrackingToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// verifyArticle returns the article a comment may be posted to, whole: the
// comment's activity is built from it. Read with a few columns, it had no
// generation, and a comment on an article published again went out under
// the ids of generation 0 (see articleObjectIDOf).
func verifyArticle(account *model.Account, cf *commentForm) (*model.Article, error) {
	var article model.Article
	if err := solitudes.System.DB.Order("created_at DESC").Take(&article, "slug = ?", cf.Slug).Error; err != nil {
		return nil, fmt.Errorf("failed to fetch article: %w", err)
	}
	if err := checkCommentable(account, cf, &article); err != nil {
		return nil, err
	}
	return &article, nil
}

// verifyArticleAgain reads the article a comment is being saved on again,
// by its id (see commentHandler), and checks it still takes the comment.
func verifyArticleAgain(account *model.Account, cf *commentForm, id string) (*model.Article, error) {
	var article model.Article
	if err := solitudes.System.DB.Take(&article, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, newHTTPError(http.StatusNotFound)
		}
		return nil, fmt.Errorf("failed to fetch article: %w", err)
	}
	if err := checkCommentable(account, cf, &article); err != nil {
		return nil, err
	}
	return &article, nil
}

// checkCommentable checks an article takes a comment from account.
func checkCommentable(account *model.Account, cf *commentForm, article *model.Article) error {
	if cf.Version > article.Version || cf.Version == 0 {
		return errors.New("invalid article version")
	}
	if cf.WebmentionID != nil && (!webmentionEnabled() || !article.Public() || cf.Version != article.Version) {
		return newHTTPError(http.StatusNotFound)
	}
	if !canReadArticle(account, article) {
		return newHTTPError(http.StatusNotFound)
	}
	// The templates hide the comment form when comments are disabled, but the
	// endpoint is reachable without the form. Enforce the setting here, after
	// the visibility check so a hidden article is not revealed by a 403.
	if article.DisableComment {
		return newHTTPError(http.StatusForbidden, "comments are disabled for this article")
	}
	return nil
}

func getCommentType(cf *commentForm, articleID string) (string, *model.Comment, error) {
	if cf.ReplyTo != nil {
		var innerReplyTo model.Comment
		if err := visibleComments(solitudes.System.DB).Preload("Account", publicCommentAuthor).Take(&innerReplyTo, "id = ? AND article_id = ?", cf.ReplyTo, articleID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return "", nil, newHTTPError(http.StatusNotFound)
			}
			return "", nil, fmt.Errorf("failed to find parent comment: %w", err)
		}
		if ok, err := visibleCommentAncestors(solitudes.System.DB, &innerReplyTo); err != nil {
			return "", nil, err
		} else if !ok || innerReplyTo.Private {
			return "", nil, newHTTPError(http.StatusNotFound)
		}
		return "reply", &innerReplyTo, nil
	}
	if cf.WebmentionID != nil {
		return "reply", nil, nil
	}
	return "comment", nil, nil
}

func fillCommentEntry(account *model.Account, cm *model.Comment, cf *commentForm, article *model.Article) error {
	cm.ReplyTo, cm.WebmentionID = cf.ReplyTo, cf.WebmentionID
	cm.Content = cf.Content
	cm.Markdown = true
	cm.ArticleID = &article.ID
	token, err := generateTrackingToken()
	if err != nil {
		return fmt.Errorf("failed to generate tracking token: %w", err)
	}
	cm.EmailTrackingToken = &token
	cm.AccountID = &account.ID
	cm.Account = account
	cm.Nickname = account.Nickname
	cm.Email = account.Email
	cm.Version = cf.Version
	return nil
}

// visibleComments hides spam and remote replies that arrived while comments
// were closed; those stay stored and appear again once comments reopen.
func visibleComments(db *gorm.DB) *gorm.DB {
	return db.Where("is_spam = ? AND held_while_closed = ?", false, false)
}

func publicCommentAuthor(db *gorm.DB) *gorm.DB {
	return db.Select("id, nickname, role, username, disabled_at, directory_hidden")
}

func loadCommentAccounts(comments []*model.Comment) error {
	return loadCommentAccountsFrom(solitudes.System.DB, comments)
}

func loadCommentAccountsFrom(db *gorm.DB, comments []*model.Comment) error {
	ids := make([]string, 0, len(comments))
	for _, cm := range comments {
		if cm.AccountID != nil {
			ids = append(ids, *cm.AccountID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var accounts []model.Account
	if err := publicCommentAuthor(db).Where("id IN ?", ids).Find(&accounts).Error; err != nil {
		return err
	}
	byID := make(map[string]*model.Account, len(accounts))
	for i := range accounts {
		byID[accounts[i].ID] = &accounts[i]
	}
	for _, cm := range comments {
		if cm.AccountID != nil {
			cm.Account = byID[*cm.AccountID]
		}
	}
	return nil
}

// commentAuthorIsRecipient 判断新评论的作者是不是被回复的那个账号（自己回复自己不发通知）。
// 必须比较账号而不是邮箱：游客的邮箱是表单里随便填的，填上被回复者的邮箱
// 就能让对方收不到这条回复的通知。
func commentAuthorIsRecipient(comment, recipient *model.Comment) bool {
	return comment.AccountID != nil && recipient.AccountID != nil && *comment.AccountID == *recipient.AccountID
}

// replyNotificationRecipient returns the parent comment addressed to the
// verified email of the account that wrote it, or nil when nobody may be
// notified. A guest's address is whatever was typed into the form: mailing it
// let anyone use the site to send their own text to arbitrary people. The
// address stored with the comment is not used either, it can be outdated.
func replyNotificationRecipient(replyTo *model.Comment) (*model.Comment, error) {
	if replyTo == nil || replyTo.AccountID == nil {
		return nil, nil
	}
	if replyTo.ArticleID != nil {
		var n int64
		if err := solitudes.System.DB.Model(&model.ArticleAction{}).Where("account_id=? AND article_id=? AND kind='mute'", *replyTo.AccountID, *replyTo.ArticleID).Count(&n).Error; err != nil || n != 0 {
			return nil, err
		}
	}
	var author model.Account
	if err := solitudes.System.DB.Select("email").
		Where("id = ? AND email_verified_at IS NOT NULL AND disabled_at IS NULL", *replyTo.AccountID).
		Take(&author).Error; err != nil || author.Email == "" {
		return nil, err
	}
	recipient := *replyTo
	recipient.Email = author.Email
	return &recipient, nil
}
