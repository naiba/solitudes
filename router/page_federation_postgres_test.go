//go:build postgres_test

package router

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Pages never leave the site, and an article turned into a page leaves the
// servers it reached, like one made private. Checked for visibility only,
// the page kept the article's place on other servers (no Delete went
// out), and comments on a public page went out as Notes answering an
// address that answered 404.
func TestPostgresPagesStayOffTheFediverse(t *testing.T) {
	t.Run("an article turned into a page is withdrawn", func(t *testing.T) {
		site, save := editorSite(t)
		form := articleForm(site.post, model.VisibilityPublic, "go,web")
		form.Set("template", strconv.Itoa(int(solitudes.PageTemplateID)))
		if status := save(form); status != http.StatusOK && status != http.StatusSeeOther {
			t.Fatalf("saving the article as a page: %d", status)
		}
		if deletes := queuedPayloads(t, site.db, "Delete", articleObjectID(site.post.ID)); len(deletes) != 1 {
			t.Fatalf("Deletes of the article turned into a page: %d, want 1", len(deletes))
		}
		if updates := queuedPayloads(t, site.db, "Update", articleObjectID(site.post.ID)); len(updates) != 0 {
			t.Fatalf("Updates of a page: %d", len(updates))
		}
		var stored model.Article
		if err := site.db.Take(&stored, "id = ?", site.post.ID).Error; err != nil || stored.FederationGeneration != 1 {
			t.Fatalf("the page's generation: %+v %v, want 1 (made an article again, it takes new ids)", stored.FederationGeneration, err)
		}
	})
	t.Run("a comment on a public page is not sent", func(t *testing.T) {
		site, _ := editorSite(t)
		if err := site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("template_id", solitudes.PageTemplateID).Error; err != nil {
			t.Fatal(err)
		}
		status, id := postComment(t, site, "On a page")
		if status != http.StatusOK || id == "" {
			t.Fatalf("comment: %d %q", status, id)
		}
		var queued int64
		if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id LIKE ?", commentObjectID(id)+"%").Count(&queued).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if queued != 0 {
			t.Fatalf("activities queued for a comment on a page: %d", queued)
		}
	})
}
