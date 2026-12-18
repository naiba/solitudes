package translator

import (
	"os"
	"path/filepath"
	"testing"
)

// Site and admin themes reuse key names with different wording ("next" is
// the next article on the site, the next page in the admin). One merged
// catalog let the site theme rewrite every admin page.
func TestAdminPagesKeepTheAdminWording(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	if _, err := os.Stat("resource/themes/site/folio/translations/zh.json"); err != nil {
		t.Fatal(err)
	}
	previousSite, previousAdmin := Trans, AdminTrans
	t.Cleanup(func() { Trans, AdminTrans = previousSite, previousAdmin })
	Reload("folio", "default")
	site, _ := Trans.GetTranslator("zh")
	admin, _ := AdminTrans.GetTranslator("zh")
	if got, _ := site.T("next"); got != "下一篇" {
		t.Errorf("site next = %q", got)
	}
	if got, _ := admin.T("next"); got != "下一页" {
		t.Errorf("admin next = %q, want the admin wording", got)
	}
	if got, _ := admin.T("all_comments"); got != "全部评论" {
		t.Errorf("admin all_comments = %q", got)
	}
	// Keys only one side defines stay available to both.
	if got, _ := admin.T("follow_on_fediverse"); got == "" {
		t.Error("a site-only key is missing from the admin catalog")
	}
}
