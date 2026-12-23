//go:build postgres_test

package router

import (
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
)

// An article withdrawn after its address changed tells the sites it
// linked to from every address it told them from: a site keeps a mention
// under the address it was sent from, and told from the new address only,
// the mentions sent from the old one stayed there.
func TestPostgresAWithdrawalIsSentFromTheAddressesTheArticleHad(t *testing.T) {
	t.Run("article withdrawn", func(t *testing.T) { checkWebmentionSourceWithdrawal(t, true) })
	t.Run("link removed", func(t *testing.T) { checkWebmentionSourceWithdrawal(t, false) })
}

func checkWebmentionSourceWithdrawal(t *testing.T, withdrawn bool) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "old-address", model.VisibilityPublic, false)
	target := "https://other.example/post"
	oldSource := publicBaseURL() + siteurl.ArticleVersionPath("old-address", 1)
	firstSource := publicBaseURL() + siteurl.ArticleVersionPath("first-address", 1)
	if err := db.Create(&model.SentWebmention{ArticleID: article.ID, Target: target}).Error; err != nil {
		t.Fatal(err)
	}
	sentAt := time.Now()
	for _, source := range []string{firstSource, oldSource} {
		if err := db.Create(&model.OutgoingWebmention{ArticleID: &article.ID, Source: source, Target: target, Status: model.OutgoingWebmentionSent,
			NextAttemptAt: sentAt, SentAt: &sentAt}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&article).Update("slug", "new-address").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.FediverseDelivery{}, &model.DiscardedCreate{}, &model.Comment{}); err != nil {
		t.Fatal(err)
	}
	if _, err := model.PruneFederationRecords(t.Context(), db, time.Now().Add(91*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	article.Content = "The link has been removed."
	queue, err := prepareArticleWebmentions(&article, withdrawn)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(queue); err != nil {
		t.Fatal(err)
	}
	var pending []model.OutgoingWebmention
	if err := db.Where("status = ?", model.OutgoingWebmentionPending).Order("source").Find(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || !pending[0].Withdrawn || !pending[1].Withdrawn || pending[0].Source != firstSource || pending[1].Source != oldSource || pending[0].Target != target || pending[1].Target != target {
		t.Fatalf("withdrawals queued: %+v, want from %s and %s", pending, firstSource, oldSource)
	}
}

func TestPostgresUnsupportedWebmentionTargetsStayOutOfTheQueue(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "links", model.VisibilityPublic, false)
	article.Content = "[unreachable](https://other.example:8899/post)"
	if err := sendArticleWebmentions(&article, false); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{&model.SentWebmention{}, &model.OutgoingWebmention{}} {
		var count int64
		if err := db.Model(row).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("%T: %d %v", row, count, err)
		}
	}
}
