package router

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/pagination"
	"github.com/naiba/solitudes/pkg/siteurl"
)

// Even an editor may only quote the public question. The source post's
// restricted paragraphs have their own audience, independent of the host.
func publicNotePolls(db *gorm.DB) *gorm.DB {
	return model.ReadableArticles(db, nil, nil).
		Where("template_id = ? AND object_type = ? AND note_poll IS NOT NULL AND note_poll <> 'null'::jsonb", solitudes.ArticleTemplateID, model.ObjectQuestion)
}

func pollQuestion(a *model.Article) string {
	if question := a.PublicExcerpt(model.PollQuestionLength); question != "" {
		return question
	}
	return a.Slug
}

// Fetch only the current picker page, and only when an author opens it.
func articlePollChoices(w http.ResponseWriter, r *http.Request) error {
	if err := requirePublishRole(w, r); err != nil {
		return err
	}
	page, err := listPage(queryValue(r, "page"))
	if err != nil {
		return err
	}
	const size = 10
	q := strings.TrimSpace(queryValue(r, "q"))
	if !validLibraryText(q, model.PollQuestionLength) {
		return newHTTPError(http.StatusBadRequest)
	}
	db := publicNotePolls(solitudes.System.DB.WithContext(r.Context())).Model(&model.Article{})
	if q != "" {
		// Filter before counting or paginating, including on literal % and _.
		db = db.Where("(strpos(lower(note_poll->>'PublicQuestion'), lower(?)) > 0 OR strpos(lower(slug), lower(?)) > 0 OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(note_poll->'Choices') choice WHERE strpos(lower(choice),lower(?)) > 0))", q, q, q)
	}
	now := time.Now()
	switch queryValue(r, "status") {
	case "open":
		db = db.Where("(note_poll->>'EndsAt' IS NULL OR (note_poll->>'EndsAt')::timestamptz > ?)", now)
	case "closed":
		db = db.Where("(note_poll->>'EndsAt')::timestamptz <= ?", now)
	case "":
	default:
		return newHTTPError(http.StatusBadRequest)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return err
	}
	var polls []model.Article
	if err := db.Select("id,slug,created_at,note_poll").
		Order("created_at DESC,id DESC").Offset((page - 1) * size).Limit(size).Find(&polls).Error; err != nil {
		return err
	}
	type choice struct {
		ID       string `json:"id"`
		Question string `json:"question"`
		Slug     string `json:"slug"`
		Date     string `json:"date"`
		Closed   bool   `json:"closed"`
	}
	choices := make([]choice, len(polls))
	for i := range choices {
		p := &polls[i]
		question := p.NotePoll.PublicQuestion
		if question == "" {
			question = p.Slug
		}
		end := p.NotePoll.EndsAt
		choices[i] = choice{ID: p.ID, Question: question, Slug: p.Slug, Date: p.CreatedAt.Format(time.DateOnly), Closed: end != nil && !now.Before(*end)}
	}
	pages := min((total+size-1)/size, pagination.MaxPage)
	return writeJSON(w, http.StatusOK, viewData{"polls": choices, "total": total, "pages": pages})
}

// Ordinary Markdown consumers can follow the same stable link after a rename.
func readNotePoll(w http.ResponseWriter, r *http.Request) error {
	id := routeParam(r, "id")
	if !canonicalPollID(id) {
		return page404(w, r)
	}
	var a model.Article
	err := publicNotePolls(solitudes.System.DB).Select("id,slug").Take(&a, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return page404(w, r)
	}
	if err != nil {
		return err
	}
	return redirectResponse(w, r, articlePathOf(&a)+"#note-poll-"+a.ID, http.StatusFound)
}

