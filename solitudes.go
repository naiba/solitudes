package solitudes

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/mapping"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/patrickmn/go-cache"
	"github.com/yanyiwu/gojieba"
	"go.uber.org/dig"
	"golang.org/x/sync/singleflight"
	"gopkg.in/yaml.v3"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes/internal/databaselog"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
	_ "github.com/naiba/solitudes/pkg/blevejieba"
	"github.com/naiba/solitudes/pkg/egress"
)

// Constants
const (
	// CtxAccount is the authenticated database account, if one exists.
	CtxAccount = "account"
	// CtxTranslator 翻译
	CtxTranslator = "ct"
	// AuthCookie 用户认证使用的Cookie名
	AuthCookie = "i_like_solitude"
)

// SysVariable 全局变量
type SysVariable struct {
	// config is read through Config and replaced as a whole by SetConfig.
	// Saving settings wrote the running configuration over in place while
	// other requests read it, so a reader could see a half-written value.
	config    atomic.Pointer[model.Config]
	DB        *gorm.DB
	Cache     *cache.Cache
	Search    bleve.Index
	SafeCache *singleflight.Group
	Emojis    model.EmojiLibrary
}

// Config returns the running configuration. Treat it as read-only: to
// change a setting, change a copy and publish it with SetConfig.
func (s *SysVariable) Config() *model.Config { return s.config.Load() }

// SetConfig publishes a new pointer. Existing references keep their value.
// Each Config call loads the latest pointer, even within the same request.
func (s *SysVariable) SetConfig(config *model.Config) { s.config.Store(config) }

// WithConfig sets the configuration of a new SysVariable and returns it.
func (s *SysVariable) WithConfig(config *model.Config) *SysVariable {
	s.SetConfig(config)
	return s
}

const fullTextSearchIndexPath = "data/bleve"

// Injector 运行时依赖注入
var Injector *dig.Container

// System 全局变量
var System *SysVariable

// BuildVersion 构建版本
var BuildVersion = "_BuildVersion_"

const (
	// ArticleTemplateID represents the article template ID
	ArticleTemplateID byte = 1
	// PageTemplateID represents the page template ID
	PageTemplateID byte = 2
)

// Templates 文章模板
var Templates = map[byte]string{
	ArticleTemplateID: "Article template",
	PageTemplateID:    "Page template",
}

// TemplateIndex 模板索引
var TemplateIndex = map[byte]string{
	ArticleTemplateID: "article",
	PageTemplateID:    "page",
}

// PublicationType separates polls from notes and standalone pages from
// articles in both discovery views. The page template applies to articles.
func PublicationType(objectType string, templateID byte) string {
	switch objectType {
	case model.ObjectNote:
		return "note"
	case model.ObjectQuestion:
		return "question"
	}
	if templateID == PageTemplateID {
		return "page"
	}
	return "article"
}

type ArticleSearchDocument struct {
	Slug       string
	Version    uint
	Title      string
	Content    string
	Tags       []string
	Choices    string
	Kind       string
	Published  int64
	IsPrivate  bool
	Historical bool
}

// CurrentSearchDocument defines the searchable fields for indexing and
// validating hits. Use the same projection when reanalyzing stale hits
// so matches on fields such as the slug survive revalidation.
func CurrentSearchDocument(article *model.Article) ArticleSearchDocument {
	return newArticleSearchDocument(article, article.Version, article.Content)
}

func newArticleSearchDocument(article *model.Article, version uint, body string) ArticleSearchDocument {
	doc := ArticleSearchDocument{
		Version: version, Title: article.Title, IsPrivate: !article.Public(), Historical: version != article.Version,
		Kind: PublicationType(article.ObjectType, article.TemplateID), Published: article.CreatedAt.UnixMicro(),
	}
	// Private titles require a permission check at query time. Never persist
	// their slugs, tags, choices or body, even for a superseded revision.
	if !doc.IsPrivate && !doc.Historical {
		view := *article
		view.Content = body
		doc.Content = view.PublicPreview()
		// Match choices separately so a hit can be labeled as an option,
		// without indexing cached questions, votes or result counts.
		if view.ContentWarning == "" && view.ObjectType == model.ObjectQuestion && view.NotePoll.HasChoices() {
			doc.Choices = strings.Join(view.NotePoll.Choices, " · ")
		}
		doc.Slug = article.Slug
		doc.Tags = article.Tags
	}
	return doc
}

