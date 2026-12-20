package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/pkg/translator"
)

// Admin pages read the admin catalog: the site theme's "next" (the next
// article) used to replace the admin's "next" (the next page).
func TestAdminPagesUseTheAdminCatalog(t *testing.T) {
	t.Chdir("..")
	previousSite, previousAdmin := translator.Trans, translator.AdminTrans
	t.Cleanup(func() { translator.Trans, translator.AdminTrans = previousSite, previousAdmin })
	translator.Reload("folio", "default")
	wording := func(path string) string {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Accept-Language", "zh-CN")
		if err := trans(httptest.NewRecorder(), request); err != nil {
			t.Fatal(err)
		}
		return requestValue(request, solitudes.CtxTranslator).(*translator.Translator).T("next")
	}
	for _, path := range []string{"/admin/comments", "/account", "/account/articles", "/following", "/following/private", "/authorize_interaction"} {
		if got := wording(path); got != "下一页" {
			t.Errorf("%s next = %q", path, got)
		}
	}
	for _, path := range []string{"/some-article", "/accounts", "/following-up", "/replies/abc", "/users/abc"} {
		if got := wording(path); got != "下一篇" {
			t.Errorf("%s next = %q", path, got)
		}
	}
}
