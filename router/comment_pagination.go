package router

import (
	"net/http"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/pagination"
)

const articleDiscussion = `WITH RECURSIVE discussion_articles AS (
 SELECT id, visibility FROM articles WHERE id=?
), ` + model.ArticleDiscussionCTE

// Rank only IDs and dates. Resolve the permalink, total and page in the same
// snapshot, then join the bodies and reply contexts for that window only.
// The LEFT JOIN preserves the count even for an empty or out-of-range page.
func discussionPage(db *gorm.DB, article *model.Article, page, limit int, focus *string) (*pagination.Paginator, error) {
	var rows []struct {
		model.Comment
		Total, Page                                                      int
		EntryID, ParentName, BlogAuthor                                  string
		ParentAccountID, ParentRemoteActor, ParentHandle, VerifiedSource string
		Published                                                        time.Time

		Webmention                         bool
		SourceURL, Permalink, ResponseText string
		AuthorName, AuthorURL, AuthorPhoto string
		RemoteActorID                      string
		TargetCommentID                    *string
	}
	err := db.Raw(articleDiscussion+`, ranked AS (
 SELECT id, webmention, published, (row_number() OVER (ORDER BY published DESC, id DESC, webmention)-1)/? + 1 AS page
 FROM discussion
), requested AS (
 SELECT count(*) AS total, CASE WHEN ?::uuid IS NULL THEN ? ELSE coalesce(min(page) FILTER (WHERE id=?),0) END AS page FROM ranked
)
SELECT c.*, requested.total, requested.page, r.id AS entry_id, r.published, r.webmention,
 coalesce(nullif(author.nickname,''), parent.nickname) AS parent_name, parent.account_id AS parent_account_id,
 parent.remote_author_url AS parent_remote_actor, CASE WHEN NOT author.directory_hidden AND author.disabled_at IS NULL THEN '@' || author.username END AS parent_handle,
 answered.author_name AS blog_author, answered.source AS verified_source,
 w.source AS source_url, w.url AS permalink, w.author_name, w.author_url, w.author_photo,
 w.remote_actor_id, w.content AS response_text, w.target_comment_id
FROM requested LEFT JOIN ranked r ON r.page=requested.page
LEFT JOIN comments c ON NOT r.webmention AND c.id=r.id
LEFT JOIN webmentions w ON r.webmention AND w.id=r.id
LEFT JOIN comments parent ON parent.id=coalesce(c.reply_to,w.target_comment_id)
LEFT JOIN accounts author ON author.id=parent.account_id
LEFT JOIN webmentions answered ON answered.id=c.webmention_id AND answered.remote_actor_id=''
 AND EXISTS (SELECT 1 FROM discussion d WHERE d.webmention AND d.id=answered.id)
ORDER BY r.published DESC,r.id DESC,r.webmention`, article.ID, limit, focus, page, focus).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 || rows[0].Page == 0 {
		return nil, newHTTPError(http.StatusNotFound)
	}
	comments := make([]*model.Comment, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		if r.EntryID == "" {
			continue
		}
		c := &r.Comment
		if r.Webmention {
			c.ID, c.CreatedAt, c.Nickname, c.Content = r.EntryID, r.Published, r.AuthorName, r.ResponseText
			c.ReplyTo, c.Source = r.TargetCommentID, "webmention"
			c.WebmentionReply = &model.Webmention{ID: r.EntryID, Type: "reply", CreatedAt: r.Published,
				Source: r.SourceURL, URL: r.Permalink, AuthorName: r.AuthorName, AuthorURL: r.AuthorURL,
				AuthorPhoto: r.AuthorPhoto, Content: r.ResponseText, RemoteActorID: r.RemoteActorID, TargetCommentID: r.TargetCommentID}
		}
		c.Article, c.ReplyAuthor, c.WebmentionAuthor = article, r.ParentName, r.BlogAuthor
		c.ReplyAccountID, c.ReplyRemoteActor, c.ReplyHandle, c.BlogSource = r.ParentAccountID, r.ParentRemoteActor, r.ParentHandle, r.VerifiedSource
		comments = append(comments, c)
	}
	if err := loadCommentAccountsFrom(db, comments); err != nil {
		return nil, err
	}
	article.Comments = comments
	article.CommentNum = uint(rows[0].Total)
	return pagination.NewPaginator(rows[0].Page, limit, rows[0].Total, &article.Comments), nil
}

func articleComments(writer http.ResponseWriter, req *http.Request, article *model.Article) (*pagination.Paginator, pageNavigation, error) {
	page, err := listPage(queryValue(req, "comment_page"))
	if err != nil {
		return nil, pageNavigation{}, err
	}
	var focus *string
	if thread := queryValue(req, "thread"); thread != "" {
		id, err := uuid.Parse(thread)
		if err != nil {
			return nil, pageNavigation{}, newHTTPError(http.StatusBadRequest)
		}
		if _, err := listPage(queryValue(req, "replies_page")); err != nil {
			return nil, pageNavigation{}, err
		}
		canonical := id.String()
		focus = &canonical
	}
	db := solitudes.System.DB.WithContext(req.Context())
	pg, err := discussionPage(db, article, page, 20, focus)
	if err != nil {
		return nil, pageNavigation{}, err
	}
	if err := loadCommentMentionProfiles(db, article.Comments); err != nil {
		return nil, pageNavigation{}, err
	}
	// A legacy thread identifies a location, not a filter. Carrying it into
	// navigation would force every subsequent jump back to the same page.
	navigation := req.Clone(req.Context())
	values := navigation.URL.Query()
	values.Del("thread")
	values.Del("replies_page")
	navigation.URL.RawQuery = values.Encode()
	return pg, paginatorNavigation(writer, navigation, "comment_page", pg, "comments"), nil
}
