package model

import (
	"fmt"
	"strings"
	"time"

	"github.com/88250/lute"
	"github.com/88250/lute/ast"
	"github.com/88250/lute/parse"
	"github.com/88250/lute/render"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"gorm.io/gorm"

	"github.com/naiba/solitudes/pkg/content"
)

// ArticleTOC 文章标题
type ArticleTOC struct {
	Title     string
	Slug      string
	SubTitles []*ArticleTOC `gorm:"-"`
	Parent    *ArticleTOC   `gorm:"-"`
	Level     int           `gorm:"-"`
}

// SibilingArticle 相邻文章
type SibilingArticle struct {
	Next Article
	Prev Article
}

// Article 文章表
type Article struct {
	InteractionTotals *ArticleInteractionTotals `gorm:"-" json:"-" form:"-"`
	ID                string                    `gorm:"type:uuid;primary_key;default:uuid_generate_v4()"`
	AuthorID          *string                   `gorm:"type:uuid"`
	Author            Account                   `gorm:"foreignKey:AuthorID" json:"-"`
	UpdatedByID       *string                   `gorm:"type:uuid"`
	UpdatedBy         Account                   `gorm:"foreignKey:UpdatedByID;constraint:OnDelete:RESTRICT" json:"-"`
	CreatedAt         time.Time
	UpdatedAt         time.Time

	Slug           string `form:"slug" validate:"required" gorm:"uniqueIndex;not null"`
	Title          string `form:"title" validate:"required"`
	ContentWarning string `gorm:"not null;default:''"`
	Content        string `form:"content" validate:"required" gorm:"type:text"`
	ObjectType     string `gorm:"type:varchar(16);not null;default:Article;index" form:"-"`
	TemplateID     byte   `form:"template" validate:"required"`
	IsBook         bool   `form:"is_book"`
	RawTags        string `form:"tags" gorm:"-"`
	// Tags is declared with the name PostgreSQL reports for the type: as
	// "varchar(255)[]" it never matched, and every start altered the column
	// and rebuilt its GIN index under an exclusive lock on articles.
	Tags       pq.StringArray    `gorm:"index:idx_articles_tags_gin,type:gin;type:character varying(255)[]" validate:"-" form:"-"`
	ReadNum    uint              `gorm:"default:0;"`
	CommentNum uint              `gorm:"default:0;"`
	Version    uint              `gorm:"default:1;"`
	BookRefer  *string           `form:"book_refer" validate:"omitempty,uuid4" gorm:"type:uuid;index;default:NULL"`
	Visibility ArticleVisibility `form:"visibility" gorm:"type:varchar(16);not null;default:public;index"`
	// A numeric title can be handwritten, even when it matches the slug.
	// Only the publisher knows whether it generated both values.
	GeneratedNoteTitle bool `gorm:"not null;default:false" form:"-" json:"-"`
	OutgoingQuote      `gorm:"embedded;embeddedPrefix:outgoing_" form:"-" json:"-"`
	NotePoll           *Poll `gorm:"serializer:json;type:jsonb" form:"-" json:"-"`
	Pinned             bool  `gorm:"not null;default:false" form:"-"`
	DisableComment     bool  `form:"disable_comment"`
	// FederationGeneration counts the times the article left the public.
	// Leaving it, the article and its comments are deleted on other
	// servers, and Mastodon keeps a tombstone for each deleted object id:
	// published again under the same ids, they were dropped there. Past 0,
	// the ids carry the generation (see articleObjectID).
	FederationGeneration int `gorm:"not null;default:0" form:"-" json:"-"`
	// Verified public handles for this revision. Serving or retrying an
	// object must never perform discovery or silently change its audience.
	FederationMentions map[string]string `gorm:"serializer:json;type:jsonb" form:"-" json:"-"`
	// Display URLs for this request only. FederationMentions retains the
	// actor IDs used for delivery even when a profile URL changes.
	MentionProfiles map[string]string `gorm:"-" form:"-" json:"-"`
	// Pending discovery belongs to this publication. A replacement save or
	// deletion cancels it without leaving an independent job behind.
	MentionRetries       []ArticleMentionRetry `gorm:"serializer:json;type:jsonb" form:"-" json:"-"`
	MentionNextAttemptAt *time.Time            `gorm:"index:idx_article_mentions_due,where:mention_next_attempt_at IS NOT NULL" form:"-" json:"-"`
	MentionFailures      int                   `gorm:"not null;default:0" form:"-" json:"-"`
	// CommentsClosedAt is when comments were last closed. Fediverse replies
	// and Webmentions still arrive afterwards; those received later are held
	// (HeldWhileClosed) and shown once comments open again.
	CommentsClosedAt *time.Time `form:"-" json:"-"`

	Comments         []*Comment        `gorm:"foreignKey:ArticleID"`
	ArticleHistories []*ArticleHistory `gorm:"foreignKey:ArticleID"`
	Toc              []*ArticleTOC     `gorm:"-"`
	Chapters         []*Article        `gorm:"foreignkey:BookRefer" form:"-" validate:"-"`
	Book             *Article          `gorm:"-" validate:"-" form:"-"`
	SibilingArticle  *SibilingArticle  `gorm:"-" validate:"-" form:"-"`

	// for form
	NewVersion uint `gorm:"-" form:"new_version"`
}

// ArticleIndex index data
type ArticleIndex struct {
	Slug    string
	Version float64
	Title   string
}

