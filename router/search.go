package router

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/blevesearch/bleve/v2"
	blevesearch "github.com/blevesearch/bleve/v2/search"
	blevequery "github.com/blevesearch/bleve/v2/search/query"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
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
	Content            string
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

func buildSearchQuery(keywords string) blevequery.Query {
	publicFilter := bleve.NewBoolFieldQuery(false)
	publicFilter.SetField("IsPrivate")
	publicQuery := bleve.NewConjunctionQuery(
		bleve.NewMatchQuery(keywords),
		publicFilter,
	)

	privateFilter := bleve.NewBoolFieldQuery(true)
	privateFilter.SetField("IsPrivate")
	privateTitleQuery := bleve.NewMatchQuery(keywords)
	privateTitleQuery.SetField("Title")
	privateQuery := bleve.NewConjunctionQuery(privateTitleQuery, privateFilter)

	return bleve.NewDisjunctionQuery(publicQuery, privateQuery)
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

func buildSearchResponses(hits blevesearch.DocumentMatchCollection, articles map[string]model.Article) []searchResp {
	results := make([]searchResp, 0, maxSearchResults)
	seenArticleIDs := make(map[string]struct{})
	for _, hit := range hits {
		articleID := articleIDFromIndexID(hit.ID)
		article, found := articles[articleID]
		if !found {
			continue
		}
		if _, seen := seenArticleIDs[articleID]; seen {
			continue
		}

		content := ""
		if !article.Public() {
			// Old indexes may still contain a private body. Only accept a hit
			// that actually matched the title, and never return its fragments.
			if len(hit.Fragments["Title"]) == 0 {
				continue
			}
		} else {
			content = searchFragmentText(strings.Join(hit.Fragments["Content"], "\n"))
		}

		seenArticleIDs[articleID] = struct{}{}
		results = append(results, searchResp{
			ArticleIndex: model.ArticleIndex{
				Slug:    article.Slug,
				Version: float64(article.Version),
				Title:   article.Title,
			},
			GeneratedNoteTitle: article.GeneratedNoteTitle,
			Content:            content,
		})
	}
	return results
}

func search(writer http.ResponseWriter, httpRequest *http.Request) error {
	ctx, cancel := context.WithTimeout(httpRequest.Context(), 5*time.Second)
	defer cancel()
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	keywords := strings.TrimSpace(queryValue(httpRequest, "w"))
	if len(keywords) > 300 {
		return newHTTPError(http.StatusBadRequest)
	}
	more := false
	var result []searchResp
	if keywords != "" {
		query := buildSearchQuery(keywords)
		seen := make(map[string]bool)
		skip := (page - 1) * maxSearchResults
		batchSize := min(maxSearchCandidates, skip+maxSearchResults+1)
		for offset := 0; ; {
			if ctx.Err() != nil {
				return newHTTPError(http.StatusServiceUnavailable)
			}
			searchRequest := bleve.NewSearchRequestOptions(query, batchSize, offset, false)
			searchRequest.SortBy([]string{"-_score", "_id"})
			// Persisted snippets are never trusted; only build highlights from
			// the live, permission-checked candidate index below.
			searchResult, err := solitudes.System.Search.SearchInContext(ctx, searchRequest)
			if err != nil {
				log.Printf("failed to perform search: %v", err)
				return newHTTPError(http.StatusInternalServerError)
			}

			articleIDs := make([]string, 0, len(searchResult.Hits))
			seenArticleIDs := make(map[string]struct{})
			for _, hit := range searchResult.Hits {
				articleID := articleIDFromIndexID(hit.ID)
				if articleID == "" {
					continue
				}
				if _, seen := seenArticleIDs[articleID]; seen {
					continue
				}
				seenArticleIDs[articleID] = struct{}{}
				articleIDs = append(articleIDs, articleID)
			}

			var articles []model.Article
			if len(articleIDs) > 0 {
				if err := solitudes.System.DB.WithContext(ctx).Select("id", "slug", "version", "title", "generated_note_title", "content", "visibility", "author_id").
					Where("id IN ?", articleIDs).Find(&articles).Error; err != nil {
					return fmt.Errorf("failed to validate search result visibility: %w", err)
				}
			}
			// Never trust persisted snippets after a policy edit or failed index
			// update. Re-match the bounded candidate set against current public
			// bodies; old revisions and restricted blocks cannot cause a hit.
			articlesByID := make(map[string]model.Article, len(articles))
			live, err := func() (*bleve.SearchResult, error) {
				liveIndex, err := bleve.NewMemOnly(solitudes.System.Search.Mapping())
				if err != nil {
					return nil, err
				}
				defer liveIndex.Close()
				batch := liveIndex.NewBatch()
				for i := range articles {
					if !articles[i].CanRead(currentAccount(writer, httpRequest)) {
						continue
					}
					articlesByID[articles[i].ID] = articles[i]
					if err := batch.Index(articles[i].GetIndexID(), map[string]interface{}{
						"Title": articles[i].Title, "Content": articles[i].ContentFor(nil, nil), "IsPrivate": !articles[i].Public(),
					}); err != nil {
						return nil, err
					}
				}
				if err := liveIndex.Batch(batch); err != nil {
					return nil, err
				}
				liveRequest := bleve.NewSearchRequestOptions(query, maxSearchCandidates, 0, false)
				liveRequest.Highlight = bleve.NewHighlight()
				return liveIndex.SearchInContext(ctx, liveRequest)
			}()
			if err != nil {
				return err
			}
			valid := make(map[string]searchResp)
			for _, item := range buildSearchResponses(live.Hits, articlesByID) {
				valid[item.Slug] = item
			}
			// Keep the stable original ranking, but only return currently readable,
			// re-matched articles. Skip duplicates across revision/candidate batches.
			for _, hit := range searchResult.Hits {
				id := articleIDFromIndexID(hit.ID)
				article, exists := articlesByID[id]
				item, matches := valid[article.Slug]
				if !exists || !matches || seen[id] {
					continue
				}
				seen[id] = true
				if skip > 0 {
					skip--
					continue
				}
				result = append(result, item)
				if len(result) > maxSearchResults {
					break
				}
			}
			if len(result) > maxSearchResults {
				more = true
				result = result[:maxSearchResults]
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

	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	return renderPage(writer, httpRequest, http.StatusOK, "site/search", injectSiteData(writer, httpRequest, viewData{
		"title":   tr.T("search_result_title", "#SOL.9527.WORD#"),
		"results": result,
		// Without a query there is nothing to report as not found: the page is
		// then only the search form (the header's search button opens it so).
		"searched":   keywords != "",
		"noindex":    true,
		"navigation": searchNavigation(writer, httpRequest, page, more),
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
