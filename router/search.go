package router

import (
	"context"
	"fmt"
	"html"
	"html/template"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/blevesearch/bleve/v2"
	blevesearch "github.com/blevesearch/bleve/v2/search"
	blevequery "github.com/blevesearch/bleve/v2/search/query"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/content"
	"github.com/naiba/solitudes/pkg/pagination"
	"github.com/naiba/solitudes/pkg/translator"
)

const (
	maxSearchCandidates = 100
	maxSearchResults    = 10
)

type searchResp struct {
	model.ArticleIndex
	GeneratedNoteTitle bool
	CommentID          string
	CommentAuthor      string
	Content            template.HTML
	MatchedChoices     template.HTML
	Excerpt            string
	HighlightedTitle   template.HTML
	PublicationType    string
	Tags               []string
	CreatedAt          time.Time
}

// The index stores the Markdown source, and the highlighter cuts fragments
// out of it, so a result used to show "## Reading together" or "**bold**" in
// the middle of a sentence. Only syntax that cannot be prose is removed; the
// highlighter's <mark> tags and escaped entities pass through untouched.
// Do not strip single "*", "-", "#12" or a ">" inside a line ("5 > 3"): those
// occur in ordinary writing.
var (
	searchFragmentImageOrLink = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	searchFragmentBlockMarker = regexp.MustCompile(`(^|\s)#{1,6}\s+|(^|\n)[ \t]*&gt;[ \t]+`)
	searchFragmentInlineMarks = regexp.MustCompile("\\*\\*|__|~~|`")
	// The highlighter cuts a fragment wherever its window falls, often inside
	// a link or an image, and marks the cut with "…". What is left of the
	// syntax there can include a partial URL or image label. Only an edge
	// with an ellipsis is touched, so "a) first" and "items[0]"
	// are left alone. A cut link keeps its label, a cut image goes.
	searchFragmentCutTargetAtStart = regexp.MustCompile(`(?m)^…[^\s()（）\[\]<>]*\)[ \t]*`)
	searchFragmentCutImageAtEnd    = regexp.MustCompile(`(?m)!\[[^\]\n]*(?:\]\([^)\s]*)?…$`)
	searchFragmentCutLinkAtEnd     = regexp.MustCompile(`(?m)(^|[\s\p{Han}\p{P}])\[([^\]\n]*)(?:\]\([^)\s]*)?…$`)
)

func searchFragmentText(fragment string) string {
	// Edges first: a whole-link match must not run from one fragment's cut
	// link into the next fragment's cut target.
	fragment = searchFragmentCutTargetAtStart.ReplaceAllString(fragment, "…")
	fragment = searchFragmentCutImageAtEnd.ReplaceAllString(fragment, "…")
	fragment = searchFragmentCutLinkAtEnd.ReplaceAllString(fragment, "$1$2…")
	fragment = searchFragmentImageOrLink.ReplaceAllString(fragment, "$1")
	// Two passes: adjacent markers ("> ## Title") share the whitespace between them.
	for range 2 {
		fragment = searchFragmentBlockMarker.ReplaceAllString(fragment, "$1$2")
	}
	return searchFragmentInlineMarks.ReplaceAllString(fragment, "")
}

func searchTerms(keywords string) []string {
	seen := make(map[string]bool)
	var terms []string
	for _, term := range strings.Fields(keywords) {
		if seen[term] || !strings.ContainsFunc(term, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
			continue
		}
		seen[term] = true
		terms = append(terms, term)
	}
	return terms
}