// GetIndexID get index data id
func (t Article) GetIndexID() string {
	return fmt.Sprintf("%s.%d", t.ID, t.Version)
}

// BeforeSave hook
func (t *Article) BeforeSave(tx *gorm.DB) (err error) {
	if t.Visibility == "" {
		t.Visibility = VisibilityPublic
	}
	if !t.Visibility.Valid() {
		return fmt.Errorf("invalid article visibility %q", t.Visibility)
	}
	t.ParseTags()
	if t.NotePoll != nil {
		// Searching raw Markdown would let an editor probe restricted text
		// through result counts. Refresh only the anonymous excerpt on save.
		poll := *t.NotePoll
		poll.PublicQuestion = t.PublicExcerpt(PollQuestionLength)
		t.NotePoll = &poll
	}
	return nil
}

const PollQuestionLength = 160

// ParseTags fills Tags from RawTags, as saving does. What is prepared from
// an article before it is saved (its fediverse activities) needs it.
func (t *Article) ParseTags() {
	t.RawTags = strings.TrimSpace(t.RawTags)
	t.parseRawTags()
}

func (t *Article) PreviousVersions() []uint {
	var versions []uint
	for v := t.Version; v > 1 && len(versions) < 100; v-- {
		versions = append(versions, v-1)
	}
	return versions
}

func (t *Article) parseRawTags() {
	if t.RawTags == "" {
		t.Tags = nil
		return
	}
	// 去重并过滤空标签
	tags := strings.Split(t.RawTags, ",")
	t.Tags = lo.Uniq(lo.Filter(tags, func(item string, index int) bool {
		return strings.TrimSpace(item) != ""
	}))
}

// AfterFind hook
func (t *Article) AfterFind(tx *gorm.DB) (err error) {
	t.RawTags = strings.Join(t.Tags, ",")
	t.redactForQuery(tx)
	return nil
}

// ObjectType uses ActivityStreams vocabulary. Both short forms share an
// archive, while tags can be added or removed independently of publication.
const (
	ObjectArticle  = "Article"
	ObjectNote     = "Note"
	ObjectQuestion = "Question"
)

func (t Article) IsShortPost() bool {
	return t.ObjectType == ObjectNote || t.ObjectType == ObjectQuestion
}

// PublicPreview omits hidden paragraphs and spoilers from discovery surfaces.
// A warning is itself part of the post and must respect its visibility.
func (t Article) PublicPreview() string {
	if !t.Public() {
		return ""
	}
	if t.ContentWarning != "" {
		return t.ContentWarning
	}
	filtered := t.ContentFor(nil, nil)
	if t.IsShortPost() {
		return content.WithoutSpoilers(filtered)
	}
	return filtered
}

// PublicExcerpt preserves literal markup in a plain-text warning.
func (t Article) PublicExcerpt(limit int) string {
	if limit <= 0 {
		return ""
	}
	body := t.PublicPreview()
	if t.ContentWarning == "" {
		return content.Excerpt(body, limit)
	}
	if label := []rune(body); len(label) > limit {
		return string(label[:limit]) + "…"
	}
	return body
}

// GenTOC 生成标题树
func (t *Article) GenTOC() {
	t.Toc = nil
	// The table of contents is outside the collapsed post.
	if t.ContentWarning != "" {
		return
	}
	engine := lute.New()
	engine.SetHeadingID(true)
	tree := parse.Parse(t.ID, []byte(t.Content), engine.ParseOptions)
	var stack []*ArticleTOC
	ast.Walk(tree.Root, func(n *ast.Node, entering bool) ast.WalkStatus {
		if !entering || n.Type != ast.NodeHeading {
			return ast.WalkContinue
		}
		toc := &ArticleTOC{Title: n.Text(), Slug: render.HeadingID(n), Level: n.HeadingLevel}
		for len(stack) > 0 && stack[len(stack)-1].Level >= toc.Level {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			t.Toc = append(t.Toc, toc)
		} else {
			toc.Parent = stack[len(stack)-1]
			toc.Parent.SubTitles = append(toc.Parent.SubTitles, toc)
		}
		stack = append(stack, toc)
		return ast.WalkSkipChildren
	})
}

// CommentsClosedDate returns when comments were closed, or the zero time when
// they are open or the date is unknown, so templates can print it directly.
func (a Article) CommentsClosedDate() time.Time {
	if !a.DisableComment || a.CommentsClosedAt == nil {
		return time.Time{}
	}
	return *a.CommentsClosedAt
}

// ArticleMentionRetry contains only a handle visible to anonymous readers.
type ArticleMentionRetry struct {
	Handle string
	// Once WebFinger succeeds, retries cannot switch to a new owner.
	ActorID           string
	Attempts          int
	LocalFailureSince *time.Time
	Next              time.Time
}

// ArticleInteractionTotals is populated in one query for a public list.
type ArticleInteractionTotals struct {
	ID            string
	Likes, Shares int64
}

// ArticleLike is a local favourite. Reactions from other servers retain
// their own delivery identities and moderation state in Webmention.
type ArticleLike struct {
	ID        string   `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	ArticleID string   `gorm:"type:uuid;not null;uniqueIndex:idx_article_liker"`
	Article   *Article `gorm:"constraint:OnDelete:CASCADE"`
	AccountID string   `gorm:"type:uuid;not null;uniqueIndex:idx_article_liker;index"`
	Account   *Account `gorm:"constraint:OnDelete:CASCADE"`
	CreatedAt time.Time
}
