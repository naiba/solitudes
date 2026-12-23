package router

import (
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	ut "github.com/go-playground/universal-translator"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"

	"github.com/88250/lute"
	"github.com/88250/lute/ast"
	luteHtml "github.com/88250/lute/html"
	luteRender "github.com/88250/lute/render"
	luteUtil "github.com/88250/lute/util"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-playground/locales"
	gv "github.com/go-playground/validator/v10"
	html "github.com/gofiber/template/html/v2"
	"github.com/samber/lo"
	"github.com/spf13/afero"
	"gopkg.in/yaml.v3"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/content"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/translator"
	"github.com/naiba/solitudes/pkg/usercontent"
)

var luteEngine = lute.New()
var validator = gv.New()

func init() {
	luteEngine.SetCodeSyntaxHighlight(false)
	luteEngine.SetHeadingAnchor(true)
	luteEngine.SetHeadingID(true)
	luteEngine.SetSub(true)
	luteEngine.SetSup(true)
	luteEngine.SetAutoSpace(true)
	// Lute's own AutoSpace is quadratic in the length of a text node; the
	// same spacing in linear time (see renderAutoSpacedText).
	luteEngine.Md2HTMLRendererFuncs[ast.NodeText] = renderAutoSpacedText

	// Preserve instance shortcodes through Markdown. The site expands them
	// after filtering, while ActivityPub needs the original text and tag.
	luteEngine.Md2HTMLRendererFuncs[ast.NodeEmoji] = func(n *ast.Node, entering bool) (string, ast.WalkStatus) {
		if entering && solitudes.System != nil && n.FirstChild != nil {
			alias := n.FirstChild.ChildByType(ast.NodeEmojiAlias)
			if alias != nil && solitudes.System.Emojis.Owns(strings.Trim(string(alias.Tokens), ":")) {
				return string(luteHtml.EscapeHTML(alias.Tokens)), ast.WalkSkipChildren
			}
		}
		return "", ast.WalkContinue
	}

	// 图片渲染：注入 loading="lazy" 属性
	luteEngine.Md2HTMLRendererFuncs[ast.NodeImage] = func(n *ast.Node, entering bool) (string, ast.WalkStatus) {
		if entering {
			dest := n.ChildByType(ast.NodeLinkDest)
			if dest == nil {
				return "", ast.WalkSkipChildren
			}
			attrs := [][]string{
				{"src", luteUtil.BytesToStr(luteHtml.EscapeHTML(dest.Tokens))},
				{"alt", luteUtil.BytesToStr(luteHtml.EscapeHTML([]byte(n.Text())))},
				{"loading", "lazy"},
			}
			if title := n.ChildByType(ast.NodeLinkTitle); nil != title && nil != title.Tokens {
				attrs = append(attrs, []string{"title", luteUtil.BytesToStr(luteHtml.EscapeHTML(title.Tokens))})
			}
			return renderTag("img", attrs, true), ast.WalkSkipChildren
		}
		return "", ast.WalkSkipChildren
	}

	// 标题渲染：为 heading anchor 注入 aria-label 属性
	// 围栏代码块的 info 字符串：Lute 把它原样拼进 <code class="language-...">，
	// 不转义引号。info 里带一个 " 就能跳出 class 属性，写进事件处理器甚至新的标签，
	// 编辑者据此可以在管理员浏览文章时执行脚本。渲染到这个节点时先把它转义掉；
	// 节点本身不输出内容，后面的代码节点读到的就是转义后的 info。
	luteEngine.Md2HTMLRendererFuncs[ast.NodeCodeBlockFenceInfoMarker] = func(n *ast.Node, entering bool) (string, ast.WalkStatus) {
		if entering {
			n.CodeBlockInfo = luteHtml.EscapeHTML(n.CodeBlockInfo)
		}
		return "", ast.WalkContinue
	}

	luteEngine.Md2HTMLRendererFuncs[ast.NodeHeading] = func(n *ast.Node, entering bool) (string, ast.WalkStatus) {
		headingLevel := " 123456"
		level := headingLevel[n.HeadingLevel : n.HeadingLevel+1]
		if entering {
			id := luteRender.HeadingID(n)
			return "<h" + level + " id=\"" + id + "\">", ast.WalkContinue
		}
		id := luteRender.HeadingID(n)
		anchor := renderTag("a", [][]string{
			{"id", "vditorAnchor-" + id},
			{"class", "vditor-anchor"},
			{"href", "#" + id},
			{"aria-label", id},
		}, false)
		svg := `<svg viewBox="0 0 16 16" version="1.1" width="16" height="16" aria-hidden="true"><path fill-rule="evenodd" d="M4 9h1v1H4c-1.5 0-3-1.69-3-3.5S2.55 3 4 3h4c1.45 0 3 1.69 3 3.5 0 1.41-.91 2.72-2 3.25V8.59c.58-.45 1-1.27 1-2.09C10 5.22 8.98 4 8 4H4c-.98 0-2 1.22-2 2.5S3 9 4 9zm9-3h-1v1h1c1 0 2 1.22 2 2.5S13.98 12 13 12H9c-.98 0-2-1.22-2-2.5 0-.83.42-1.64 1-2.09V6.25c-1.09.53-2 1.84-2 3.25C6 11.31 7.55 13 9 13h4c1.45 0 3-1.69 3-3.5S14.5 6 13 6z"></path></svg>`
		return anchor + svg + "</a></h" + level + ">\n", ast.WalkContinue
	}

	luteEngine.Md2HTMLRendererFuncs[ast.NodeLink] = func(n *ast.Node, entering bool) (string, ast.WalkStatus) {
		if entering {
			dest := n.ChildByType(ast.NodeLinkDest)
			if dest == nil {
				return "", ast.WalkContinue
			}
			destStr := string(dest.Tokens)
			// External links in rendered Markdown are direct: a Webmention
			// receiver verifies that the source page links to the target, and
			// a /r/go link made every sent Webmention fail that check.
			attrs := [][]string{{"href", luteUtil.BytesToStr(luteHtml.EscapeHTML(dest.Tokens))}}
			if isExternalLink(destStr) {
				attrs = append(attrs, []string{"target", "_blank"}, []string{"rel", "noopener noreferrer"})
			}
			if title := n.ChildByType(ast.NodeLinkTitle); nil != title && nil != title.Tokens {
				attrs = append(attrs, []string{"title", luteUtil.BytesToStr(luteHtml.EscapeHTML(title.Tokens))})
			}
			tag := renderTag("a", attrs, false)
			// [](...) has no LinkText node. Only fill adjacent brackets so
			// image, code and styled anchors retain their original content.
			if open := n.ChildByType(ast.NodeOpenBracket); open != nil && open.Next != nil && open.Next.Type == ast.NodeCloseBracket && validateFetchURL(destStr) == nil {
				tag += string(luteHtml.EscapeHTML([]byte(usercontent.ReadableLinkText(destStr))))
			}
			return tag, ast.WalkContinue
		}
		return "</a>", ast.WalkContinue
	}

	// 文本就是网址本身的链接（裸 URL、<url>、www. 自动链接）改为展示可读的缩略网址。
	luteEngine.Md2HTMLRendererFuncs[ast.NodeLinkText] = func(n *ast.Node, entering bool) (string, ast.WalkStatus) {
		if !entering {
			return "", ast.WalkContinue
		}
		text := string(n.Tokens)
		if n.Parent != nil && n.Parent.Type == ast.NodeLink {
			if dest := n.Parent.ChildByType(ast.NodeLinkDest); dest != nil {
				destStr := string(dest.Tokens)
				if destStr == text || destStr == "http://"+text {
					return string(luteHtml.EscapeHTML([]byte(usercontent.ReadableLinkText(destStr)))), ast.WalkContinue
				}
			}
		}
		// 与 Lute 默认的链接文本渲染保持一致（开启了 AutoSpace）。
		return string(luteHtml.EscapeHTML([]byte(luteEngine.Space(text)))), ast.WalkContinue
	}
}

