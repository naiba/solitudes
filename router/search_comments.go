package router

import (
	"context"
	"html"
	"html/template"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// A reply, an ancestor, its article or its author can change visibility
// independently. Query their live state together, without copying discussion
// text to the persistent publication index.
type commentSearch struct {
	query     *gorm.DB
	terms     []string
	highlight *regexp.Regexp
	batch     []publicComment
	before    time.Time
	beforeID  string
}

func newCommentSearch(ctx context.Context, terms []string) *commentSearch {
	if len(terms) == 0 {
		return nil
	}
	query := discoverableComments(solitudes.System.DB.WithContext(ctx)).Select(commentListingColumns)
	alternatives := make([]string, 0, len(terms))
	for _, term := range terms {
		// A one- or two-character substring has no trigrams. For scripts
		// without case, a literal scan avoids folding every comment and
		// scanning the entire GIN index on a miss.
		if utf8.RuneCountInString(term) < 3 && !strings.ContainsFunc(term, func(r rune) bool {
			return unicode.ToLower(r) != unicode.ToUpper(r) || unicode.SimpleFold(r) != r
		}) {
			query = query.Where("strpos(comments.content, ?) > 0", term)
		} else {
			query = query.Where("comments.content ILIKE ?", "%"+escapeLikePattern(term)+"%")
		}
		alternatives = append(alternatives, regexp.QuoteMeta(term))
	}
	return &commentSearch{query: query, terms: terms, highlight: regexp.MustCompile("(?i)" + strings.Join(alternatives, "|"))}
}

// Seek from the last candidate even if the entire batch matched only
// invisible Markdown link destinations. Start each query from the same
// base so paging never accumulates an extra SQL condition per batch.
func (s *commentSearch) loadBatch(size int) error {
	q := s.query.Session(&gorm.Session{}).Limit(size)
	if s.beforeID != "" {
		q = q.Where("(comments.created_at, comments.id) < (?, ?)", s.before, s.beforeID)
	}
	if err := q.Scan(&s.batch).Error; err != nil {
		return err
	}
	if err := loadPublicExcerptMentions(q.Session(&gorm.Session{NewDB: true}), s.batch); err != nil {
		return err
	}
	if len(s.batch) < size {
		s.query = nil
	} else {
		last := s.batch[len(s.batch)-1]
		s.before, s.beforeID = last.CreatedAt, last.ID
	}
	return nil
}

// A zero cutoff drains remaining matches until this page has a next hit.
func (s *commentSearch) appendNewer(page *searchPage, cutoff time.Time) error {
	for !page.more {
		if len(s.batch) == 0 {
			if s.query == nil {
				return nil
			}
			if err := s.loadBatch(min(maxSearchCandidates, page.skip+maxSearchResults+1)); err != nil {
				return err
			}
			if len(s.batch) == 0 {
				return nil
			}
		}
		c := s.batch[0]
		if !cutoff.IsZero() && !c.CreatedAt.After(cutoff) {
			return nil
		}
		s.batch = s.batch[1:]
		// Plain-text matches are already known from SQL. Markdown still
		// needs a visible-text check even for hits on a previous page.
		var text string
		if c.Markdown {
			text = commentText(c.Content, true)
			if !s.matches(text) {
				continue
			}
		}
		if page.skip > 0 {
			page.skip--
			continue
		}
		if !c.Markdown {
			text = commentText(c.Content, false)
		}
		if len(c.MentionProfiles) > 0 {
			// Keep the original text when a search term matches only a handle.
			if display := commentSummaryText(c.Content, c.Markdown, c.MentionProfiles); s.matches(display) {
				text = display
			}
		}
		fragment := s.excerpt(text)
		if fragment == "" {
			continue
		}
		if len(page.items) == maxSearchResults {
			page.more = true
			return nil
		}
		page.items = append(page.items, searchResp{
			ArticleIndex:       model.ArticleIndex{Slug: c.ArticleSlug, Title: c.ArticleTitle},
			GeneratedNoteTitle: c.GeneratedNoteTitle, CommentID: c.ID, CommentAuthor: c.Nickname,
			CreatedAt: c.CreatedAt, PublicationType: "comment", Content: fragment,
		})
	}
	return nil
}

func (s *commentSearch) matches(text string) bool {
	lower := strings.ToLower(text)
	for _, term := range s.terms {
		if !strings.Contains(lower, strings.ToLower(term)) {
			return false
		}
	}
	return true
}

// Center a short excerpt on the first match. Escape the text on both
// sides of each boundary, including the matched characters themselves.
func (s *commentSearch) excerpt(text string) template.HTML {
	first := s.highlight.FindStringIndex(text)
	if first == nil {
		return ""
	}
	// Walk at most the excerpt's worth of runes. Converting both halves
	// of a long reply to []rune allocated memory for the entire reply.
	start, end := first[0], first[1]
	remaining := 160 - utf8.RuneCountInString(text[start:end])
	for i := 0; start > 0 && i < 50; i++ {
		_, width := utf8.DecodeLastRuneInString(text[:start])
		start -= width
		remaining--
	}
	for end < len(text) && remaining > 0 {
		_, width := utf8.DecodeRuneInString(text[end:])
		end += width
		remaining--
	}
	window := text[start:end]
	var out strings.Builder
	out.Grow(len(window) + len("…<mark></mark>…"))
	if start > 0 {
		out.WriteString("…")
	}
	last := 0
	for _, span := range s.highlight.FindAllStringIndex(window, -1) {
		out.WriteString(html.EscapeString(window[last:span[0]]))
		out.WriteString("<mark>")
		out.WriteString(html.EscapeString(window[span[0]:span[1]]))
		out.WriteString("</mark>")
		last = span[1]
	}
	out.WriteString(html.EscapeString(window[last:]))
	if end < len(text) {
		out.WriteString("…")
	}
	return template.HTML(out.String())
}