func indexArticleVersion(index bleve.Index, article *model.Article, version uint, content string) error {
	document := newArticleSearchDocument(article, version, content)
	indexID := fmt.Sprintf("%s.%d", article.ID, version)
	if err := index.Index(indexID, document); err != nil {
		return fmt.Errorf("failed to index article %s: %w", indexID, err)
	}
	return nil
}

func indexArticle(index bleve.Index, article *model.Article) error {
	for version := uint(1); version < article.Version; version++ {
		if err := indexArticleVersion(index, article, version, ""); err != nil {
			return err
		}
	}
	return indexArticleVersion(index, article, article.Version, article.Content)
}

// IndexArticle updates the full-text search document for an article. Private
// articles remain discoverable by title, but their body is never persisted in
// the search index.
func IndexArticle(article *model.Article) error {
	if System == nil || System.Search == nil {
		return fmt.Errorf("search index is not initialized")
	}
	return indexArticle(System.Search, article)
}

func newBleveSearch() (bleve.Index, error) {
	_, err := os.Stat(fullTextSearchIndexPath)
	var index bleve.Index
	if err != nil {
		mapping, err := NewSearchIndexMapping()
		if err != nil {
			return nil, err
		}
		index, err = bleve.New(fullTextSearchIndexPath, mapping)
		if err != nil {
			return nil, fmt.Errorf("failed to create new bleve index: %w", err)
		}
	} else {
		index, err = bleve.Open(fullTextSearchIndexPath)
		if err != nil {
			return nil, fmt.Errorf("failed to open bleve index: %w", err)
		}
	}
	count, err := index.DocCount()
	log.Println("Bleve: DocCount", count, err)
	return index, nil
}

// NewSearchIndexMapping analyzes every field with the jieba analyzer, which
// segments Chinese and keeps Latin words whole.
func NewSearchIndexMapping() (*mapping.IndexMappingImpl, error) {
	indexMapping := bleve.NewIndexMapping()
	indexMapping.DefaultAnalyzer = "jieba"
	if err := indexMapping.AddCustomTokenizer("jieba", map[string]interface{}{
		"type":         "jieba",
		"useHmm":       true,
		"tokenizeMode": float64(gojieba.SearchMode),
	}); err != nil {
		return nil, fmt.Errorf("failed to add custom tokenizer: %w", err)
	}
	if err := indexMapping.AddCustomAnalyzer("jieba", map[string]interface{}{
		"type":      "jieba",
		"tokenizer": "jieba",
	}); err != nil {
		return nil, fmt.Errorf("failed to add custom analyzer: %w", err)
	}
	return indexMapping, nil
}

func newCache() *cache.Cache {
	return cache.New(5*time.Minute, 10*time.Minute)
}

// openDatabaseConnections opens the database with PostgreSQL's JIT
// compilation off, unless the DSN sets jit itself. The site runs short
// queries; JIT starts on the planner's cost estimate, which is high for
// recursive queries such as the reader circle's, and spent 20 to 400 ms
// compiling queries that then ran in a few milliseconds.
//
// JIT is set on each connection once it is open. Sent as a startup
// parameter, it was refused by PgBouncer and other poolers ("unsupported
// startup parameter: jit"), and the site could not connect.
func openDatabaseConnections(dsn string) (*sql.DB, error) {
	config, jit, err := databaseConnectionConfig(dsn)
	if err != nil {
		return nil, err
	}
	return stdlib.OpenDB(*config, stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SELECT set_config('jit', $1, false)", jit)
		return err
	})), nil
}