// themeResourcePath 返回主题资源的物理路径。
func themeResourcePath(kind, theme, subDir string) string {
	if theme == "" {
		if kind == "admin" {
			theme = "default"
		} else {
			theme = "cactus"
		}
	}
	return filepath.Join("resource", "themes", kind, theme, subDir)
}

// ThemeTemplateRoot returns the path to the templates for a given theme.
func ThemeTemplateRoot(kind, name string) string {
	return themeResourcePath(kind, name, "templates")
}

// ThemeStaticRoot constructs the path to the static assets for a given theme.
func ThemeStaticRoot(kind, name string) string {
	return themeResourcePath(kind, name, "static")
}

var themeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// themeStaticHandler handles static file requests dynamically based on kind and theme
func themeStaticHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	kind := routeParam(httpRequest, "kind")
	themeName := routeParam(httpRequest, "theme")
	relativePath := routeParam(httpRequest, "*")

	if (kind != "site" && kind != "admin") || !themeNamePattern.MatchString(themeName) {
		return page404(writer, httpRequest)
	}

	// 拒绝目录列表请求（如 /static/site/cactus/ 或 /static/site/cactus/css/）
	if relativePath == "" || strings.HasSuffix(relativePath, "/") {
		return page404(writer, httpRequest)
	}

	// URL wildcard 必须在主题静态目录内解析，不能再拼成宿主路径后 SendFile。
	staticRoot, err := os.OpenRoot(ThemeStaticRoot(kind, themeName))
	if err != nil {
		return page404(writer, httpRequest)
	}
	defer staticRoot.Close()

	assetFile, err := staticRoot.Open(relativePath)
	if err != nil {
		return page404(writer, httpRequest)
	}

	assetInfo, err := assetFile.Stat()
	if err != nil || assetInfo.IsDir() || assetInfo.Size() > int64(^uint(0)>>1) {
		assetFile.Close()
		return page404(writer, httpRequest)
	}

	writer.Header().Set("Cache-Control", "public, max-age=2592000")
	setContentType(writer, filepath.Ext(relativePath))
	return sendStream(writer, httpRequest, assetFile, int(assetInfo.Size()))
}

// uploadStaticHandler serves only files inside data/upload, including when
// the directory contains an unexpected symlink.
func uploadStaticHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	relativePath := routeParam(httpRequest, "*")
	if relativePath == "" || strings.HasSuffix(relativePath, "/") {
		return page404(writer, httpRequest)
	}
	root, err := os.OpenRoot("data/upload")
	if err != nil {
		return page404(writer, httpRequest)
	}
	defer root.Close()
	file, err := root.Open(relativePath)
	if err != nil {
		return page404(writer, httpRequest)
	}
	info, err := file.Stat()
	if err != nil || info.IsDir() || info.Size() > int64(^uint(0)>>1) {
		file.Close()
		return page404(writer, httpRequest)
	}
	writer.Header().Set("Cache-Control", "public, max-age=2592000")
	setContentType(writer, filepath.Ext(relativePath))
	return sendStream(writer, httpRequest, file, int(info.Size()))
}

// These paths select the layout and translation catalog only. Authorization
// belongs to each route group, including the two sets of publishing routes.
func isPersonalPath(path string) bool {
	return path == "/account" || strings.HasPrefix(path, "/account/") ||
		path == "/following" || strings.HasPrefix(path, "/following/") || path == "/authorize_interaction"
}

func isWorkspacePath(path string) bool {
	return path == "/admin" || strings.HasPrefix(path, "/admin/") || isPersonalPath(path)
}

func isExternalLink(urlStr string) bool {
	if strings.HasPrefix(urlStr, "http://") || strings.HasPrefix(urlStr, "https://") {
		parsed, err := url.Parse(urlStr)
		if err != nil {
			return false
		}
		if solitudes.System != nil && solitudes.System.Config().Site.Domain != "" {
			siteHost := solitudes.System.Config().Site.Domain
			linkHost := parsed.Host
			if idx := strings.Index(linkHost, ":"); idx != -1 {
				linkHost = linkHost[:idx]
			}
			if idx := strings.Index(siteHost, ":"); idx != -1 {
				siteHost = siteHost[:idx]
			}
			return linkHost != siteHost
		}
		return true
	}
	return false
}

// renderTag 生成 HTML 标签
func renderTag(name string, attrs [][]string, selfClosing bool) string {
	var sb strings.Builder
	sb.WriteString("<")
	sb.WriteString(name)
	for _, attr := range attrs {
		sb.WriteString(" ")
		sb.WriteString(attr[0])
		sb.WriteString("=\"")
		sb.WriteString(attr[1])
		sb.WriteString("\"")
	}
	if selfClosing {
		sb.WriteString(" /")
	}
	sb.WriteString(">")
	return sb.String()
}

func mdRender(id string, raw string) string {
	return luteEngine.MarkdownStr(id, raw)
}

// clipText shortens text to at most limit characters. Text that had to be cut
// ends with an ellipsis, which counts towards the limit. A bare prefix
// ("…A thoughtful conversation. A tho") gave the reader no sign that the
// excerpt stopped mid-word.
func clipText(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return strings.TrimRightFunc(string(runes[:limit-1]), unicode.IsSpace) + "…"
}

func mdExcerpt(markdown string, maxLen int) string {
	return content.Excerpt(markdown, maxLen)
}

// DynamicEngine wraps the actual html engine to allow hot-reloading
type DynamicEngine struct {
	// mu guards engine and the translation catalogs published with it. A
	// theme switch replaced them while requests rendered; it also replaced
	// them one after the other, and a request could render one theme's
	// templates with the other theme's wording. A request takes both
	// together when it starts (see trans).
	mu     sync.RWMutex
	engine *html.Engine
}

func (d *DynamicEngine) current() *html.Engine {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.engine
}

// snapshot returns the engine and the catalogs published together.
func (d *DynamicEngine) snapshot() (engine *html.Engine, site, admin *ut.UniversalTranslator) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	site, admin = translator.Catalogs()
	return d.engine, site, admin
}

// publish makes an engine and its catalogs the ones requests use.
func (d *DynamicEngine) publish(engine *html.Engine, site, admin *ut.UniversalTranslator) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.engine = engine
	translator.Publish(site, admin)
}

func (d *DynamicEngine) Load() error {
	engine := d.current()
	if engine == nil {
		return nil
	}
	return engine.Load()
}

func (d *DynamicEngine) Render(out io.Writer, template string, binding interface{}, layout ...string) error {
	engine := d.current()
	if engine == nil {
		return fmt.Errorf("template engine not initialized")
	}
	return engine.Render(out, template, binding, layout...)
}

var globalDynamicEngine = &DynamicEngine{}

