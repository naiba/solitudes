package router

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"github.com/naiba/solitudes/pkg/pagination"
)

func listPage(raw string) (int, error) {
	page, err := pagination.Parse(raw)
	if err != nil {
		return 0, newHTTPError(http.StatusBadRequest)
	}
	return page, nil
}

// Navigation is data only; themes can render it in any layout. Preserve all
// filters and independent page parameters, and use same-origin relative URLs.
type pageNavigation struct {
	Page           int
	Previous, Next string
	// TotalPage is known when the list was counted; above 1 the themes show
	// a page jump. The jump is a plain GET form: JumpAction is the current
	// path (with the list's fragment), JumpKey the page parameter, and
	// JumpKeep the other query parameters, so filters survive the jump.
	TotalPage  int
	JumpAction string
	JumpKey    string
	JumpKeep   []queryField
	// OpenEnded marks a list whose total is not counted (search results are
	// filtered by permission after matching): the jump has no known last page.
	OpenEnded bool
}

type queryField struct {
	Name, Value string
}

// countedNavigation is pageNavigationFor for a list whose size is known, so
// readers can jump to any page instead of stepping one page at a time.
func countedNavigation(writer http.ResponseWriter, httpRequest *http.Request, key string, page int, total int64, size int, fragment string) pageNavigation {
	totalPage := int((total + int64(size) - 1) / int64(size))
	return withPageJump(pageNavigationFor(writer, httpRequest, key, page, page < totalPage, fragment), httpRequest, key, totalPage, fragment)
}

// withPageJump adds the jump form data to a navigation.
// Preserve original escaping. Escaping requestPath twice breaks Unicode slugs.
func withPageJump(nav pageNavigation, httpRequest *http.Request, key string, totalPage int, fragment string) pageNavigation {
	if totalPage > pagination.MaxPage {
		totalPage = pagination.MaxPage
	}
	nav.TotalPage = totalPage
	nav.JumpKey = key
	nav.JumpAction = (&url.URL{Path: httpRequest.URL.Path, RawPath: httpRequest.URL.RawPath, Fragment: fragment}).String()
	values, _ := url.ParseQuery(string(httpRequest.URL.RawQuery))
	names := make([]string, 0, len(values))
	for name := range values {
		if name != key {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		for _, value := range values[name] {
			nav.JumpKeep = append(nav.JumpKeep, queryField{Name: name, Value: value})
		}
	}
	return nav
}

// paginatorNavigation builds navigation for a list paged with pagination.Paging.
func paginatorNavigation(writer http.ResponseWriter, httpRequest *http.Request, key string, pg *pagination.Paginator, fragment string) pageNavigation {
	return withPageJump(pageNavigationFor(writer, httpRequest, key, pg.Page, pg.Page < pg.TotalPage, fragment), httpRequest, key, pg.TotalPage, fragment)
}

func pageNavigationFor(writer http.ResponseWriter, httpRequest *http.Request, key string, page int, more bool, fragment string) pageNavigation {
	link := func(n int) string {
		values, _ := url.ParseQuery(string(httpRequest.URL.RawQuery))
		values.Set(key, strconv.Itoa(n))
		return (&url.URL{Path: httpRequest.URL.Path, RawPath: httpRequest.URL.RawPath, RawQuery: values.Encode(), Fragment: fragment}).String()
	}
	nav := pageNavigation{Page: page}
	if page > 1 {
		nav.Previous = link(page - 1)
	}
	if more && page < pagination.MaxPage {
		nav.Next = link(page + 1)
	}
	return nav
}

func archiveNavigation(writer http.ResponseWriter, httpRequest *http.Request, base string, pg *pagination.Paginator) pageNavigation {
	nav := pageNavigation{Page: pg.Page}
	link := func(n int) string {
		if n == 1 {
			return base
		}
		return base + strconv.Itoa(n) + "/"
	}
	if pg.Page > 1 {
		nav.Previous = link(pg.Page - 1)
	}
	if pg.Page < pg.TotalPage && pg.Page < pagination.MaxPage {
		nav.Next = link(pg.Page + 1)
	}
	return nav
}
