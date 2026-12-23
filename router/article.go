package router

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/translator"
)

func parseArticleVersion(value string, maximum uint) (uint, bool) {
	if len(value) < 2 || len(value) > 21 || value[0] != 'v' {
		return 0, false
	}
	version, err := strconv.ParseUint(value[1:], 10, strconv.IntSize)
	if err != nil || version == 0 || version > uint64(maximum) || value != "v"+strconv.FormatUint(version, 10) {
		return 0, false
	}
	return uint(version), true
}

// The main document and explicit editions have distinct backlink identities.
// Only a canonical, positive version may follow the escaped slug.
func articleLinkParts(path string) (string, uint, bool) {
	segment, edition, versioned := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	slug, err := siteurl.DecodeArticleSlug(segment)
	if err != nil || !versioned {
		return slug, 0, err == nil
	}
	version, ok := parseArticleVersion(edition, ^uint(0))
	return slug, version, ok
}

func articleLinkVersion(address string) uint {
	u, err := url.Parse(address)
	if err != nil {
		return 0
	}
	_, version, _ := articleLinkParts(u.EscapedPath())
	return version
}

func articleVersionExists(db *gorm.DB, article *model.Article, version uint) (bool, error) {
	if version == 0 || version == article.Version {
		return true, nil
	}
	if version > article.Version {
		return false, nil
	}
	var count int64
	err := db.Model(&model.ArticleHistory{}).Where("article_id=? AND version=?", article.ID, version).Count(&count).Error
	return count != 0, err
}

func article(writer http.ResponseWriter, httpRequest *http.Request) error {
	// Route parameters are escaped path segments; decode once before lookup so
	// sitemap, browser and canonical URLs all identify the same stored slug.
	slug, err := siteurl.DecodeArticleSlug(routeParam(httpRequest, "slug"))
	if err != nil {
		return page404(writer, httpRequest)
	}
	var a model.Article
	if err := solitudes.System.DB.Preload("Author").Preload("UpdatedBy").Order("created_at DESC").Take(&a, "slug = ?", slug).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return page404(writer, httpRequest)
		}
		return fmt.Errorf("failed to fetch article: %w", err)
	}
	return renderArticle(writer, httpRequest, a, "")
}

// Keep server-side comment pagination when the current edition resolves
// to its canonical URL. Browsers carry the original fragment across the hop.
func redirectArticleVersion(w http.ResponseWriter, r *http.Request, path string) error {
	target, err := mergeRedirectDestination(path, r.URL.RequestURI())
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	return redirectResponse(w, r, target, http.StatusMovedPermanently)
}