// LoadTemplates initializes or reloads the template engine with current theme configurations
func LoadTemplates() error {
	siteTheme := solitudes.System.Config().Site.Theme
	adminTheme := solitudes.System.Config().Admin.Theme
	siteTemplateRoot := ThemeTemplateRoot("site", siteTheme)
	adminTemplateRoot := ThemeTemplateRoot("admin", adminTheme)

	// Built now, published with the templates below.
	siteCatalog, adminCatalog := translator.Build(siteTheme, adminTheme)

	// 使用 afero 创建带前缀的合并文件系统
	// site/* -> siteTemplateRoot/*, admin/* -> adminTemplateRoot/*
	baseFs := afero.NewMemMapFs()
	osFs := afero.NewOsFs()

	// 将 site 模板挂载到 site/ 前缀下
	siteFs := afero.NewBasePathFs(osFs, siteTemplateRoot)
	afero.Walk(siteFs, "", func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		content, _ := afero.ReadFile(siteFs, path)
		afero.WriteFile(baseFs, "site/"+path, content, info.Mode())
		return nil
	})

	// 将 admin 模板挂载到 admin/ 前缀下
	adminFs := afero.NewBasePathFs(osFs, adminTemplateRoot)
	afero.Walk(adminFs, "", func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		content, _ := afero.ReadFile(adminFs, path)
		afero.WriteFile(baseFs, "admin/"+path, content, info.Mode())
		return nil
	})

	newEngine := html.NewFileSystem(http.FS(afero.NewIOFS(baseFs)), ".html")
	setFuncMap(newEngine)

	// 加载模板
	if err := newEngine.Load(); err != nil {
		return fmt.Errorf("failed to load templates: %w", err)
	}

	if solitudes.System.Config().Debug {
		newEngine.Reload(true)
		newEngine.Debug(true)
	}

	globalDynamicEngine.publish(newEngine, siteCatalog, adminCatalog)
	log.Printf("Templates loaded from site=%s, admin=%s", siteTemplateRoot, adminTemplateRoot)
	return nil
}

// ReloadTemplates reloads the template engine (for theme switching)
func ReloadTemplates() error {
	return LoadTemplates()
}

// newApp builds the HTTP application so browser tests can serve the real
// routes against an isolated database without modifying the production config.
func newApp() *chi.Mux {
	return newAppWithRoutes(nil)
}

