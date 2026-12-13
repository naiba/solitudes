package router

import (
	"errors"
	"fmt"
	"github.com/microcosm-cc/bluemonday"
	"html/template"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

const profilePageSize = 12

func profilePageNumber(writer http.ResponseWriter, httpRequest *http.Request, name string) (int, error) {
	return listPage(queryValue(httpRequest, name))
}

func publicUserProfile(writer http.ResponseWriter, httpRequest *http.Request) error {
	id, err := uuid.Parse(routeParam(httpRequest, "id"))
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	articlePage, err := profilePageNumber(writer, httpRequest, "articles_page")
	if err != nil {
		return err
	}
	commentPage, err := profilePageNumber(writer, httpRequest, "comments_page")
	if err != nil {
		return err
	}
	if wantsActivityJSON(httpRequest) {
		if federated, err := federatedAccountByID(id.String()); err == nil {
			document, err := actorDocument(federated)
			if err != nil {
				return err
			}
			return writeActivityJSON(writer, http.StatusOK, document)
		}
	}
	var account model.Account
	if err := solitudes.System.DB.Select("id, nickname, bio, role, created_at, username, introduction, links, federation_enabled, disabled_at").Take(&account, "id = ?", id.String()).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return fmt.Errorf("load public profile: %w", err)
	}
	var articles []model.Article
	if err := solitudes.System.DB.Select("id, title, slug, created_at, is_book").
		Where("author_id = ? AND visibility = 'public'", account.ID).
		Order("created_at DESC, id DESC").Offset((articlePage - 1) * profilePageSize).
		Limit(profilePageSize + 1).Find(&articles).Error; err != nil {
		return fmt.Errorf("load public articles: %w", err)
	}
	articlesMore := len(articles) > profilePageSize
	if articlesMore {
		articles = articles[:profilePageSize]
	}
	var comments []model.Comment
	if err := solitudes.System.DB.Model(&model.Comment{}).
		Select("comments.id, comments.content, comments.article_id, comments.created_at, comments.version").
		Joins("JOIN articles ON articles.id = comments.article_id").
		Where("comments.account_id = ? AND comments.is_spam = false AND articles.visibility = 'public'", account.ID).
		Where(`NOT EXISTS (
			WITH RECURSIVE ancestors AS (
				SELECT parent.id, parent.reply_to, parent.is_spam FROM comments AS parent WHERE parent.id = comments.reply_to
				UNION ALL
				SELECT parent.id, parent.reply_to, parent.is_spam FROM comments AS parent
				JOIN ancestors ON ancestors.reply_to = parent.id
			)
			SELECT 1 FROM ancestors WHERE ancestors.is_spam = true
		)`).
		Preload("Article", func(db *gorm.DB) *gorm.DB { return db.Select("id, slug, title") }).
		Order("comments.created_at DESC, comments.id DESC").Offset((commentPage - 1) * profilePageSize).
		Limit(profilePageSize + 1).Find(&comments).Error; err != nil {
		return fmt.Errorf("load public comments: %w", err)
	}
	commentsMore := len(comments) > profilePageSize
	if commentsMore {
		comments = comments[:profilePageSize]
	}
	// A bio alone should not make a newly registered, inactive profile
	// indexable. Index the canonical first page only when the account has
	// public activity; pagination remains reachable by links.
	noindex := articlePage > 1 || commentPage > 1 ||
		len(articles) == 0 && len(comments) == 0
	if noindex {
		writer.Header().Set("X-Robots-Tag", "noindex, follow")
	}
	return renderPage(writer, httpRequest, http.StatusOK, "site/user_profile", injectSiteData(writer, httpRequest, viewData{
		"title": account.Nickname, "desc": account.Bio, "profile": account, "noindex": noindex,
		"profile_links": profileLinks(account.Links), "fediverse_handle": fediverseHandleIfFederated(&account),
		// Readers write the introduction: only safe user markup survives.
		"introduction_html": profileIntroductionHTML(&account),
		"articles":          articles, "comments": comments,
		"articles_page": articlePage, "comments_page": commentPage,
		"articles_previous": articlePage > 1, "articles_more": articlesMore,
		"comments_previous": commentPage > 1, "comments_more": commentsMore,
	}))
}

// profileByUsername serves /@username: the actor to ActivityPub clients,
// the personal home page to everyone else.
func profileByUsername(writer http.ResponseWriter, httpRequest *http.Request) error {
	var account model.Account
	if err := solitudes.System.DB.Take(&account, "username = ? AND disabled_at IS NULL", strings.ToLower(routeParam(httpRequest, "username"))).Error; err != nil {
		return page404(writer, httpRequest)
	}
	if wantsActivityJSON(httpRequest) && isFederated(&account) {
		document, err := actorDocument(&account)
		if err != nil {
			return err
		}
		return writeActivityJSON(writer, http.StatusOK, document)
	}
	return redirectResponse(writer, httpRequest, "/users/"+account.ID, http.StatusFound)
}

func fediverseHandleIfFederated(account *model.Account) string {
	if !isFederated(account) {
		return ""
	}
	return fediverseHandle(account)
}

// profileIntroductionHTML renders a profile introduction. Its links are
// direct (rel=me verification and Webmention need the real address) and the
// UGC policy marks them nofollow, because readers write introductions too.
func profileIntroductionHTML(account *model.Account) template.HTML {
	return template.HTML(bluemonday.UGCPolicy().Sanitize(mdRender("profile-"+account.ID, account.Introduction)))
}
