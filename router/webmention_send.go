package router

import (
	"context"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/webmention"
)

// maxWebmentionTargets bounds how many sites one save notifies.
const maxWebmentionTargets = 100

// articleOutboundLinks lists the other sites a public article links to, as
// an anonymous reader sees it.
func articleOutboundLinks(article *model.Article) []string {
	if !article.Public() {
		return nil
	}
	rendered := mdRender(article.GetIndexID(), article.ContentFor(nil, accessNotice))
	document, err := goquery.NewDocumentFromReader(strings.NewReader(rendered))
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var links []string
	document.Find("a[href]").Each(func(_ int, anchor *goquery.Selection) {
		href, _ := anchor.Attr("href")
		parsed, err := url.Parse(href)
		if err != nil || validateFetchURL(href) != nil || strings.EqualFold(parsed.Host, siteHost()) {
			return
		}
		parsed.Fragment = ""
		target := parsed.String()
		if !seen[target] && len(links) < maxWebmentionTargets {
			seen[target] = true
			links = append(links, target)
		}
	})
	return links
}

// sendArticleWebmentions notifies every site the article links to now or
// linked to before (W3C Webmention §3.1.1: a removed link must be told, so
// the receiver can withdraw the mention). withdrawn marks a deleted or no
// longer public article: every site it ever mentioned is told once more.
func sendArticleWebmentions(article *model.Article, withdrawn bool) {
	db := solitudes.System.DB
	var previous []model.SentWebmention
	if err := db.Where("article_id = ?", article.ID).Find(&previous).Error; err != nil {
		log.Printf("webmention sending for %s: %v", article.ID, err)
		return
	}
	var current []string
	if !withdrawn {
		current = articleOutboundLinks(article)
	}
	targets := map[string]bool{}
	for _, link := range current {
		targets[link] = true
	}
	for _, sent := range previous {
		targets[sent.Target] = true
	}
	if len(targets) == 0 {
		return
	}
	source := publicBaseURL() + siteurl.ArticlePath(article.Slug)
	// Remember what the article links to now; the next save compares with it.
	if err := db.Where("article_id = ?", article.ID).Delete(&model.SentWebmention{}).Error; err != nil {
		log.Printf("webmention sending for %s: %v", article.ID, err)
		return
	}
	for _, link := range current {
		db.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.SentWebmention{ArticleID: article.ID, Target: link})
	}
	// Only the slow network part runs in the background. Database work stays
	// in the request: a goroutine that touched solitudes.System.DB after the
	// handler returned crashed with a nil DB once the server (or a test)
	// released it.
	sendWebmentionsInBackground(source, targets)
}

// sendWebmentionsInBackground is replaced in tests that must wait for delivery.
var sendWebmentionsInBackground = func(source string, targets map[string]bool) {
	go deliverWebmentions(source, targets)
}

func deliverWebmentions(source string, targets map[string]bool) {
	client := newFediverseClient()
	defer client.CloseIdleConnections()
	for target := range targets {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		endpoint, err := webmention.DiscoverEndpoint(ctx, client, target)
		if err == nil {
			err = webmention.Send(ctx, client, endpoint, source, target)
		}
		cancel()
		if err != nil && err != webmention.ErrNoEndpoint {
			log.Printf("webmention from %s to %s: %v", source, target, err)
		}
	}
}