func newAppWithRoutes(extraRoutes func(chi.Router)) *chi.Mux {
	// 加载模板
	if err := LoadTemplates(); err != nil {
		log.Printf("Warning: Failed to load templates: %v", err)
	}
	activeOIDCProvider = nil
	if provider, err := newOIDCProvider(); err != nil {
		log.Printf("OIDC provider unavailable: %v", err)
	} else {
		activeOIDCProvider = provider
	}

	app := chi.NewRouter()
	app.Use(serviceHealth)
	app.Use(requestLifecycle(globalDynamicEngine, applicationError), prepareRoutePath, middleware.GetHead)
	app.Use(before(canonicalURLRedirect), securityHeaders, auditMiddleware)
	if solitudes.System.Config().Debug {
		app.Use(requestAccessLog)
	}
	// Protocol authentication is independent of browser sessions and CSRF checks.
	if activeOIDCProvider != nil {
		for _, path := range []string{"/.well-known", "/authorize", "/oauth", "/userinfo", "/revoke", "/end_session", "/keys", "/healthz", "/ready"} {
			app.Handle(path, serveEndpoint(oidcHTTPHandler(activeOIDCProvider)))
			app.Handle(path+"/*", serveEndpoint(oidcHTTPHandler(activeOIDCProvider)))
		}
	}
	// Other sites post Webmentions here without a browser session or a
	// same-origin header, so the endpoint stays outside the CSRF-guarded group.
	app.Post(webmentionPath, serveEndpoint(requireWebmention, receiveWebmention))
	// ActivityPub: other servers sign their requests, there is no session.
	// The two discovery documents sit under /.well-known next to the OIDC
	// provider's; chi prefers these literal routes to its wildcard.
	// A site-wide pause returns 503 so peers do not treat it as deletion.
	app.Get("/.well-known/webfinger", serveEndpoint(requireActivityPub, webfinger))
	app.Get("/.well-known/nodeinfo", serveEndpoint(requireActivityPub, nodeinfoDiscovery))
	app.Get("/nodeinfo/2.1", serveEndpoint(requireActivityPub, nodeinfo))
	app.Get("/api/v1/statuses/{id}", serveEndpoint(publicStatus))
	app.Get("/api/v1/statuses/{id}/{list}", serveEndpoint(publicStatus))
	app.Get("/ap/actor", serveEndpoint(requireActivityPub, instanceActor))
	app.Get("/ap/actor/{collection}", serveEndpoint(requireActivityPub, instanceActorCollection))
	app.Get("/ap/users/{id}", serveEndpoint(requireActivityPub, fediverseActor))
	app.Get("/ap/users/{id}/{collection}", serveEndpoint(requireActivityPub, fediverseCollection))
	app.Get("/ap/users/{id}/recommendations/{member}", serveEndpoint(requireActivityPub, featureReference))
	app.Get("/ap/users/{id}/recommendations/{member}/authorization", serveEndpoint(requireActivityPub, featureReference))
	app.Post("/ap/users/{id}/inbox", serveEndpoint(requireActivityPub, fediverseInbox))
	app.Post(telegramWebhookPath, serveEndpoint(telegramWebhook))
	app.Post("/inbox", serveEndpoint(requireActivityPub, fediverseInbox))
	app.Get("/ap/articles/{id}", serveEndpoint(requireActivityPub, fediverseArticle))
	app.Get("/ap/articles/{id}/{generation}", serveEndpoint(requireActivityPub, fediverseArticle))
	app.Get("/ap/articles/{id}/activity", serveEndpoint(requireActivityPub, fediverseArticleCreate))
	app.Get("/ap/articles/{id}/{generation}/activity", serveEndpoint(requireActivityPub, fediverseArticleCreate))
	for _, base := range []string{"/ap/articles/{id}", "/ap/comments/{id}"} {
		for _, path := range []string{"/replies", "/context", "/likes", "/shares"} {
			app.Get(base+path, serveEndpoint(requireActivityPub, publicReplies))
			app.Get(base+"/{generation}"+path, serveEndpoint(requireActivityPub, publicReplies))
		}
	}
	app.Get("/ap/statuses/{id}", serveEndpoint(requireActivityPub, fediverseStatus))
	app.Get("/ap/quote-authorizations/{id}", serveEndpoint(requireActivityPub, quoteAuthorization))
	app.Get("/ap/comments/{id}", serveEndpoint(requireActivityPub, fediverseComment))
	app.Get("/ap/comments/{id}/{generation}", serveEndpoint(requireActivityPub, fediverseComment))
	app.Group(func(site chi.Router) {
		site.Use(before(trans), before(auth), before(csrfGuard))
		site.Get("/", serveEndpoint(index))
		site.Get("/favicon.ico", serveEndpoint(faviconHandler))
		site.Get("/logo.png", serveEndpoint(logoHandler))
		site.Get("/api/oembed", serveEndpoint(articleEmbed))
		site.Get("/feed", serveEndpoint(feedHandler))
		site.Get("/feed/{format}", serveEndpoint(feedHandler))
		site.Get("/feed/{scope}/{format}", serveEndpoint(feedHandler))
		site.Get("/feed/{scope}/{target}/{format}", serveEndpoint(feedHandler))
		site.Get("/notes", serveEndpoint(notes))
		site.Get("/notes/{page}", serveEndpoint(notes))
		site.Get("/posts", serveEndpoint(posts))
		site.Get("/posts/{page}", serveEndpoint(posts))
		site.Get("/books", serveEndpoint(book))
		site.Get("/books/{page}", serveEndpoint(book))
		site.Get("/search", serveEndpoint(search))
		site.Get("/readers", serveEndpoint(readerCircle))
		// Following other sites: a member's reading page, what they follow,
		// one post with its reply form, and the public page of a reply.
		site.Get("/authorize_interaction", serveEndpoint(requireActivityPub, requireAccount, authorizeInteraction))
		site.Get(savedPostsPath, serveEndpoint(requireAccount, savedPostsPage))
		site.Get(followedTagsPath, serveEndpoint(requireAccount, followedTagsPage))
		site.Get(libraryPath, serveEndpoint(requireAccount, readerLibrary))
		site.Post(libraryPath, serveEndpoint(requireAccount, updateLibrary))
		site.Get("/following/library/export", serveEndpoint(requireAccount, exportSources))
		site.Post("/following/library/import", serveEndpoint(requireAccount, importSources))
		site.Get("/following", serveEndpoint(requireAccount, followingTimeline))
		site.Get("/following/sources", serveEndpoint(requireAccount, followingSourcesPage))
		site.Get("/following/private", serveEndpoint(requireAccount, followingPrivatePage))
		site.Post("/following/private/{id}/remove", serveEndpoint(requireAccount, removePrivateMessage))
		site.Post("/following/private/new", serveEndpoint(requireAccount, sendPrivateMessage))
		site.Get("/following/private/recipients", serveEndpoint(requireAccount, messageRecipientSuggestions))
		site.Get("/following/private/c/{key}", serveEndpoint(requireAccount, privateConversationPage))
		site.Post("/following/private/c/{key}/reply", serveEndpoint(requireAccount, replyInConversation))
		site.Post("/following/sources", serveEndpoint(requireAccount, followSourceHandler))
		site.Post("/following/sources/{id}/remove", serveEndpoint(requireAccount, unfollowSourceHandler))
		site.Get("/following/sources/{id}/history", serveEndpoint(requireAccount, sourceHistory))
		site.Get("/following/posts/{id}/interactions", serveEndpoint(requireAccount, originalInteractions))
		site.Get("/following/posts/{id}", serveEndpoint(requireAccount, followedPostPage))
		site.Post("/following/posts/{id}/reply", serveEndpoint(requireAccount, replyToFollowedPost))
		site.Post("/following/posts/{id}/react", serveEndpoint(requireAccount, reactToFollowedPost))
		site.Get("/replies/{id}", serveEndpoint(replyPage))
		site.Post("/replies/{id}/delete", serveEndpoint(requireAccount, deleteReplyHandler))
		site.Get("/users/{id}", serveEndpoint(publicUserProfile))
		site.Get("/@{username}/{filter}", serveEndpoint(authorSubscription))
		site.Get("/@{username}/tagged/{tag}", serveEndpoint(authorSubscription))
		site.Get("/@{username}", serveEndpoint(profileByUsername))
		site.Get("/tags/{tag}", serveEndpoint(tags))
		site.Get("/tags/{tag}/{page}", serveEndpoint(tags))
		site.Get("/tags", serveEndpoint(tagsCloud))
		site.Get("/r/go", serveEndpoint(goRedirect))
		site.Get(imageProxyPath, serveEndpoint(serveProxiedImage))
		site.Get("/robots.txt", serveEndpoint(robotsHandler))
		site.Get("/sitemap.xml", serveEndpoint(sitemapHandler))
		site.Get("/llms.txt", serveEndpoint(llmsDirectory))
		site.Get("/read/{id}/article.md", serveEndpoint(articleMachineContent))
		site.Get("/read/{id}/poll", serveEndpoint(readNotePoll))
		site.Post("/logout", serveEndpoint(requireAccount, logoutHandler))
		site.Get("/captcha", serveEndpoint(generateCaptcha))
		site.Post("/api/reports", serveEndpoint(requireAccount, submitContentReport))
		site.Post("/api/article-interaction", serveEndpoint(requireAccount, changeArticleInteraction))
		site.Post("/api/article-like", serveEndpoint(requireAccount, changeArticleLike))
		site.Post("/api/note-vote", serveEndpoint(requireAccount, voteOnNote))
		site.Post("/api/comment", serveEndpoint(commentHandler))
		site.Post("/api/comment/preview", serveEndpoint(commentPreview))
		site.Get("/api/comment/mentions", serveEndpoint(commentMentionCandidates))
		site.Post("/api/comment/mentions/resolve", serveEndpoint(commentMentionCandidates))
		site.Post("/api/count", serveEndpoint(count))
		site.Get("/r/{token}", serveEndpoint(trackEmailReadRedirect))
		site.Get("/static/i/{token}", serveEndpoint(trackEmailRead))
		site.Get("/static/{kind}/{theme}/*", serveEndpoint(themeStaticHandler))
		site.Get("/api/v1/custom_emojis", serveEndpoint(publicEmojis))
		site.Get("/api/emoji/{id}", serveEndpoint(emojiImage))
		site.Get("/upload/*", serveEndpoint(uploadStaticHandler))
		site.Get("/login", serveEndpoint(guestRequired, login))
		site.Post("/login", serveEndpoint(guestRequired, loginHandler))
		site.Get("/register", serveEndpoint(guestRequired, registerPage))
		site.Post("/register", serveEndpoint(guestRequired, registerHandler))
		site.Post("/resend-verification", serveEndpoint(resendVerification))
		site.Get("/verify-email", serveEndpoint(verifyEmailHandler))
		site.Get("/account", serveEndpoint(requireAccount, accountPage))
		site.Get("/account/followers", serveEndpoint(requireAccount, accountFollowersPage))
		site.Post("/account/connections", serveEndpoint(requireAccount, changeAccountConnection))
		site.Get("/account/profile", serveEndpoint(requireAccount, accountProfilePage))
		site.Get("/account/security", serveEndpoint(requireAccount, accountSecurityPage))
		site.Get(accountStatusesPath, serveEndpoint(requireAccount, accountStatusesPage))
		site.Get(notificationSettingsPath, serveEndpoint(requireAccount, notificationSettings))
		site.Get("/account/notifications/deliveries", serveEndpoint(requireAccount, personalNotificationHistory))
		site.Post(notificationSettingsPath, serveEndpoint(requireAccount, notificationSettings))
		site.Get(interactionSettingsPath, serveEndpoint(requireAccount, interactionSettingsPage))
		site.Post("/account/poll", serveEndpoint(requireAccount, openReaderPoll))
		site.Post("/account/profile", serveEndpoint(requireAccount, updateAccountProfile))
		site.Post("/account/password", serveEndpoint(requireAccount, changeAccountPassword))
		site.Post("/account/identities/{provider}/unlink", serveEndpoint(requireAccount, unlinkAccountIdentity))
		site.Get("/account/oidc/clients", serveEndpoint(requireAccount, oidcClientsPage))
		site.Post("/account/oidc/clients", serveEndpoint(requireAccount, createOIDCClient))
		site.Post("/account/oidc/clients/{id}/metadata", serveEndpoint(requireAccount, updateOIDCClient))
		site.Post("/account/oidc/clients/{id}/disable", serveEndpoint(requireAccount, disableOIDCClient))
		site.Post("/account/oidc/clients/{id}/delete", serveEndpoint(requireAccount, deleteOIDCClient))
		site.Get("/account/oidc/authorizations", serveEndpoint(requireAccount, authorizedApplicationsPage))
		site.Post("/account/oidc/authorizations/{id}/revoke", serveEndpoint(requireAccount, revokeApplicationGrant))
		site.Get("/oidc/consent", serveEndpoint(consentPage))
		site.Post("/oidc/consent", serveEndpoint(requireAccount, consentHandler))
		site.Get("/auth/{provider}/callback", serveEndpoint(oauthCallback))
		site.Post("/auth/{provider}/link", serveEndpoint(requireAccount, beginOAuthLink))
		site.Get("/auth/{provider}", serveEndpoint(guestRequired, beginOAuthLogin))
		site.Post("/auth/passkey/login/begin", serveEndpoint(beginPasskeyLogin))
		site.Post("/auth/passkey/login/finish", serveEndpoint(finishPasskeyLogin))
		site.Post("/account/passkeys/begin", serveEndpoint(requireAccount, beginPasskeyRegistration))
		site.Post("/account/passkeys/finish", serveEndpoint(requireAccount, finishPasskeyRegistration))
		site.Delete("/account/passkeys/{id}", serveEndpoint(requireAccount, deletePasskey))

		// Removed login endpoints must return 404 before the admin authentication guard.
		for _, path := range []string{"/admin/login", "/admin/register", "/admin/verify-email", "/admin/resend-verification"} {
			site.Handle(path, serveEndpoint(page404))
		}
		site.Group(func(personal chi.Router) {
			personal.Use(before(requireAccount), before(requirePublishRole))
			// All authors, including administrators, publish in their personal workspace.
			personal.Get("/account/note", serveEndpoint(quickNotePage))
			personal.Get("/account/publish", serveEndpoint(publish))
			personal.Post("/account/publish", serveEndpoint(publishHandler))
			personal.Post("/account/publish/check", serveEndpoint(checkArticleLinks))
			personal.Post("/account/upload", serveEndpoint(upload))
			personal.Get("/account/articles", serveEndpoint(manageArticle))
			personal.Delete("/account/articles", serveEndpoint(deleteArticle))
			personal.Get("/account/api/mentions", serveEndpoint(publicationMentionCandidates))
			personal.Get("/account/api/search-tags", serveEndpoint(searchTags))
			personal.Get("/account/api/search-books", serveEndpoint(searchBooks))
			personal.Get("/account/api/polls", serveEndpoint(articlePollChoices))
			personal.Post("/account/batch/{kind:articles}", serveEndpoint(batchHandler))
		})
		site.Route("/admin", func(admin chi.Router) {
			admin.Use(before(requireAccount), before(requireAdmin))
			admin.Get("/articles", serveEndpoint(manageArticle))
			admin.Delete("/articles", serveEndpoint(deleteArticle))
			admin.Get("/", serveEndpoint(manager))
			admin.Post("/feeds/{id}/refresh", serveEndpoint(refreshFeed))
			admin.Get("/users", serveEndpoint(usersPage))
			admin.Get("/users/{id}", serveEndpoint(adminUserDetail))
			admin.Get("/audit", serveEndpoint(auditPage))
			admin.Get("/notifications", serveEndpoint(adminNotificationHistory))
			admin.Post("/notifications/{id}/retry", serveEndpoint(retryNotification))
			admin.Post("/users/{id}/nickname", serveEndpoint(updateUserNickname))
			admin.Post("/users/{id}/profile", serveEndpoint(adminUpdateUserProfile))
			admin.Post("/users/{id}/clear-profile", serveEndpoint(adminClearUserProfile))
			admin.Post("/users/{id}/pending-email", serveEndpoint(adminPendingEmail))
			admin.Post("/users/{id}/disable", serveEndpoint(disableUser))
			admin.Post("/users/{id}/role", serveEndpoint(setUserRole))
			admin.Get("/auth/providers", serveEndpoint(loginProvidersPage))
			admin.Post("/auth/providers", serveEndpoint(saveLoginProviders))
			admin.Get("/oidc/clients", serveEndpoint(oidcClientsPage))
			admin.Get("/oidc/clients/{id}", serveEndpoint(adminClientDetail))
			admin.Post("/oidc/clients", serveEndpoint(createOIDCClient))
			admin.Post("/oidc/clients/{id}/metadata", serveEndpoint(updateOIDCClient))
			admin.Post("/oidc/clients/{id}/disable", serveEndpoint(disableOIDCClient))
			admin.Post("/oidc/clients/{id}/delete", serveEndpoint(deleteOIDCClient))
			admin.Post("/oidc/keys/rotate", serveEndpoint(rotateOIDCKeys))
			admin.Post("/rebuild-full-text-search", serveEndpoint(rebuildFullTextSearch))
			admin.Post("/fetch", serveEndpoint(fetch))
			admin.Get("/reports", serveEndpoint(contentReports))
			admin.Post("/reports/resolve", serveEndpoint(resolveContentReport))
			admin.Get("/comments", serveEndpoint(comments))
			admin.Get("/webmentions", serveEndpoint(webmentionsPage))
			admin.Get("/webmentions/outgoing", serveEndpoint(outgoingWebmentionsPage))
			admin.Post("/webmentions/outgoing/{id}/resend", serveEndpoint(resendOutgoingWebmention))
			admin.Delete("/webmentions/outgoing/{id}", serveEndpoint(deleteOutgoingWebmention))
			admin.Get("/fediverse", serveEndpoint(func(writer http.ResponseWriter, httpRequest *http.Request) error {
				return redirectResponse(writer, httpRequest, "/admin/fediverse/followers", http.StatusFound)
			}))
			admin.Get("/fediverse/followers", serveEndpoint(fediverseFollowersPage))
			admin.Post("/fediverse/followers/remove", serveEndpoint(removeFediverseFollower))
			admin.Get("/fediverse/deliveries", serveEndpoint(fediverseDeliveriesPage))
			admin.Post("/fediverse/deliveries/failed/retry", serveEndpoint(retryDeliveries))
			admin.Delete("/fediverse/deliveries/failed", serveEndpoint(discardDeliveries))
			admin.Post("/fediverse/deliveries/{id}/retry", serveEndpoint(retryDeliveries))
			admin.Delete("/fediverse/deliveries/{id}", serveEndpoint(discardDeliveries))
			admin.Get("/fediverse/blocks", serveEndpoint(fediverseBlocksPage))
			admin.Post("/fediverse/blocks", serveEndpoint(createFediverseBlock))
			admin.Delete("/fediverse/blocks/{id}", serveEndpoint(deleteFediverseBlock))
			admin.Get("/fediverse/following", serveEndpoint(fediverseFollowingPage))
			admin.Post("/fediverse/following/{id}/remove", serveEndpoint(removeMemberFollowHandler))
			admin.Get("/fediverse/posts", serveEndpoint(remotePostsPage))
			admin.Post("/fediverse/posts/purge", serveEndpoint(purgeRemotePosts))
			admin.Post("/fediverse/posts/{id}/delete", serveEndpoint(deleteRemotePostHandler))
			admin.Post("/users/{id}/following/clear", serveEndpoint(clearMemberFollows))
			admin.Post("/webmentions/{id}/{action}", serveEndpoint(moderateWebmention))
			admin.Delete("/webmentions/{id}", serveEndpoint(deleteWebmention))
			admin.Delete("/comments", serveEndpoint(deleteComment))
			admin.Post("/report-spam", serveEndpoint(reportSpam))
			admin.Post("/restore-spam", serveEndpoint(restoreSpam))
			admin.Get("/emojis", serveEndpoint(manageEmojis))
			admin.Post("/emojis", serveEndpoint(saveEmoji))
			admin.Get("/emojis/{id}", serveEndpoint(emojiPreview))
			admin.Get("/media", serveEndpoint(media))
			admin.Get("/image-cache", serveEndpoint(imageCachePage))
			admin.Get("/image-cache/{name}/raw", serveEndpoint(imageCachePreview))
			admin.Post("/image-cache/{name}/{action}", serveEndpoint(moderateImageCache))
			admin.Delete("/media", serveEndpoint(mediaHandler))
			admin.Get("/settings", serveEndpoint(settings))
			admin.Post("/settings", serveEndpoint(settingsHandler))
			admin.Get("/settings/telegram", serveEndpoint(telegramSetupStatus))
			admin.Post("/settings/telegram", serveEndpoint(configureTelegram))
			admin.Post("/settings/egress-test", serveEndpoint(testEgressProxy))
			admin.Get("/redirects", serveEndpoint(redirectManagement))
			admin.Post("/batch/{kind}", serveEndpoint(batchHandler))
			admin.Post("/redirects", serveEndpoint(saveRedirect))
			admin.Delete("/redirects", serveEndpoint(deleteRedirects))
			admin.Get("/tags", serveEndpoint(tagsManagePage))
			admin.Delete("/tags", serveEndpoint(deleteTag))
			admin.Patch("/tags", serveEndpoint(renameTag))
			admin.Get("/theme/preview/{kind}/{name}", serveEndpoint(themePreview))

		})
		if extraRoutes != nil {
			extraRoutes(site)
		}
		// Fixed system routes win over redirects; only article routes consult them.
		site.Group(func(articles chi.Router) {
			articles.Use(before(registeredRedirect))
			articles.Get("/{slug}/compare", serveEndpoint(articleCompare))
			articles.Get("/{slug}/compare/{versions}", serveEndpoint(articleCompare))
			articles.Get("/{slug}", serveEndpoint(article))
			articles.Get("/{slug}/{version}", serveEndpoint(article))
			articles.NotFound(serveEndpoint(registeredRedirect, page404))
		})
	})
	return app
}