// Each space-separated term must match, but its field may differ. A
// single Chinese term still uses Jieba's overlapping search tokens.
func buildSearchQuery(keywords string) blevequery.Query {
	public := bleve.NewBoolFieldQuery(false)
	public.SetField("IsPrivate")
	private := bleve.NewBoolFieldQuery(true)
	private.SetField("IsPrivate")
	published := bleve.NewConjunctionQuery(public)
	titles := bleve.NewConjunctionQuery(private)
	terms := searchTerms(keywords)
	for _, term := range terms {
		match := func(field string, weight float64) *blevequery.MatchQuery {
			q := bleve.NewMatchQuery(term)
			q.SetField(field)
			q.SetBoost(weight)
			return q
		}
		published.AddQuery(bleve.NewDisjunctionQuery(match("Title", 5), match("Tags", 3), match("Content", 1), match("Choices", 1), match("Slug", 1)))
		titles.AddQuery(match("Title", 5))
	}
	if len(terms) == 0 {
		return bleve.NewMatchNoneQuery()
	}
	// Keep the version documents for index maintenance, but don't let
	// many old title hits displace current results in a candidate batch.
	historical := bleve.NewBoolFieldQuery(true)
	historical.SetField("Historical")
	q := bleve.NewBooleanQuery()
	q.AddMust(bleve.NewDisjunctionQuery(published, titles))
	q.AddMustNot(historical)
	return q
}

func articleIDFromIndexID(indexID string) string {
	separator := strings.LastIndexByte(indexID, '.')
	if separator <= 0 || separator == len(indexID)-1 {
		return ""
	}
	if _, err := strconv.ParseUint(indexID[separator+1:], 10, 64); err != nil {
		return ""
	}
	return indexID[:separator]
}

// Request highlights and the corresponding stored fields from the same
// index snapshot. Never use a fragment from an unverified search hit.
func publicationSearchRequest(query blevequery.Query, size, offset int) *bleve.SearchRequest {
	request := bleve.NewSearchRequestOptions(query, size, offset, false)
	request.Highlight = bleve.NewHighlight()
	for _, field := range []string{"Title", "Content", "Choices"} {
		request.Highlight.AddField(field)
	}
	return request
}

// A policy, tag or poll edit need not change the revision number. Compare
// every searchable field with its current anonymous projection, including
// the complete body behind a highlight. Bleve returns a scalar for one tag.
func sameSearchDocument(hit *blevesearch.DocumentMatch, id string, doc solitudes.ArticleSearchDocument) bool {
	if hit == nil {
		return false
	}
	f := hit.Fields
	if hit.ID != id || f["Historical"] != false || f["IsPrivate"] != doc.IsPrivate ||
		f["Title"] != doc.Title || f["Content"] != doc.Content || f["Choices"] != doc.Choices ||
		f["Kind"] != doc.Kind || f["Slug"] != doc.Slug {
		return false
	}
	switch len(doc.Tags) {
	case 0:
		return f["Tags"] == nil
	case 1:
		return f["Tags"] == doc.Tags[0]
	}
	tags, ok := f["Tags"].([]any)
	if !ok || len(tags) != len(doc.Tags) {
		return false
	}
	for i, tag := range doc.Tags {
		if tags[i] != tag {
			return false
		}
	}
	return true
}

type publicationMatch struct {
	article *model.Article
	hit     *blevesearch.DocumentMatch
}

