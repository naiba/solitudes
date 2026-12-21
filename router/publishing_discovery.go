package router

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
	"gorm.io/gorm"
)

type subscriptionLink struct{ Title, Media, URL string }

func publishingDiscovery(data viewData) {
	var links []subscriptionLink
	add := func(f subscription, label string) {
		for _, format := range []string{"rss", "atom", "json"} {
			f.Format = format
			media := map[string]string{"rss": "application/rss+xml", "atom": "application/atom+xml", "json": "application/feed+json"}[format]
			links = append(links, subscriptionLink{label + " · " + strings.ToUpper(format), media, publicBaseURL() + f.address()})
		}
	}
	if profile, ok := data["profile"].(model.Account); ok && profile.Username != nil && profile.Role.CanPublish() {
		if isFederated(&profile) {
			data["activity_url"] = actorID(profile.ID)
		}
		scopes := []string{"author", "with_replies", "media"}
		if data["media_tab"] == true {
			scopes = []string{"media", "author", "with_replies"}
		}
		for _, scope := range scopes {
			label := profile.Nickname
			if scope != "author" {
				label += " · " + strings.ReplaceAll(scope, "_", " ")
			}
			add(subscription{Scope: scope, Author: *profile.Username}, label)
		}
	}
	if a, ok := data["current_public_article"].(*model.Article); ok && a.Public() {
		if a.IsBook {
			add(subscription{Scope: "books", Target: a.ID}, a.Title)
		}
		add(subscription{Scope: "comments", Target: a.ID}, a.Title+" · Comments")
		data["oembed_url"] = publicBaseURL() + "/api/oembed?url=" + url.QueryEscape(publicBaseURL()+articlePathOf(a))
		if federatesAsArticle(a) && isFederated(&a.Author) {
			data["activity_url"] = articleObjectIDOf(a)
			data["fediverse_creator"] = fediverseHandle(&a.Author)
		}
	}
	if tag, ok := data["tag"].(string); ok && data["what"] == "tags" {
		add(subscription{Scope: "tags", Target: tag}, "#"+tag)
	} else if data["what"] == "notes" {
		add(subscription{Scope: "notes"}, "Notes")
	} else if data["what"] == "posts" {
		add(subscription{Scope: "posts"}, "Posts")
	}
	add(subscription{}, solitudes.System.Config().Site.SpaceName)
	data["subscription_links"] = links
}

// oEmbed never fetches a submitted URL or uses the visitor's session.
// Rich markup contains only escaped text and a locally generated link.
func articleEmbed(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	if format := q.Get("format"); format != "" && format != "json" {
		return writeStatus(w, 501)
	}
	u, err := url.Parse(q.Get("url"))
	if err != nil || len(q["url"]) != 1 || u.User != nil || u.Scheme+"://"+u.Host != publicBaseURL() || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return writeStatus(w, 404)
	}
	slug, err := siteurl.DecodeArticleSlug(strings.TrimPrefix(u.EscapedPath(), "/"))
	if err != nil {
		return writeStatus(w, 404)
	}
	var a model.Article
	err = solitudes.System.DB.WithContext(r.Context()).Preload("Author").Take(&a, "slug=? AND visibility='public'", slug).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return writeStatus(w, 404)
	}
	if err != nil {
		return err
	}
	dim := func(key string, n int) int {
		if q.Has(key) {
			v, err := strconv.Atoi(q.Get(key))
			if err != nil || v <= 0 {
				return 0
			}
			return min(v, n)
		}
		return n
	}
	width, height := dim("maxwidth", 550), dim("maxheight", 240)
	if width == 0 || height == 0 {
		return writeStatus(w, 400)
	}
	link := html.EscapeString(publicBaseURL() + articlePathOf(&a))
	body := html.EscapeString(mdExcerpt(a.ContentFor(nil, nil), 200))
	markup := `<blockquote cite="` + link + `"><p>` + body + `</p><a href="` + link + `">` + html.EscapeString(a.Title) + `</a></blockquote>`
	w.Header().Set("Cache-Control", "no-store")
	return writeJSON(w, 200, map[string]any{"version": "1.0", "type": "rich", "title": a.Title, "author_name": a.Author.Nickname, "provider_name": solitudes.System.Config().Site.SpaceName, "provider_url": publicBaseURL(), "html": markup, "width": width, "height": height, "cache_age": 0})
}