func applicationError(writer http.ResponseWriter, httpRequest *http.Request, e error) error {
	// 404 页面
	if errors.Is(e, gorm.ErrRecordNotFound) {
		return page404(writer, httpRequest)
	}
	if requestValue(httpRequest, solitudes.CtxTranslator) == nil {
		_ = trans(writer, httpRequest)
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	title := tr.T("500_title")
	errMsg := e.Error()
	status := http.StatusInternalServerError
	var responseError *httpError
	if errors.As(e, &responseError) {
		status = responseError.Code
	}
	if status >= http.StatusInternalServerError {
		log.Printf("request failed request_id=%s status=%d error_type=%T", writer.Header().Get("X-Request-ID"), status, e)
		errMsg = tr.T("500_msg")
		// Only this fixed, localized message is safe to show on a provider failure.
		if errors.Is(e, errLoginProviderUnavailable) {
			title, errMsg = http.StatusText(status), tr.T("login_provider_unavailable")
		}
	} else if status == http.StatusForbidden {
		title, errMsg = tr.T("403_title"), tr.T("403_msg")
	} else {
		title = fmt.Sprintf("%d %s", status, http.StatusText(status))
	}
	writer.Header().Set("Cache-Control", "no-store")
	if strings.Contains(string(requestHeader(httpRequest, "Accept")), "html") {
		templateName := "site/error"
		if isWorkspacePath(requestPath(httpRequest)) {
			templateName = "admin/error"
		}
		return renderPage(writer, httpRequest, status, templateName, injectSiteData(writer, httpRequest, viewData{
			"title":   title,
			"msg":     errMsg,
			"status":  status,
			"noindex": true,
		}))
	}
	_, e = writeResponseString(writer, status, errMsg)
	return e
}

func themePreview(writer http.ResponseWriter, httpRequest *http.Request) error {
	kind := routeParam(httpRequest, "kind")
	name := routeParam(httpRequest, "name")
	if (kind != "site" && kind != "admin") || !themeNamePattern.MatchString(name) {
		return writeStatus(writer, http.StatusNotFound)
	}
	root, err := os.OpenRoot(themeResourcePath(kind, name, ""))
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	defer root.Close()
	file, err := root.Open("screenshot.png")
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	info, err := file.Stat()
	if err != nil || info.IsDir() || info.Size() > int64(^uint(0)>>1) {
		file.Close()
		return writeStatus(writer, http.StatusNotFound)
	}
	setContentType(writer, "png")
	return sendStream(writer, httpRequest, file, int(info.Size()))
}

func serveUploadOrThemeFile(writer http.ResponseWriter, httpRequest *http.Request, uploadPath, themePath string) error {
	if err := sendRootFile(writer, httpRequest, "data/upload", filepath.Base(uploadPath)); err == nil {
		return nil
	}
	return sendRootFile(writer, httpRequest, ThemeStaticRoot("site", solitudes.System.Config().Site.Theme), themePath)
}

func sendRootFile(writer http.ResponseWriter, httpRequest *http.Request, rootPath, relativePath string) error {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	defer root.Close()
	file, err := root.Open(relativePath)
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	info, err := file.Stat()
	if err != nil || info.IsDir() || info.Size() > int64(^uint(0)>>1) {
		file.Close()
		return newHTTPError(http.StatusNotFound)
	}
	setContentType(writer, filepath.Ext(relativePath))
	return sendStream(writer, httpRequest, file, int(info.Size()))
}

func faviconHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	return serveUploadOrThemeFile(writer, httpRequest, "data/upload/favicon.ico", "images/favicon.ico")
}

func logoHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	return serveUploadOrThemeFile(writer, httpRequest, "data/upload/logo.png", "images/logo.png")
}

// goRedirect 处理外部链接跳转
func goRedirect(writer http.ResponseWriter, httpRequest *http.Request) error {
	encodedURL := queryValue(httpRequest, "url")
	if encodedURL == "" {
		return writeText(writer, http.StatusBadRequest, "Missing url parameter")
	}

	// 显示跳转提示页面，实际解析由前端 JS 完成
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	return renderPage(writer, httpRequest, http.StatusOK, "site/redirect", injectSiteData(writer, httpRequest, viewData{
		"title":             tr.T("redirect_title"),
		"msg":               tr.T("redirect_msg"),
		"continue_text":     tr.T("redirect_continue"),
		"auto_redirect":     tr.T("redirect_auto"),
		"seconds":           tr.T("redirect_seconds"),
		"error_no_url":      tr.T("redirect_error_no_url"),
		"error_invalid_url": tr.T("redirect_error_invalid_url"),
		"noindex":           true,
	}))
}

func page404(writer http.ResponseWriter, httpRequest *http.Request) error {
	writer.Header().Set("Cache-Control", "no-store")
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	templateName := "site/error"
	if isWorkspacePath(requestPath(httpRequest)) {
		templateName = "admin/error"
	}
	return renderPage(writer, httpRequest, http.StatusNotFound, templateName, injectSiteData(writer, httpRequest, viewData{
		"title":   tr.T("404_title"),
		"msg":     tr.T("404_msg"),
		"status":  http.StatusNotFound,
		"noindex": true,
	}))

}

func robotsHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	domain := solitudes.System.Config().Site.Domain
	robotsTxt := fmt.Sprintf(`User-agent: *
Allow: /
Disallow: /admin/
Disallow: /r/
Disallow: /feed/
Disallow: /api/
Disallow: /captcha

Sitemap: https://%s/sitemap.xml
`, domain)
	writer.Header().Set("Content-Type", "text/plain")
	return writeText(writer, http.StatusOK, robotsTxt)

}

func sitemapHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	var sitemap []sitemapURL
	baseURL := "https://" + solitudes.System.Config().Site.Domain
	sitemap = append(sitemap, sitemapURL{Location: baseURL + "/", ChangeFreq: "daily", Priority: "1.0"})
	// Only the columns the sitemap prints, read row by row: scanned
	// into whole articles, every public article cost a full Article value
	// and its AfterFind hook, about 60 MB of allocations per sitemap at
	// 10,000 articles.
	rows, err := solitudes.System.DB.Model(&model.Article{}).Select("slug", "updated_at").Where("visibility = ?", model.VisibilityPublic).Order("created_at DESC").Rows()
	if err != nil {
		return fmt.Errorf("failed to fetch articles for sitemap: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var slug string
		var updated sql.NullTime
		if err := rows.Scan(&slug, &updated); err != nil {
			return fmt.Errorf("failed to fetch articles for sitemap: %w", err)
		}
		entry := sitemapURL{Location: baseURL + "/" + url.PathEscape(slug), ChangeFreq: "monthly", Priority: "0.8"}
		if updated.Valid && !updated.Time.IsZero() {
			entry.LastMod = updated.Time.Format("2006-01-02")
		}
		sitemap = append(sitemap, entry)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to fetch articles for sitemap: %w", err)
	}
	sitemap = append(sitemap,
		sitemapURL{Location: baseURL + "/notes/", ChangeFreq: "daily", Priority: "0.6"},
		sitemapURL{Location: baseURL + "/posts/", ChangeFreq: "daily", Priority: "0.6"},
		sitemapURL{Location: baseURL + "/books/", ChangeFreq: "weekly", Priority: "0.6"},
		sitemapURL{Location: baseURL + "/tags/", ChangeFreq: "weekly", Priority: "0.5"},
	)
	var listedReaders int64
	if err := eligibleReaders(solitudes.System.DB).Count(&listedReaders).Error; err != nil {
		return fmt.Errorf("count public reader circle members: %w", err)
	}
	if listedReaders > 0 {
		sitemap = append(sitemap, sitemapURL{Location: baseURL + "/readers/", ChangeFreq: "daily", Priority: "0.5"})
	}
	var tags []string
	if err := solitudes.System.DB.Raw(`SELECT DISTINCT t FROM articles, unnest(articles.tags) AS t WHERE visibility = 'public' AND t IS NOT NULL AND t <> '' ORDER BY t`).Scan(&tags).Error; err != nil {
		return fmt.Errorf("failed to fetch tags for sitemap: %w", err)
	}
	for _, tag := range tags {
		sitemap = append(sitemap, sitemapURL{Location: baseURL + "/tags/" + url.PathEscape(tag) + "/", ChangeFreq: "weekly", Priority: "0.5"})
	}
	writer.Header().Set("Content-Type", "application/xml; charset=utf-8")
	return writeText(writer, http.StatusOK, encodeSitemap(sitemap))
}

