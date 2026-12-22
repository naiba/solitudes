//go:build postgres_test

package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/blevesearch/bleve/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/pagination"
	"github.com/naiba/solitudes/pkg/translator"
)

type paginationView struct{ data viewData }

func (v *paginationView) Load() error { return nil }
func (v *paginationView) Render(w io.Writer, name string, binding interface{}, layout ...string) error {
	v.data = binding.(viewData)["Data"].(viewData)
	_, err := io.WriteString(w, "rendered")
	return err
}

func TestPostgresPaginationBoundariesAndPrivacy(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.Webmention{}, &model.Passkey{}, &model.ExternalIdentity{}, &model.OIDCClient{}, &model.OIDCAccessToken{}, &model.OIDCRefreshToken{}, &model.OIDCConsent{}, &model.FediverseDelivery{}); err != nil {
		t.Fatal(err)
	}
	admin := model.Account{Email: "admin@pagination.test", Nickname: "Admin", Role: model.RoleAdmin}
	reader := model.Account{Email: "reader@pagination.test", Nickname: "Reader", Role: model.RoleUser}
	for _, account := range []*model.Account{&admin, &reader} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	root, err := seedPaginationFixture(db, admin, reader)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for page := 1; page <= 6; page++ {
		var rows []model.Article
		pg, err := pagination.Paging(&pagination.Param{DB: db.Where("visibility = 'public'"), Page: page, Limit: 20, OrderBy: []string{"created_at DESC, id DESC"}}, &rows)
		if err != nil || pg.TotalRecord != 112 {
			t.Fatalf("page %d: %v %+v", page, err, pg)
		}
		for _, row := range rows {
			if seen[row.ID] {
				t.Fatal("duplicate between pages")
			}
			seen[row.ID] = true
		}
	}
	if len(seen) != 112 {
		t.Fatal("missing articles")
	}
	var rows []model.Article
	empty, err := pagination.Paging(&pagination.Param{DB: db.Where("1 = 0")}, &rows)
	if err != nil || empty.TotalRecord != 0 || empty.TotalPage != 1 || empty.NextPage != 1 {
		t.Fatalf("invalid empty first page: %+v %v", empty, err)
	}
	if _, err := pagination.Paging(&pagination.Param{DB: db.Table("missing_table")}, &rows); err == nil {
		t.Fatal("count error hidden")
	}
	if _, err := pagination.Paging(&pagination.Param{DB: db.Select("missing_column")}, &rows); err == nil {
		t.Fatal("query error hidden")
	}

	previous, engine, translations := solitudes.System, globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() {
		solitudes.System, globalDynamicEngine.engine, translator.Trans = previous, engine, translations
	})
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.Symlink(filepath.Join(repo, "resource"), "resource"); err != nil {
		t.Fatal(err)
	}
	conf := &model.Config{}
	conf.Site.Theme = "cactus"
	conf.Admin.Theme = "default"
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	solitudes.System = (&solitudes.SysVariable{DB: db, Search: index}).WithConfig(conf)
	if err := LoadTemplates(); err != nil {
		t.Fatal(err)
	}
	var all []model.Article
	if err := db.Find(&all).Error; err != nil {
		t.Fatal(err)
	}
	for _, a := range all {
		if err := index.Index(a.GetIndexID(), map[string]interface{}{"Title": a.Title, "Content": a.Content, "IsPrivate": !a.Public()}); err != nil {
			t.Fatal(err)
		}
	}
	view := &paginationView{}
	var actor *model.Account
	app := newTestRouter(testHTTPOptions{Views: view})
	app.Use(trans, func(writer http.ResponseWriter, httpRequest *http.Request) error {
		if actor != nil {
			requestValue(httpRequest, solitudes.CtxAccount, actor)
		}
		return nil
	})
	app.Get("/search", search)
	app.Get("/account/security", requireAccount, accountSecurityPage)
	app.Get("/account/oidc/clients", requireAccount, oidcClientsPage)
	app.Get("/admin/media", requireAdmin, media)
	app.Get("/:slug", article)
	request := func(path string, status int) viewData {
		t.Helper()
		resp, err := testRequest(app, httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s status=%d want=%d %s", path, resp.StatusCode, status, body)
		}
		return view.data
	}
	data := request("/search?w=pagingneedle&page=12", 200)
	if len(data["results"].([]searchResp)) != 2 || data["navigation"].(pageNavigation).Next != "" {
		t.Fatal("search truncated at first candidate batch")
	}
	request("/search?w=pagingneedle&page=1001", 400)
	// All 46 roots and replies share a timestamp. The ID tie-breaker must
	// partition that single stream without repeated parents or missing rows.
	var ordered []string
	if err := db.Model(&model.Comment{}).Order("created_at DESC, id DESC").Pluck("id", &ordered).Error; err != nil || len(ordered) != 46 {
		t.Fatal(len(ordered), err)
	}
	for page := 1; page <= 3; page++ {
		data = request(fmt.Sprintf("/paging-000?comment_page=%d", page), 200)
		if data["noindex"] != (page > 1) || data["canonical_path"] != "/paging-000" {
			t.Fatalf("ordinary page %d: noindex=%v canonical=%v", page, data["noindex"], data["canonical_path"])
		}
		article := data["article"].(*model.Article)
		pg := data["comment_page"].(*pagination.Paginator)
		var got []string
		for _, c := range article.Comments {
			if len(c.ChildComments) != 0 || c.ReplyTo != nil && c.ReplyAuthor != reader.Nickname {
				t.Fatalf("nested comment or missing context: %+v", c)
			}
			got = append(got, c.ID)
		}
		want := ordered[(page-1)*20 : min(20*page, len(ordered))]
		if article.CommentNum != 46 || pg.Page != page || pg.TotalRecord != 46 || pg.TotalPage != 3 || !reflect.DeepEqual(got, want) {
			t.Fatalf("page %d: %v, want %v (metadata %+v)", page, got, want, pg)
		}
	}
	for _, index := range []int{0, 19, 20, 39, 40, 45} {
		data = request("/paging-000?thread="+ordered[index]+"&replies_page=2&interactions_page=1", 200)
		nav := data["comment_navigation"].(pageNavigation)
		if nav.Page != index/20+1 || nav.TotalPage != 3 || nav.JumpKey != "comment_page" ||
			len(nav.JumpKeep) != 1 || nav.JumpKeep[0] != (queryField{"interactions_page", "1"}) || nav.JumpAction != "/paging-000#comments" ||
			strings.Contains(nav.Next+nav.Previous, "thread") || strings.Contains(nav.Next+nav.Previous, "replies_page") ||
			data["article"].(*model.Article).Comments[index%20].ID != ordered[index] || data["noindex"] != false ||
			data["canonical_path"] != "/paging-000" || data["focused_comment"] != ordered[index] {
			t.Fatalf("focused comment at %d: %+v", index, nav)
		}
	}
	request("/paging-000?thread=invalid", 400)
	request("/paging-000?thread="+root+"&replies_page=0", 400)
	request("/paging-private?thread="+root, 404)
	request("/paging-001?thread="+root, 404)
	var child model.Comment
	if err := db.Where("reply_to = ?", root).First(&child).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Comment{}).Where("id = ?", root).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	request("/paging-000?thread="+root, 404)
	request("/paging-000?thread="+child.ID, 404)
	if pg := request("/paging-000?comment_page=3", 200)["comment_page"].(*pagination.Paginator); pg.TotalRecord != 22 || pg.TotalPage != 2 || len(*pg.Records.(*[]*model.Comment)) != 0 {
		t.Fatalf("hidden branch or incorrect empty window: %+v", pg)
	}
	actor = &reader
	request("/admin/media?page=2", 403)
	data = request("/account/oidc/clients?page=2", 200)
	// Views are a private per-owner slice, not the administrator's collection.
	if data["navigation"].(pageNavigation).Next != "" || reflect.ValueOf(data["clients"]).Len() != 8 {
		t.Fatal("unexpected third app page")
	}
	// Counted lists know their last page, so the themes can offer a page jump.
	if nav := data["navigation"].(pageNavigation); nav.TotalPage != 2 || nav.JumpKey != "page" || nav.JumpAction != "/account/oidc/clients#clients" {
		t.Fatalf("app navigation lacks the page jump: %+v", nav)
	}
	actor = &admin
	data = request("/account/oidc/clients?page=2", 200)
	if data["navigation"].(pageNavigation).Next != "" || reflect.ValueOf(data["clients"]).Len() != 0 {
		t.Fatal("owner filter lost")
	}
	data = request("/account/security?passkeys_page=2", 200)
	if len(data["passkeys"].([]model.Passkey)) != 2 {
		t.Fatal("passkeys not paginated")
	}
	if nav := data["passkeys_navigation"].(pageNavigation); nav.TotalPage != 2 || nav.JumpKey != "passkeys_page" || nav.JumpAction != "/account/security#passkeys" {
		t.Fatalf("passkey navigation lacks the page jump: %+v", nav)
	}
	request("/account/security?passkeys_page=1001", 400)
	// Empty media libraries must still provide a way back from a stale page.
	data = request("/admin/media?page=2", 200)
	if nav := data["navigation"].(pageNavigation); nav.Next != "" || nav.Previous == "" {
		t.Fatal("invalid empty media navigation")
	}
}