// databaseConnectionConfig reads the DSN and returns, apart from the
// startup parameters, the JIT setting the connections use: off, unless
// the DSN sets it.
func databaseConnectionConfig(dsn string) (*pgx.ConnConfig, string, error) {
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, "", err
	}
	jit, set := config.RuntimeParams["jit"]
	if !set {
		jit = "off"
	}
	delete(config.RuntimeParams, "jit")
	return config, jit, nil
}

func newDatabase(conf *model.Config) (*gorm.DB, error) {
	if err := conf.ValidateDatabasePolicy(); err != nil {
		return nil, err
	}
	// The default GORM logger logs every missing record with query values; see databaselog.New.
	connections, err := openDatabaseConnections(conf.Database)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	if err := waitForPostgres(connections); err != nil {
		connections.Close()
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: connections}), &gorm.Config{DisableAutomaticPing: true, Logger: databaselog.New(os.Stdout, conf.Debug)})
	if err != nil {
		connections.Close()
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	// Text from other sites is stored as valid UTF-8 without NUL, wherever
	// it is written from (see model.KeepTextValid).
	model.KeepTextValid(db)
	if conf.Debug {
		db = db.Debug()
	}
	pool, _ := conf.DatabasePool.WithDefaults() // Validated before connecting.
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("configure database pool: %w", err)
	}
	sqlDB.SetMaxOpenConns(pool.MaxOpen)
	sqlDB.SetMaxIdleConns(pool.MaxIdle)
	sqlDB.SetConnMaxLifetime(time.Duration(pool.LifetimeSeconds) * time.Second)
	sqlDB.SetConnMaxIdleTime(time.Duration(pool.IdleSeconds) * time.Second)
	return db, nil
}

func newConfig() (*model.Config, error) {
	configFile := "data/conf.yml"
	content, err := os.ReadFile(configFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}
	var c model.Config
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	decoder.KnownFields(true)
	err = decoder.Decode(&c)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}
	c.ConfigFilePath = configFile

	themesRoot := "resource/themes"
	themes, err := theme.LoadThemes(themesRoot)
	if err != nil {
		log.Printf("load themes failed: %v", err)
		themes = &theme.ThemeList{}
	}

	availableSite := make(map[string]bool)
	for _, meta := range themes.Site {
		if meta.ID == "" {
			continue
		}
		availableSite[meta.ID] = true
	}
	availableAdmin := make(map[string]bool)
	for _, meta := range themes.Admin {
		if meta.ID == "" {
			continue
		}
		availableAdmin[meta.ID] = true
	}

	model.ApplyThemeFallback(&c, "cactus", "default", availableSite, availableAdmin)

	// 校验主题配置
	model.ValidateThemeConfigStartup(&c, themes)

	// 同步主题配置
	model.SyncThemeConfig(&c, themes)

	log.Printf("Config loaded successfully")
	return &c, nil
}

func newSystem(c *model.Config, d *gorm.DB, h *cache.Cache,
	s bleve.Index) *SysVariable {
	return (&SysVariable{
		DB:        d,
		Cache:     h,
		Search:    s,
		SafeCache: new(singleflight.Group),
	}).WithConfig(c)
}

func migrate() error {
	if err := initializeDatabase(System.DB); err != nil {
		return err
	}
	if err := System.Emojis.Initialize(System.DB); err != nil {
		return fmt.Errorf("initialize custom emoji: %w", err)
	}
	if err := reconcileArticleComments(System.DB); err != nil {
		return fmt.Errorf("reconcile article comments: %w", err)
	}
	if err := recoverSearchDocuments(); err != nil {
		log.Printf("Search recovery failed: %v", err)
	}
	return nil
}

