package router

import (
	"errors"
	"fmt"
	"html/template"
	"net/http"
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
		if federated, err := actorAccountByID(id.String()); err == nil {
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
		// The current handle may change again.
		writer.Header().Set("Cache-Control", "private, no-store")
		return redirectResponse(writer, httpRequest, path, http.StatusFound)
	}
	return renderPublicProfile(writer, httpRequest, account, articlePage, commentPage)
}

const publicProfileColumns = "id, nickname, bio, role, created_at, email_verified_at, reader_identity, username, links, federation_paused_at, disabled_at, directory_hidden, approve_followers, public_follows, aliases, moved_to"

func renderPublicProfile(writer http.ResponseWriter, httpRequest *http.Request, account model.Account, articlePage, commentPage int) error {
	connections, err := loadProfileConnections(writer, httpRequest, &account)
	if err != nil {
		return err
	}
	if connections != nil && connections.Tab != "" {
		writer.Header().Set("Cache-Control", "private, no-store")
		writer.Header().Set("X-Robots-Tag", "noindex, follow")
		return renderPage(writer, httpRequest, http.StatusOK, "site/user_profile", injectSiteData(writer, httpRequest, viewData{
			"title": account.Nickname, "profile": account, "connections": connections, "noindex": true,
		}))
	}
	publicArticles := solitudes.System.DB.Model(&model.Article{}).Where("author_id = ? AND visibility = 'public'", account.ID)
	var articleTotal int64
	var nav pageNavigation
	media := routeParam(httpRequest, "filter") == "media"
	var articles []model.Article
	if media {
		if !account.Role.CanPublish() {
			return newHTTPError(404)
		}
		batch, err := publicMediaArticles(publicArticles.Where("template_id=?", solitudes.ArticleTemplateID), (articlePage-1)*profilePageSize, profilePageSize+1)
		if err != nil {
			return err
		}
		nav = pageNavigationFor(writer, httpRequest, "articles_page", articlePage, len(batch) > profilePageSize, "")
		articles = batch[:min(len(batch), profilePageSize)]
	} else {
		if err := publicArticles.Session(&gorm.Session{}).Count(&articleTotal).Error; err != nil {
			return fmt.Errorf("count public articles: %w", err)
		}
		if err := publicArticles.Session(&gorm.Session{}).Select("id, title, slug, created_at, is_book, pinned, template_id, generated_note_title").
			Order("pinned DESC,created_at DESC, id DESC").Offset((articlePage - 1) * profilePageSize).
			Limit(profilePageSize).Find(&articles).Error; err != nil {
			return fmt.Errorf("load public articles: %w", err)
		}
		nav = countedNavigation(writer, httpRequest, "articles_page", articlePage, articleTotal, profilePageSize, "")
	}
	// Comments on public articles, and replies to posts of other sites
	// (shown on their own reply pages).
	publicComments := publicProfileComments(solitudes.System.DB, account.ID)
	var commentTotal int64
	if err := publicComments.Session(&gorm.Session{}).Count(&commentTotal).Error; err != nil {
		return fmt.Errorf("count public comments: %w", err)
	}
	var comments []model.Comment
	if err := publicComments.Session(&gorm.Session{}).
		Select("comments.id, comments.content, comments.markdown, comments.source, comments.remote_emojis, comments.mention_targets, comments.article_id, comments.remote_post_id, comments.created_at, comments.version").
		Preload("Article", func(db *gorm.DB) *gorm.DB { return db.Select("id, slug, title, generated_note_title") }).
		Preload("RemotePost", func(db *gorm.DB) *gorm.DB { return db.Select("id, kind, url, title, author_name, author_handle") }).
		Order("comments.created_at DESC, comments.id DESC").Offset((commentPage - 1) * profilePageSize).
		Limit(profilePageSize).Find(&comments).Error; err != nil {
		return fmt.Errorf("load public comments: %w", err)
	}
	if err := loadCommentListMentions(solitudes.System.DB.WithContext(httpRequest.Context()), comments); err != nil {
		return err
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
		"profile_links": profileLinks(account.Links), "fediverse_handle": fediverseHandleIfFederated(&account), "connections": connections,
		// Readers write the introduction: only safe user markup survives.
		"introduction_html": profileIntroductionHTML(&account),
		"articles":          articles, "comments": comments,
		"articles_navigation": nav, "media_tab": media, "article_template": solitudes.ArticleTemplateID,
		"comments_navigation": countedNavigation(writer, httpRequest, "comments_page", commentPage, commentTotal, profilePageSize, ""),
	}))
}

func accountByHandle(db *gorm.DB, a *model.Account, name string) error {
	name = strings.ToLower(name)
	return db.Where("username = ? OR ?=ANY(previous_usernames)", name, name).Take(a).Error
}

// profileByUsername serves /@username: the actor to ActivityPub clients,
// the personal home page to everyone else.
func profileByUsername(writer http.ResponseWriter, httpRequest *http.Request) error {
	if f := subscriptionFor(httpRequest); f.Format != "" {
		return readSubscription(writer, httpRequest, f)
	}
	var account model.Account
	if err := accountByHandle(solitudes.System.DB.Select(publicProfileColumns).Where("disabled_at IS NULL"), &account, routeParam(httpRequest, "username")); err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load public profile: %w", err)
		}
		return page404(writer, httpRequest)
	}
	if wantsActivityJSON(httpRequest) && hasFederatedIdentity(&account) {
		document, err := actorDocument(&account)
		if err != nil {
			return err
		}
		return writeActivityJSON(writer, http.StatusOK, document)
	}
	if strings.ToLower(routeParam(httpRequest, "username")) != derefOrEmpty(account.Username) {
		path := profilePath(&account)
		if httpRequest.URL.RawQuery != "" {
			path += "?" + httpRequest.URL.RawQuery
		}
		writer.Header().Set("Cache-Control", "private, no-store")
		return redirectResponse(writer, httpRequest, path, http.StatusFound)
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

const hiddenComment = "parent.is_spam OR parent.private OR parent.held_while_closed"

// A hidden parent hides its entire thread in profiles, feeds and reader
// statistics. UNION also stops recursion if imported replies form a cycle.
const publicCommentCondition = `NOT comments.is_spam AND NOT comments.held_while_closed AND NOT comments.private
    AND (comments.reply_to IS NULL OR NOT EXISTS (
        WITH RECURSIVE ancestors AS (
            SELECT parent.id, parent.reply_to, ` + hiddenComment + ` AS hidden
            FROM comments AS parent WHERE parent.id = comments.reply_to
            UNION
            SELECT parent.id, parent.reply_to, ` + hiddenComment + `
            FROM comments AS parent JOIN ancestors ON ancestors.reply_to = parent.id
        )
        SELECT 1 FROM ancestors WHERE ancestors.hidden
    ))`

func publicCommentRows(db *gorm.DB) *gorm.DB {
	return db.Model(&model.Comment{}).Where(publicCommentCondition)
}

func publicProfileComments(db *gorm.DB, accountID string) *gorm.DB {
	return publicCommentRows(db).Joins("LEFT JOIN articles ON articles.id = comments.article_id").
		Where("comments.account_id = ? AND (articles.visibility = 'public' OR comments.remote_post_id IS NOT NULL)", accountID).
		Where("NOT " + hiddenPostBranch("comments.remote_post_id"))
}