// A comment's stable Webmention source is a view of the same article. It
// must use the same permissions, pagination, canonical URL and templates.
func renderArticle(writer http.ResponseWriter, httpRequest *http.Request, a model.Article, verificationID string) error {
	templateName, ok := solitudes.TemplateIndex[a.TemplateID]
	if !ok {
		return page404(writer, httpRequest)
	}
	if len(a.Tags) == 0 {
		a.Tags = nil
	}
	// Every revision inherits the latest article's audience. Authorize before
	// querying history or redirecting a request for the current version.
	if !canReadArticle(currentAccount(writer, httpRequest), &a) {
		return page404(writer, httpRequest)
	}
	// A fediverse server resolving a pasted article URL gets the object.
	if verificationID == "" && wantsActivityJSON(httpRequest) && routeParam(httpRequest, "version") == "" {
		if federated, err := publicFederatedArticle(a.ID); err == nil {
			obj := articleObject(federated)
			if err := addInteractionTotals(solitudes.System.DB.WithContext(httpRequest.Context()), map[string]map[string]any{federated.ID: obj}); err != nil {
				return outboxUnavailable(writer)
			}
			return writeActivityJSON(writer, http.StatusOK, withQuoteContext(obj))
		}
	}

	// A note published without a title is stored under its timestamp; it is
	// printed as the date it stands for (see noteTitle).
	dateLayout := "2006-01-02"
	if tr, ok := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator); ok && tr != nil {
		dateLayout = tr.T("date_format")
	}
	var title string
	// load history
	if versionParam := routeParam(httpRequest, "version"); versionParam != "" {
		version, ok := parseArticleVersion(versionParam, a.Version)
		if !ok {
			return page404(writer, httpRequest)
		}
		if version == a.Version {
			return redirectArticleVersion(writer, httpRequest, siteurl.ArticlePath(a.Slug))
		}
		var err error
		a, err = loadArticleRevision(solitudes.System.DB.WithContext(httpRequest.Context()), a, version)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return page404(writer, httpRequest)
			}
			return fmt.Errorf("failed to fetch article history: %w", err)
		}
		a.Title = noteTitle(a.Title, a.GeneratedNoteTitle, dateLayout)
		title = strings.TrimSpace(fmt.Sprintf("%s v%d", a.Title, a.Version))
	} else {
		a.Title = noteTitle(a.Title, a.GeneratedNoteTitle, dateLayout)
		title = a.Title
	}

	// Build share previews before applying the visitor's grants. Page
	// metadata may be copied out of a signed-in browser by sharing tools.
	anonymousBody := ""
	if a.Public() {
		anonymousBody = a.PublicPreview()
	}
	// Apply the selected revision's own fragment rules, not the latest body's.
	viewer := currentAccount(writer, httpRequest)
	if verificationID != "" {
		viewer = nil
	}
	a.Content = a.ContentFor(viewer, accessNoticeFor(writer, httpRequest))
	if !a.Public() {
		writer.Header().Set("X-Robots-Tag", "noindex, nofollow")
		writer.Header().Set("Cache-Control", "private, no-store")
	}

	// Keep model data available to custom templates; each theme chooses its UI.
	if err := a.LoadChapters(readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest))); err != nil {
		return err
	}
	relatedBook(&a, currentAccount(writer, httpRequest))
	relatedSiblingArticle(&a, currentAccount(writer, httpRequest))
	a.SibilingArticle.Prev.Title = noteTitle(a.SibilingArticle.Prev.Title, a.SibilingArticle.Prev.GeneratedNoteTitle, dateLayout)
	a.SibilingArticle.Next.Title = noteTitle(a.SibilingArticle.Next.Title, a.SibilingArticle.Next.GeneratedNoteTitle, dateLayout)
	a.GenTOC()

	pg, navigation, err := articleComments(writer, httpRequest, &a)
	if err != nil {
		return err
	}

	if verificationID != "" {
		if err := markVerificationComment(&a, verificationID); err != nil {
			return err
		}
	}
	desc := mdExcerpt(anonymousBody, 150)
	if a.Public() && a.ContentWarning != "" {
		desc = a.ContentWarning
		anonymousBody = ""
	}
	isOldVersion := routeParam(httpRequest, "version") != ""
	// Historical bodies have no snapshot of today's poll, quote or verified mentions.
	if isOldVersion || !a.Public() {
		a.NotePoll = nil
		a.OutgoingQuote = model.OutgoingQuote{}
		a.FederationMentions = nil
	} else {
		loadMentionProfiles(solitudes.System.DB, &a)
	}
	ogType := "article"
	if a.TemplateID == solitudes.PageTemplateID {
		ogType = "website"
	}

	data := viewData{
		"title":                title,
		"desc":                 desc,
		"og_type":              ogType,
		"keywords":             a.RawTags,
		"article":              &a,
		"reader_reply":         isReaderActor(currentAccount(writer, httpRequest)) && federatesAsArticle(&a) && isFederated(&a.Author) && a.Author.FederationPausedAt == nil,
		"preview_content":      anonymousBody,
		"can_read_history":     true, // The latest article's audience was checked above.
		"comment_navigation":   navigation,
		"comment_page":         pg,
		"noindex":              isOldVersion || !a.Public() || (pg.Page > 1 && queryValue(httpRequest, "thread") == ""),
		"verification_comment": verificationID,
		"focused_comment":      queryValue(httpRequest, "thread"),
	}
	if !isOldVersion && a.TemplateID == solitudes.ArticleTemplateID && !a.IsShortPost() && strings.Contains(a.Content, "/read/") && strings.Contains(a.Content, "/poll") {
		blocks, err := articlePollBlocks(solitudes.System.DB, &a, viewer)
		if err != nil {
			return fmt.Errorf("failed to load article polls: %w", err)
		}
		data["article_blocks"] = blocks
	}
	if a.Public() {
		data["canonical_path"] = siteurl.ArticlePath(a.Slug)
		mentions, err := loadArticleWebmentions(solitudes.System.DB, a.ID)
		if err != nil {
			return fmt.Errorf("failed to load webmentions: %w", err)
		}
		data["webmentions"] = mentions
		var links []string
		if !isOldVersion {
			data["current_public_article"] = &a
			if err := loadCommentInteractions(solitudes.System.DB, &a, currentAccount(writer, httpRequest)); err != nil {
				return err
			}
			if federatesAsArticle(&a) {
				page, err := listPage(queryValue(httpRequest, "interactions_page"))
				if err != nil || page > 1000000 {
					return newHTTPError(400)
				}
				likes, err := loadArticleLikes(solitudes.System.DB, &a, currentAccount(writer, httpRequest), mentions, page)
				if err != nil {
					return fmt.Errorf("failed to load article likes: %w", err)
				}
				data["likes"] = likes
			}
			links = append(links, "<"+articleMarkdownURL(&a)+`>; rel="alternate"; type="text/markdown"`, "<"+publicBaseURL()+`/llms.txt>; rel="describedby"`)
		}
		// Discovery also works on historical pages and while comments are closed.
		if webmentionEnabled() {
			data["webmention_endpoint"] = webmentionEndpointURL()
			data["webmention_form"] = !isOldVersion && !a.DisableComment
			links = append(links, "<"+webmentionEndpointURL()+`>; rel="webmention"`)
		}
		if len(links) > 0 {
			writer.Header().Set("Link", strings.Join(links, ", "))
		}
	}
	return renderPage(writer, httpRequest, http.StatusOK, "site/"+templateName, injectSiteData(writer, httpRequest, data))
}