// Validate each distinct candidate in one database read. Only a stale or
// incomplete document needs a second round of tokenization and highlighting.
// A failed index update must neither expose removed text nor hide a live match.
func currentPublicationMatches(ctx context.Context, viewer *model.Account, query blevequery.Query, hits blevesearch.DocumentMatchCollection, seen map[string]bool) ([]publicationMatch, error) {
	ids := make([]string, 0, len(hits))
	candidates := make(map[string]*blevesearch.DocumentMatch, len(hits))
	for _, hit := range hits {
		id := articleIDFromIndexID(hit.ID)
		if id == "" || seen[id] || candidates[id] != nil {
			continue
		}
		candidates[id] = hit
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	articles := make([]model.Article, 0, len(ids))
	if err := solitudes.System.DB.WithContext(ctx).
		Select("id", "slug", "version", "title", "generated_note_title", "content", "visibility", "author_id", "object_type", "note_poll", "tags", "created_at", "template_id").
		Where("id IN ?", ids).Find(&articles).Error; err != nil {
		return nil, fmt.Errorf("failed to validate search result visibility: %w", err)
	}
	readable := make(map[string]*model.Article, len(articles))
	var live bleve.Index
	var batch *bleve.Batch
	for i := range articles {
		a := &articles[i]
		if !a.CanRead(viewer) {
			continue
		}
		readable[a.ID] = a
		doc := solitudes.CurrentSearchDocument(a)
		indexID := a.GetIndexID()
		if sameSearchDocument(candidates[a.ID], indexID, doc) {
			continue
		}
		delete(candidates, a.ID)
		if live == nil {
			var err error
			live, err = bleve.NewMemOnly(solitudes.System.Search.Mapping())
			if err != nil {
				return nil, err
			}
			defer live.Close()
			batch = live.NewBatch()
		}
		if err := batch.Index(indexID, doc); err != nil {
			return nil, err
		}
	}
	if live != nil {
		if err := live.Batch(batch); err != nil {
			return nil, err
		}
		result, err := live.SearchInContext(ctx, publicationSearchRequest(query, batch.Size(), 0))
		if err != nil {
			return nil, err
		}
		for _, hit := range result.Hits {
			candidates[articleIDFromIndexID(hit.ID)] = hit
		}
	}
	// Keep the original ranking across current and re-matched documents.
	ranked := make([]publicationMatch, 0, len(readable))
	for _, id := range ids {
		if hit := candidates[id]; hit != nil && readable[id] != nil {
			ranked = append(ranked, publicationMatch{readable[id], hit})
			seen[id] = true
		}
	}
	return ranked, nil
}

// Merge and paginate before parsing Markdown for excerpts or stripping
// formatting from highlights. Earlier pages only need visibility and time.
func (p *searchPage) appendPublications(matches []publicationMatch, comments *commentSearch) error {
	for _, match := range matches {
		article, hit := match.article, match.hit
		if !article.Public() && len(hit.Fragments["Title"]) == 0 {
			continue
		}
		// Equal timestamps put publications before comments.
		if comments != nil {
			if err := comments.appendNewer(p, article.CreatedAt); err != nil {
				return err
			}
		}
		if p.skip > 0 {
			p.skip--
			continue
		}
		if len(p.items) == maxSearchResults {
			p.more = true
			break
		}
		var fragment, excerpt string
		var choices template.HTML
		var tags []string
		if article.Public() {
			// Bleve escapes source text before inserting its own mark tags.
			// Poll choices are plain labels, not Markdown.
			choices = template.HTML(strings.Join(hit.Fragments["Choices"], " · "))
			fragment = searchFragmentText(strings.Join(hit.Fragments["Content"], "\n"))
			// Title, tag and slug hits need context too. Keep unmarked
			// prose as plain text so templates escape it normally.
			if fragment == "" {
				excerpt = content.Excerpt(article.Content, 160)
			}
			tags = article.Tags
		}

		var highlightedTitle template.HTML
		if parts := hit.Fragments["Title"]; len(parts) == 1 && !article.GeneratedNoteTitle {
			// Bleve escapes source text. Only display a complete title,
			// never replace a long title with a cropped highlight.
			plain := strings.NewReplacer("<mark>", "", "</mark>", "").Replace(parts[0])
			if html.UnescapeString(plain) == article.Title {
				highlightedTitle = template.HTML(parts[0])
			}
		}
		p.items = append(p.items, searchResp{
			ArticleIndex: model.ArticleIndex{
				Slug:    article.Slug,
				Version: float64(article.Version),
				Title:   article.Title,
			},
			GeneratedNoteTitle: article.GeneratedNoteTitle,
			Content:            template.HTML(fragment),
			Excerpt:            excerpt,
			MatchedChoices:     choices,
			Tags:               tags,
			CreatedAt:          article.CreatedAt,
			HighlightedTitle:   highlightedTitle,
			PublicationType:    solitudes.PublicationType(article.ObjectType, article.TemplateID),
		})
	}
	return nil
}

// Skip only visible hits. A further hit from either source enables Next.
type searchPage struct {
	skip  int
	items []searchResp
	more  bool
}

func search(writer http.ResponseWriter, httpRequest *http.Request) error {
	ctx, cancel := context.WithTimeout(httpRequest.Context(), 5*time.Second)
	defer cancel()
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	keywords := strings.TrimSpace(queryValue(httpRequest, "w"))
	if len(keywords) > 300 || !utf8.ValidString(keywords) || strings.ContainsRune(keywords, 0) {
		return newHTTPError(http.StatusBadRequest)
	}
	kind, order := queryValue(httpRequest, "type"), queryValue(httpRequest, "sort")
	switch kind {
	case "", "article", "note", "question", "page", "comment":
	default:
		return newHTTPError(http.StatusBadRequest)
	}
	if order != "" && order != "newest" {
		return newHTTPError(http.StatusBadRequest)
	}
	sortBy := []string{"-_score", "_id"}
	if order == "newest" {
		sortBy = []string{"-Published", "_id"}
	}
	if ctx.Err() != nil {
		return newHTTPError(http.StatusServiceUnavailable)
	}
	results := searchPage{skip: (page - 1) * maxSearchResults}
	var comments *commentSearch
	if keywords != "" && (kind == "" || kind == "comment") {
		comments = newCommentSearch(ctx, searchTerms(keywords))
	}
	if keywords != "" && kind != "comment" {
		query := buildSearchQuery(keywords)
		if kind != "" {
			filter := bleve.NewTermQuery(kind)
			filter.SetField("Kind")
			query = bleve.NewConjunctionQuery(query, filter)
		}
		var interleaved *commentSearch
		if order == "newest" {
			interleaved = comments
		}
		seen := make(map[string]bool)
		batchSize := min(maxSearchCandidates, results.skip+maxSearchResults+1)
		for offset := 0; ; {
			if ctx.Err() != nil {
				return newHTTPError(http.StatusServiceUnavailable)
			}
			searchRequest := publicationSearchRequest(query, batchSize, offset)
			searchRequest.Fields = []string{"Historical", "IsPrivate", "Title", "Content", "Choices", "Kind", "Slug", "Tags"}
			searchRequest.SortBy(sortBy)
			searchResult, err := solitudes.System.Search.SearchInContext(ctx, searchRequest)
			if err != nil {
				log.Printf("failed to perform search: %v", err)
				return newHTTPError(http.StatusInternalServerError)
			}

			items, err := currentPublicationMatches(ctx, currentAccount(writer, httpRequest), query, searchResult.Hits, seen)
			if err != nil {
				return err
			}
			if err := results.appendPublications(items, interleaved); err != nil {
				return err
			}
			if results.more {
				break
			}
			offset += len(searchResult.Hits)
			if offset >= int(searchResult.Total) || len(searchResult.Hits) == 0 {
				break
			}
			// Start with just enough for the page and its next-page sentinel;
			// expand only when permission checks or stale hits require more work.
			batchSize = min(maxSearchCandidates, batchSize*2)
		}
	}

	// Relevance ranks publications first. Comments match their own text
	// only, so a popular title never creates a result for every reply.
	if comments != nil && !results.more {
		if err := comments.appendNewer(&results, time.Time{}); err != nil {
			return err
		}
	}

	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	title := tr.T("search_page_title")
	if keywords != "" {
		title = tr.T("search_result_title", keywords)
	}
	return renderPage(writer, httpRequest, http.StatusOK, "site/search", injectSiteData(writer, httpRequest, viewData{
		"title": title, "query": keywords, "kind": kind, "order": order,
		"results": results.items,
		// Without a query there is nothing to report as not found: the page is
		// then only the search form (the header's search button opens it so).
		"searched":   keywords != "",
		"noindex":    true,
		"navigation": searchNavigation(writer, httpRequest, page, results.more),
	}))
}

// searchNavigation offers a page jump without a last page: results are
// checked for permission after matching, so their total is not known.
func searchNavigation(writer http.ResponseWriter, httpRequest *http.Request, page int, more bool) pageNavigation {
	nav := pageNavigationFor(writer, httpRequest, "page", page, more, "search")
	if !more && page == 1 {
		return nav
	}
	nav = withPageJump(nav, httpRequest, "page", pagination.MaxPage, "search")
	nav.OpenEnded = true
	return nav
}
