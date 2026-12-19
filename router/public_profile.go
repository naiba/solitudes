package router

import (
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/usercontent"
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
	if err := solitudes.System.DB.Select(publicProfileColumns).Take(&account, "id = ? AND disabled_at IS NULL", id.String()).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return fmt.Errorf("load public profile: %w", err)
	}
	// /@username is the canonical address once an account has a username.
	if path := profilePath(&account); path != "/users/"+account.ID {
		if httpRequest.URL.RawQuery != "" {
			path += "?" + httpRequest.URL.RawQuery
		}
		// The handle can be released and assigned to a different account.
		writer.Header().Set("Cache-Control", "private, no-store")
		return redirectResponse(writer, httpRequest, path, http.StatusFound)
	}
	return renderPublicProfile(writer, httpRequest, account, articlePage, commentPage)
}

const publicProfileColumns = "id, nickname, bio, role, created_at, username, links, federation_paused_at, disabled_at"

func renderPublicProfile(writer http.ResponseWriter, httpRequest *http.Request, account model.Account, articlePage, commentPage int) error {
	handle := fediverseHandleIfFederated(&account)
	var followerCount string
	if handle != "" {
		// A missing count must not read as zero or hide the public profile.
		if count, err := fediverseFollowerCount(httpRequest.Context(), account.ID); err != nil {
			log.Printf("count profile followers: %v", err)
		} else {
			followerCount = strconv.FormatInt(count, 10)
		}
	}
	publicArticles := solitudes.System.DB.Model(&model.Article{}).Where("author_id = ? AND visibility = 'public'", account.ID)
	var articleTotal int64
	if err := publicArticles.Session(&gorm.Session{}).Count(&articleTotal).Error; err != nil {
		return fmt.Errorf("count public articles: %w", err)
	}
	var articles []model.Article
	if err := publicArticles.Session(&gorm.Session{}).Select("id, title, slug, created_at, is_book").
		Order("created_at DESC, id DESC").Offset((articlePage - 1) * profilePageSize).
		Limit(profilePageSize).Find(&articles).Error; err != nil {
		return fmt.Errorf("load public articles: %w", err)
	}
	// Comments on public articles, and replies to posts of other sites
	// (shown on their own reply pages).
	publicComments := solitudes.System.DB.Model(&model.Comment{}).
		Joins("LEFT JOIN articles ON articles.id = comments.article_id").
		Where("comments.account_id = ? AND comments.is_spam = false AND NOT comments.held_while_closed AND NOT comments.private AND (articles.visibility = 'public' OR comments.remote_post_id IS NOT NULL)", account.ID).
		Where("NOT " + hiddenPostBranch("comments.remote_post_id")).
		Where(`NOT EXISTS (
			WITH RECURSIVE ancestors AS (
				SELECT parent.id, parent.reply_to, parent.is_spam OR parent.private OR parent.held_while_closed AS hidden FROM comments AS parent WHERE parent.id = comments.reply_to
				UNION ALL
				SELECT parent.id, parent.reply_to, parent.is_spam OR parent.private OR parent.held_while_closed AS hidden FROM comments AS parent
				JOIN ancestors ON ancestors.reply_to = parent.id
			)
			SELECT 1 FROM ancestors WHERE ancestors.hidden
		)`)
	var commentTotal int64
	if err := publicComments.Session(&gorm.Session{}).Count(&commentTotal).Error; err != nil {
		return fmt.Errorf("count public comments: %w", err)
	}
	var comments []model.Comment
	if err := publicComments.Session(&gorm.Session{}).
		Select("comments.id, comments.content, comments.markdown, comments.article_id, comments.remote_post_id, comments.created_at, comments.version").
		Preload("Article", func(db *gorm.DB) *gorm.DB { return db.Select("id, slug, title") }).
		Preload("RemotePost", func(db *gorm.DB) *gorm.DB { return db.Select("id, kind, url, title, author_name, author_handle") }).
		Order("comments.created_at DESC, comments.id DESC").Offset((commentPage - 1) * profilePageSize).
		Limit(profilePageSize).Find(&comments).Error; err != nil {
		return fmt.Errorf("load public comments: %w", err)
	}
	// A bio alone should not make a newly registered, inactive profile
	// indexable. Index the canonical first page only when the account has
	// public activity; pagination remains reachable by links.
	noindex := articlePage > 1 || commentPage > 1 ||
		len(articles) == 0 && len(comments) == 0
	if noindex {
		writer.Header().Set("X-Robots-Tag", "noindex, follow")
	}
	// The owner (only) is told when other servers did not take their
	// content; the page is then private to them.
	var problems deliveryProblems
	if viewer := currentAccount(writer, httpRequest); viewer != nil && viewer.ID == account.ID {
		loaded, err := loadDeliveryProblems(account.ID)
		if err != nil {
			return err
		}
		problems = loaded
		writer.Header().Set("Cache-Control", "private, no-store")
	}
	return renderPage(writer, httpRequest, http.StatusOK, "site/user_profile", injectSiteData(writer, httpRequest, viewData{
		"delivery_problems": problems,
		"title":             account.Nickname, "desc": usercontent.IntroductionSummary(account.Bio, 160), "profile": account, "noindex": noindex,
		"profile_links": profileLinks(account.Links), "fediverse_handle": handle, "follower_count": followerCount,
		// Readers write the introduction: only safe user markup survives.
		"introduction_html": profileIntroductionHTML(&account),
		"articles":          articles, "comments": comments,
		"articles_navigation": countedNavigation(writer, httpRequest, "articles_page", articlePage, articleTotal, profilePageSize, ""),
		"comments_navigation": countedNavigation(writer, httpRequest, "comments_page", commentPage, commentTotal, profilePageSize, ""),
	}))
}