func initializeDatabase(db *gorm.DB) error {
	if err := db.AutoMigrate(&model.AuditEvent{}, &model.LoginSummary{}); err != nil {
		return fmt.Errorf("migrate security audit: %w", err)
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.AuditEvent{
		ID: "audit-initialized", Action: "audit.enabled", Outcome: "success", CreatedAt: time.Now().UTC(),
	}).Error; err != nil {
		return fmt.Errorf("initialize security audit: %w", err)
	}
	if err := db.Exec("CREATE EXTENSION IF NOT EXISTS \"uuid-ossp\";").Error; err != nil {
		return fmt.Errorf("failed to create uuid-ossp extension: %w", err)
	}
	// Managed databases may reserve extension installation for their
	// operator. ILIKE still works when the optional accelerator is absent.
	if err := db.Exec("CREATE EXTENSION IF NOT EXISTS pg_trgm").Error; err != nil {
		log.Printf("Comment search could not enable pg_trgm: %v", err)
	}
	if err := migratePublicationTypes(db); err != nil {
		return fmt.Errorf("migrate publication types: %w", err)
	}
	if err := migrateNoteTitles(db); err != nil {
		return fmt.Errorf("migrate short post titles: %w", err)
	}
	// RemotePost comes before Comment: comments of reply pages refer to it.
	if err := db.AutoMigrate(&model.Account{}, &model.LoginSession{}, &model.EmailAction{}, &model.ExternalIdentity{}, &model.Passkey{}, &model.PasskeyCeremony{}, &model.OAuthAttempt{}, &model.OIDCClient{}, &model.OIDCConsent{}, &model.OIDCAuthRequest{}, &model.OIDCAccessToken{}, &model.OIDCRefreshToken{}, &model.OIDCSigningKey{}, &model.OIDCCryptoKey{}, &model.Article{}, &model.ArticleLike{}, &model.ArticleAction{}, &model.ContentReport{}, &model.CommentReaction{}, &model.ArticleHistory{}, &model.RedirectRule{}, &model.RemoteObjectRevocation{}, &model.RemotePost{}, &model.SavedRemotePost{}, &model.RemotePostRecipient{}, &model.Comment{}, &model.FeedVisit{}, &model.OperationDay{}, &model.Webmention{}, &model.SentWebmention{}, &model.OutgoingWebmention{}, &model.ActorKey{}, &model.FediverseFollower{}, &model.InstanceEmoji{}, &model.FederatedStatus{}, &model.StatusRecipient{}, &model.PollVote{}, &model.NoteVote{}, &model.RemoteBallot{}, &model.ReaderPollAccess{}, &model.QuoteGrant{}, &model.RemoteActor{}, &model.FediverseDelivery{}, &model.DiscardedCreate{}, &model.DeliveredNote{}, &model.FediverseBlock{},
		&model.FollowedSource{}, &model.FeedSource{}, &model.RemotePostOrigin{}, &model.RemoteReaction{}, &model.OutgoingCharge{}, &model.FormSubmission{}); err != nil {
		return fmt.Errorf("failed to auto migrate models: %w", err)
	}
	if err := model.MigrateArticleReports(db); err != nil {
		return fmt.Errorf("migrate article reports: %w", err)
	}
	if err := model.MigrateSourceGroups(db); err != nil {
		return fmt.Errorf("migrate subscription groups: %w", err)
	}
	if err := model.MigrateDatabasePolicy(db); err != nil {
		return err
	}
	if err := model.InitializeReaderIdentities(db); err != nil {
		return err
	}
	return model.MigrateNotifications(db)
}

func MaintainDatabase() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	count, err := model.MaintainDatabase(ctx, System.DB, time.Now().UTC(), System.Config().AuditRetentionDays)
	if err != nil {
		log.Printf("Database maintenance failed after removing %d expired records: %v", count, err)
		return
	}
	log.Printf("Database maintenance removed %d expired records", count)
	pruned, err := model.PruneFederationRecords(ctx, System.DB, time.Now().UTC())
	if err != nil {
		log.Printf("Federation record cleanup failed: %v", err)
		return
	}
	log.Printf("Federation record cleanup removed %d finished records", pruned)
	// Followed content and cached remote accounts are cleaned by the
	// router (maintainRemoteContent), which forgets their pictures.
}

func provide() error {
	var providers = []interface{}{
		newCache,
		newConfig,
		newDatabase,
		newSystem,
		newBleveSearch,
	}
	for _, provider := range providers {
		if err := Injector.Provide(provider); err != nil {
			return fmt.Errorf("failed to provide %T: %w", provider, err)
		}
	}
	if err := Injector.Invoke(func(s *SysVariable) {
		System = s
	}); err != nil {
		return fmt.Errorf("failed to invoke system initialization: %w", err)
	}
	return nil
}