func relatedSiblingArticle(p *model.Article, account *model.Account) (prev model.Article, next model.Article) {
	var sb model.SibilingArticle
	articles := readableArticles(solitudes.System.DB, account).Where("template_id <> ?", solitudes.PageTemplateID)
	// Match the separate article and short post lists in both directions.
	articles = articles.Where("(object_type IN ('Note','Question')) = ?", p.IsShortPost())
	articles = articles.Select("id, title, slug, generated_note_title")
	if p.BookRefer == nil {
		articles.Session(&gorm.Session{}).Order("created_at ASC, id ASC").Take(&sb.Next, "book_refer is null and (created_at, id) > (?, ?)", p.CreatedAt, p.ID)
		articles.Session(&gorm.Session{}).Order("created_at DESC, id DESC").Take(&sb.Prev, "book_refer is null and (created_at, id) < (?, ?)", p.CreatedAt, p.ID)
	} else {
		articles.Session(&gorm.Session{}).Order("created_at ASC, id ASC").Take(&sb.Next, "book_refer = ? and (created_at, id) > (?, ?)", p.BookRefer, p.CreatedAt, p.ID)
		articles.Session(&gorm.Session{}).Order("created_at DESC, id DESC").Take(&sb.Prev, "book_refer = ? and (created_at, id) < (?, ?)", p.BookRefer, p.CreatedAt, p.ID)
	}
	p.SibilingArticle = &sb
	return
}

func relatedBook(p *model.Article, account *model.Account) {
	if p.BookRefer != nil {
		var book model.Article
		if err := readableArticles(solitudes.System.DB, account).Select("id, title, slug").Take(&book, "id = ?", p.BookRefer).Error; err == nil {
			p.Book = &book
		}
	}
}