// profileByUsername serves /@username: the actor to ActivityPub clients,
// the personal home page to everyone else.
func profileByUsername(writer http.ResponseWriter, httpRequest *http.Request) error {
	var account model.Account
	if err := solitudes.System.DB.Select(publicProfileColumns).Take(&account, "username = ? AND disabled_at IS NULL", strings.ToLower(routeParam(httpRequest, "username"))).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load public profile: %w", err)
		}
		return page404(writer, httpRequest)
	}
	if wantsActivityJSON(httpRequest) && isFederated(&account) {
		document, err := actorDocument(&account)
		if err != nil {
			return err
		}
		return writeActivityJSON(writer, http.StatusOK, document)
	}
	articlePage, err := profilePageNumber(writer, httpRequest, "articles_page")
	if err != nil {
		return err
	}
	commentPage, err := profilePageNumber(writer, httpRequest, "comments_page")
	if err != nil {
		return err
	}
	return renderPublicProfile(writer, httpRequest, account, articlePage, commentPage)
}

// profilePath is an account's public page: /@username when it has one,
// /users/{id} otherwise. A disabled account keeps the id address, because
// /@username does not serve disabled accounts.
func profilePath(account *model.Account) string {
	if account == nil || account.ID == "" {
		return ""
	}
	if account.Username != nil && *account.Username != "" && account.DisabledAt == nil {
		return "/@" + *account.Username
	}
	return "/users/" + account.ID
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
	return template.HTML(usercontent.IntroductionHTML(account.Bio, proxiedImageURL))
}

// profilePathOf is the template form of profilePath for the account values
// templates hold.
func profilePathOf(value any) string {
	switch account := value.(type) {
	case model.Account:
		return profilePath(&account)
	case *model.Account:
		return profilePath(account)
	case readerCircleMember:
		return profilePath(&model.Account{ID: account.ID, Username: account.Username})
	case *readerCircleMember:
		return profilePath(&model.Account{ID: account.ID, Username: account.Username})
	// Recent comments and reader-circle events come from queries that keep
	// only enabled accounts, so the username alone decides the address.
	case publicComment:
		return profilePath(&model.Account{ID: account.AccountID, Username: account.Username})
	case readerCircleActivity:
		return profilePath(&model.Account{ID: account.AccountID, Username: account.Username})
	}
	return ""
}