// BuildArticleIndex 重建索引
func BuildArticleIndex() {
	System.Search.Close()
	if err := os.RemoveAll(fullTextSearchIndexPath); err != nil {
		panic(err)
	}
	var err error
	System.Search, err = newBleveSearch()
	if err != nil {
		panic(err)
	}
	if err := indexAllArticles(System.Search, System.DB); err != nil {
		log.Printf("Failed to rebuild the search index: %v\n", err)
	}
	num, err := System.Search.DocCount()
	log.Printf("Doc indexed %d %+v\n", num, err)
}

// articleIndexBatchSize is how many documents go to the index in one batch,
// and how many rows are read at a time.
const articleIndexBatchSize = 200
const searchSchema = "publication-tags-kind-and-date"

// indexAllArticles indexes every article and every revision, a batch at a
// time. One document per batch, as before, made the index write and merge
// a segment for each: 10,000 articles took over six minutes. All rows were
// also read at once, revisions each with a copy of their article.
func indexAllArticles(index bleve.Index, db *gorm.DB) error {
	batch := index.NewBatch()
	add := func(article *model.Article, version uint, content string) error {
		indexID := fmt.Sprintf("%s.%d", article.ID, version)
		if err := batch.Index(indexID, newArticleSearchDocument(article, version, content)); err != nil {
			return fmt.Errorf("index article %s: %w", indexID, err)
		}
		if batch.Size() < articleIndexBatchSize {
			return nil
		}
		if err := index.Batch(batch); err != nil {
			return err
		}
		batch.Reset()
		return nil
	}
	var articles []model.Article
	if err := db.FindInBatches(&articles, articleIndexBatchSize, func(*gorm.DB, int) error {
		for i := range articles {
			if err := add(&articles[i], articles[i].Version, articles[i].Content); err != nil {
				return err
			}
		}
		return nil
	}).Error; err != nil {
		return err
	}
	// Revisions have no single-column key to page by: (article_id, version)
	// is.
	afterArticle, afterVersion := "", uint(0)
	for {
		var histories []model.ArticleHistory
		query := db.Preload("Article").Order("article_id, version").Limit(articleIndexBatchSize)
		if afterArticle != "" {
			query = query.Where("(article_id, version) > (?, ?)", afterArticle, afterVersion)
		}
		if err := query.Find(&histories).Error; err != nil {
			return err
		}
		for i := range histories {
			if histories[i].Article.ID == "" {
				log.Printf("Failed to index article history %s.%d: article not found\n", histories[i].ArticleID, histories[i].Version)
				continue
			}
			if err := add(&histories[i].Article, histories[i].Version, histories[i].Content); err != nil {
				return err
			}
		}
		if len(histories) < articleIndexBatchSize {
			break
		}
		afterArticle, afterVersion = histories[len(histories)-1].ArticleID, histories[len(histories)-1].Version
	}
	if batch.Size() > 0 {
		if err := index.Batch(batch); err != nil {
			return err
		}
	}
	// Record only fully written rebuilds, including manual rebuilds.
	return index.SetInternal([]byte(searchSchema), []byte("1"))
}

func Init() {
	BuildVersion = BuildVersion[:8]
	Injector = dig.New()
	if err := provide(); err != nil {
		log.Fatalf("Initialization failed (DI): %v", err)
	}
	if err := egress.Configure(System.Config().Egress.Proxy); err != nil {
		log.Printf("Outgoing proxy is invalid, no request to other servers will be made: %v", err)
	} else if !egress.Configured() {
		log.Println("No outgoing proxy is configured: the site will not contact other servers until one is set")
	}
	if System.DB != nil {
		if err := migrate(); err != nil {
			log.Fatalf("Database migration failed: %v", err)
		}
		if err := requireAdministrator(System.DB); err != nil {
			log.Fatal(err)
		}
	}
}