func canonicalPollID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func paragraphPollID(p *html.Node) string {
	// Only a top-level paragraph consisting of one plain link can become
	// a form. Keep prose, linked images, quotes and code examples intact.
	if p.DataAtom != atom.P || p.FirstChild == nil || p.FirstChild != p.LastChild {
		return ""
	}
	link := p.FirstChild
	if link.DataAtom != atom.A || link.FirstChild == nil || link.FirstChild != link.LastChild || link.FirstChild.Type != html.TextNode {
		return ""
	}
	for _, attr := range link.Attr {
		if attr.Key != "href" {
			continue
		}
		path, ok := strings.CutPrefix(attr.Val, "/read/")
		if !ok {
			return ""
		}
		id, ok := strings.CutSuffix(path, "/poll")
		if ok && canonicalPollID(id) {
			return id
		}
	}
	return ""
}

type articlePollBlock struct {
	HTML     string
	Poll     *model.Article
	Question string
	View     notePollView
	Position int
	Slug     string
}

func articlePollBlocks(db *gorm.DB, a *model.Article, account *model.Account) ([]articlePollBlock, error) {
	// Render the already authorized body once so headings, footnotes and
	// image captions still span the entire article. Never expand recursively.
	rendered := mentionLinks(a.MentionProfiles, articleMarkdown(a.GetIndexID(), a.Content))
	plain := []articlePollBlock{{HTML: rendered}}
	nodes, err := html.ParseFragment(strings.NewReader(rendered), &html.Node{Type: html.ElementNode, DataAtom: atom.Body, Data: "body"})
	if err != nil {
		return plain, nil
	}
	refs := make(map[*html.Node]string)
	var ids []string
	for _, n := range nodes {
		if id := paragraphPollID(n); id != "" {
			refs[n] = id
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return plain, nil
	}

	var polls []model.Article
	if err := publicNotePolls(db).Select("id,slug,content,content_warning,visibility,object_type,tags,note_poll,federation_generation").
		Find(&polls, "id = ANY(?::uuid[])", pq.Array(ids)).Error; err != nil {
		return nil, err
	}
	if len(polls) == 0 {
		return plain, nil
	}
	byID := make(map[string]articlePollBlock, len(polls))
	ids = ids[:0]
	for i := range polls {
		p := &polls[i]
		ids = append(ids, p.ID)
		byID[p.ID] = articlePollBlock{
			Poll: p, Question: pollQuestion(p), Slug: a.Slug,
			View: notePollView{SignedIn: account != nil, Open: p.NotePoll.Open()},
		}
	}
	if account != nil {
		var voted []string
		if err := db.Model(&model.NoteVote{}).Where("article_id = ANY(?::uuid[]) AND voter = ?", pq.Array(ids), "local:"+account.ID).
			Distinct("article_id").Pluck("article_id", &voted).Error; err != nil {
			return nil, err
		}
		for _, id := range voted {
			block := byID[id]
			block.View.Voted = true
			byID[id] = block
		}
	}
	var blocks []articlePollBlock
	var prose strings.Builder
	flush := func() {
		if prose.Len() > 0 {
			blocks = append(blocks, articlePollBlock{HTML: prose.String()})
			prose.Reset()
		}
	}
	for _, n := range nodes {
		if block, ok := byID[refs[n]]; ok {
			flush()
			// Number repeats of each question separately. Signing in can
			// reveal earlier questions without changing this login target.
			block.Position++
			byID[block.Poll.ID] = block
			blocks = append(blocks, block)
		} else if err := html.Render(&prose, n); err != nil {
			return plain, nil
		}
	}
	flush()
	return blocks, nil
}

func noteVoteLocation(r *http.Request, p *model.Article) string {
	anchor := "#note-poll-" + p.ID
	// A ballot may only return to one local article segment. Never accept
	// an arbitrary redirect URL or a client-supplied fragment.
	slug := formValue(r, "article_slug")
	if position, err := strconv.Atoi(formValue(r, "position")); err == nil && position > 0 && siteurl.ValidateArticleSlug(slug) == nil {
		return siteurl.ArticlePath(slug) + anchor + "-" + strconv.Itoa(position)
	}
	return articlePathOf(p) + anchor
}