// sitemapURL is one <url> of the sitemap.
type sitemapURL struct {
	Location   string `xml:"loc"`
	LastMod    string `xml:"lastmod,omitempty"`
	ChangeFreq string `xml:"changefreq"`
	Priority   string `xml:"priority"`
}

// encodeSitemap writes the sitemap as xml.MarshalIndent with two spaces
// did, without its reflection: encoding/xml took over a third of a
// sitemap request with 10,000 articles. TestSitemapEncodingMatchesXMLMarshal
// keeps the two the same.
func encodeSitemap(urls []sitemapURL) string {
	var out strings.Builder
	out.Grow(len(xml.Header) + 80 + len(urls)*160)
	out.WriteString(xml.Header)
	out.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
	element := func(name, value string) {
		out.WriteString("\n    <" + name + ">")
		_ = xml.EscapeText(&out, []byte(value))
		out.WriteString("</" + name + ">")
	}
	for _, entry := range urls {
		out.WriteString("\n  <url>")
		element("loc", entry.Location)
		if entry.LastMod != "" {
			element("lastmod", entry.LastMod)
		}
		element("changefreq", entry.ChangeFreq)
		element("priority", entry.Priority)
		out.WriteString("\n  </url>")
	}
	if len(urls) > 0 {
		out.WriteString("\n")
	}
	out.WriteString("</urlset>")
	return out.String()
}

func setFuncMap(engine *html.Engine) {
	funcMap := template.FuncMap{
		// Account surfaces must share the comment avatar seed; nicknames can change.
		"derefString": func(value *string) string {
			if value == nil {
				return ""
			}
			return *value
		},
		"generatedAvatarURL": func(seed string) string {
			// Remote actor URLs in private views must stay on this site.
			if u, err := url.Parse(seed); err == nil && u.Host != "" {
				return "/logo.png"
			}
			return "https://api.dicebear.com/9.x/lorelei/svg?seed=" + url.QueryEscape(seed)
		},
		"md5": func(origin string) string {
			hasher := md5.New()
			hasher.Write([]byte(origin))
			return hex.EncodeToString(hasher.Sum(nil))
		},
		"add": func(a, b int) int {
			return a + b
		},
		"uint2str": func(i uint) string {
			return fmt.Sprintf("%d", i)
		},
		// Counts from the database are int64 (gorm's Count); accepting only
		// int made the user review page fail with a template error.
		"int2str": func(value any) (string, error) {
			switch number := value.(type) {
			case int:
				return strconv.Itoa(number), nil
			case int64:
				return strconv.FormatInt(number, 10), nil
			}
			return "", fmt.Errorf("int2str: %T is not an integer", value)
		},
		"json": func(x interface{}) string {
			b, _ := json.Marshal(x)
			return string(b)
		},
		"yaml": func(x interface{}) string {
			b, _ := yaml.Marshal(x)
			return string(b)
		},
		"unsafe": func(raw string) template.HTML {
			return template.HTML(raw)
		},
		"tf": func(t time.Time, f string) string {
			return t.Format(f)
		},
		"iso8601": func(t time.Time) string {
			return t.Format(time.RFC3339)
		},
		"md":                 mdRender,
		"profilePath":        profilePathOf,
		"profileLinkLabel":   profileLinkLabel,
		"articleArchivePath": articleArchivePath,
		"articleMarkdown":    articleMarkdown,
		"noteHTML":           noteHTML, "publicationHTML": publicationHTML,
		"statusHTML":         func(p model.FederatedStatus, label string) string { body, _ := statusHTML(&p, label); return body },
		"mentionLinks":       mentionLinks,
		"articleMarkdownURL": articleMarkdownURL,
		"randomIndices":      randomIndices,
		"dict":               templateDict,
		"pathEscape":         url.PathEscape,
		"last": func(x int, a interface{}) bool {
			return x == reflect.ValueOf(a).Len()-1
		},
		"trim":       strings.TrimSpace,
		"trimSuffix": strings.TrimSuffix,
		"ptrStrEq": func(ptr *string, val string) bool {
			if ptr == nil {
				return false
			}
			return *ptr == val
		},
		"clip": clipText,
		// How much there is to read, for bylines: words (a Chinese glyph counts
		// as one) and minutes. Measured on the public form of the text.
		"readingWords": func(markdown string) int {
			words, _ := content.ReadingStats(markdown)
			return words
		},
		"readingMinutes": func(markdown string) int {
			_, minutes := content.ReadingStats(markdown)
			return minutes
		},
		"substr": func(v interface{}, start, length int) string {
			var s string
			switch t := v.(type) {
			case string:
				s = t
			case template.HTML:
				s = string(t)
			default:
				s = fmt.Sprint(v)
			}
			runes := []rune(s)
			l := len(runes)
			if l == 0 || start < 0 || start >= l {
				return ""
			}
			end := start + length
			if end > l {
				end = l
			}
			if start >= end {
				return ""
			}
			return string(runes[start:end])
		},
		"mdExcerpt":       mdExcerpt,
		"hasPrefix":       strings.HasPrefix,
		"tocHeadingCount": tocHeadingCount,
		"tocThroughDepth": tocThroughDepth,
		"tocSelfNumbered": tocSelfNumbered,
		"noteTitle":       noteTitle,
		"urlencode": func(s string) string {
			return url.QueryEscape(s)
		},
		"profileImage": func(a model.Article) string {
			img := articleReference(&a)(mdFirstImage(a.Content))
			if strings.HasPrefix(img, publicBaseURL()+"/") {
				return img
			}
			return proxiedImageURL(img)
		},
		"firstImage": func(content string, fallback string) string {
			if img := mdFirstImage(content); img != "" {
				return img
			}
			return fallback
		},
		"jsonEscape": func(s string) string {
			b, _ := json.Marshal(s)
			// json.Marshal returns "quoted string", strip outer quotes
			return string(b[1 : len(b)-1])
		},
		"externalLink":    externalLink,
		"submissionToken": submissionToken,
		"profileBio":      profileBio,
		"bioSummary":      bioSummary,

		"displayedComment":        displayedComment,
		"conversationBody":        conversationBody,
		"displayedArticleComment": displayedArticleComment,
		"commentHandle":           commentHandle,
		"displayedPlainComment":   displayedPlainComment,
		"localEmojiHTML":          localEmojiHTML,
		"localEmojiText":          localEmojiText,
		"emojiText":               emojiText,
		"emojiHTML":               emojiHTML,
		"hasPickerEmojis":         hasPickerEmojis,
		"commentText":             commentText,
		"commentExcerpt":          commentExcerpt,

		"egressConfigured": egress.Configured,
		"byteSize":         byteSize,
		"maxUploadMB":      func() int { return model.MaxUploadMB },
		"splitList":        func(list string) []string { return strings.Split(list, ",") },
		"maxRemoteImageMB": func() int { return model.MaxRemoteImageMB },
		"minImageCacheMB":  func() int { return model.MinImageCacheMB },
		"maxImageCacheMB":  func() int { return model.MaxImageCacheMB },
		"imageSizeLimit":   func() string { return byteSize(remoteImageLimitBytes()) },
		"proxiedImage":     proxiedImageURL,
		// The following tab has already counted unread messages, including zero.
		"privateUnread": func(account *model.Account, count any) int64 {
			if n, ok := count.(int64); ok {
				return n
			}
			return privateUnreadCount(account)
		},
		"remotePostLabel": remotePostLabel,
		"remotePostHost":  remotePostHost,
	}
	for name, fn := range funcMap {
		engine.AddFunc(name, fn)
	}
}

func auth(writer http.ResponseWriter, httpRequest *http.Request) error {
	token := requestCookie(httpRequest, solitudes.AuthCookie)
	account, err := sessionLookup(token)
	if err != nil {
		account = nil
	}
	requestValue(httpRequest, solitudes.CtxAccount, account)
	return nil
}

func csrfSameOriginHeader(writer http.ResponseWriter, httpRequest *http.Request, header string) bool {
	raw := requestHeader(httpRequest, header)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return strings.EqualFold(u.Host, requestHeader(httpRequest, "Host")) && strings.EqualFold(u.Scheme, requestScheme(httpRequest))
}

func csrfGuard(writer http.ResponseWriter, httpRequest *http.Request) error {
	switch httpRequest.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return nil
	}
	origin := requestHeader(httpRequest, "Origin")
	referer := requestHeader(httpRequest, "Referer")
	if origin == "" && referer == "" {
		return newHTTPError(http.StatusForbidden, "missing Origin and Referer")
	}
	if origin != "" && !csrfSameOriginHeader(writer, httpRequest, "Origin") {
		return newHTTPError(http.StatusForbidden, "cross-origin request blocked")
	}
	if origin == "" && !csrfSameOriginHeader(writer, httpRequest, "Referer") {
		return newHTTPError(http.StatusForbidden, "cross-origin request blocked")
	}
	return nil
}

func guestRequired(writer http.ResponseWriter, httpRequest *http.Request) error {
	if account := currentAccount(writer, httpRequest); account != nil {
		// A validated pending OIDC flow may require a fresh sign-in. Do not
		// redirect an already signed-in browser back into a max_age/login loop.
		if requestPath(httpRequest) == "/login" || strings.HasPrefix(requestPath(httpRequest), "/auth/") {
			returnTo := queryValue(httpRequest, "return_to")
			if httpRequest.Method == http.MethodPost {
				returnTo = formValue(httpRequest, "return_to")
			}
			application, err := loginOIDCApplication(writer, httpRequest, safeReturnPath(returnTo))
			if err != nil {
				return err
			}
			if application != nil {
				return nil
			}
		}
		if target := safeReturnPath(queryValue(httpRequest, "return_to")); target != "" {
			return redirectResponse(writer, httpRequest, target, http.StatusFound)
		}
		return redirectResponse(writer, httpRequest, "/account", http.StatusFound)
	}
	return nil
}

func injectSiteData(writer http.ResponseWriter, httpRequest *http.Request, data viewData) viewData {
	publishingDiscovery(data)
	var title, keywords, desc string
	siteName := solitudes.System.Config().Site.SpaceName
	siteDesc := solitudes.System.Config().Site.SpaceDesc

	if k, ok := data["title"]; ok && k.(string) != "" {
		title = data["title"].(string) + " - " + siteName
	} else {
		if siteDesc != "" && siteDesc != siteName {
			title = siteName + " - " + siteDesc
		} else {
			title = siteName
		}
	}

	if k, ok := data["keywords"]; ok && k.(string) != "" {
		keywords = data["keywords"].(string)
	} else {
		keywords = solitudes.System.Config().Site.SpaceKeywords
	}

	if k, ok := data["desc"]; ok && k.(string) != "" {
		desc = data["desc"].(string)
	} else {
		desc = siteDesc
	}

	ogType := "website"
	if k, ok := data["og_type"]; ok && k.(string) != "" {
		ogType = k.(string)
	}

	noindex := false
	if k, ok := data["noindex"]; ok {
		noindex = k.(bool)
	}

	var soli = make(map[string]interface{})
	soli["Conf"] = solitudes.System.Config()
	soli["Theme"] = solitudes.System.Config().Site.ThemeConfig
	soli["Title"] = title
	soli["Keywords"] = keywords
	buildVersion := solitudes.BuildVersion
	if strings.HasPrefix(buildVersion, "_BuildV") {
		buildVersion = "dev"
	}
	soli["BuildVersion"] = buildVersion
	soli["Desc"] = desc
	soli["OgType"] = ogType
	soli["Noindex"] = noindex
	if canonical, ok := data["canonical_path"].(string); ok {
		soli["CanonicalPath"] = safeReturnPath(canonical)
	}
	account := currentAccount(writer, httpRequest)
	soli["Account"] = account
	soli["Queries"] = &TemplateQueries{db: solitudes.System.DB, account: account, notice: accessNoticeFor(writer, httpRequest)}
	soli["Login"] = account != nil && account.Role.CanPublish()
	soli["Data"] = data
	soli["Tr"] = requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	path := requestPath(httpRequest)
	soli["Path"] = path
	soli["WorkspaceRoot"] = "/admin"
	// When the admin guard rejects an editor or reader, show the error
	// with their own navigation so every offered destination is usable.
	if isPersonalPath(path) || (isWorkspacePath(path) && account != nil && !account.Role.IsAdmin()) {
		soli["Personal"] = true
		soli["PersonalFederated"] = isFederated(account)
		soli["WorkspaceRoot"] = "/account"
	}
	// Count only for the admin navigation. The report list already counted
	// its filtered queues, and the sidebar must never expose them to editors.
	if isWorkspacePath(path) && !isPersonalPath(path) && account != nil && account.Role.IsAdmin() {
		if pending, ok := data["pending_reports"].(int64); ok {
			soli["PendingReports"] = pending
		} else if solitudes.System.DB != nil {
			var count int64
			if err := solitudes.System.DB.WithContext(httpRequest.Context()).Model(&model.ContentReport{}).Where("resolved_at IS NULL").Count(&count).Error; err == nil {
				soli["PendingReports"] = count
			}
		}
	}
	soli["Now"] = time.Now()

	return soli
}

func trans(writer http.ResponseWriter, httpRequest *http.Request) error {
	// The request keeps the templates and wording of one theme to the end,
	// even if the theme is switched meanwhile.
	engine, siteCatalog, adminCatalog := globalDynamicEngine.snapshot()
	if state := stateFor(httpRequest); engine != nil && state.views == viewRenderer(globalDynamicEngine) {
		state.views = engine
	}
	catalog := siteCatalog
	if isWorkspacePath(requestPath(httpRequest)) && adminCatalog != nil {
		catalog = adminCatalog
	}
	t, _ := catalog.FindTranslator(getAcceptLanguages(requestHeader(httpRequest, "Accept-Language"))...)
	requestValue(httpRequest, solitudes.CtxTranslator, &translator.Translator{Trans: t, Translator: t.(locales.Translator)})
	return nil
}

func getAcceptLanguages(accepted string) []string {
	if accepted == "" {
		return []string{}
	}

	options := strings.Split(accepted, ",")
	l := len(options)

	languages := make([]string, l)

	for i := 0; i < l; i++ {
		locale := strings.SplitN(options[i], ";", 2)
		languages[i] = strings.Trim(locale[0], " ")
	}

	if lo.ContainsBy(languages, func(item string) bool {
		return strings.HasPrefix(item, "zh")
	}) {
		return []string{"zh", "en"}
	}

	return []string{"en", "zh"}
}
