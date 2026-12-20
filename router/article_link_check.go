package router

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/content"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/siteurl"
)

const articleCheckLimit = 20

var articleChecks = make(chan struct{}, 2)

type linkWarning struct {
	Position int    `json:"position"`
	Kind     string `json:"kind"`
	Reason   string `json:"reason"`
	Status   int    `json:"status,omitempty"`
}
type linkReport struct {
	Checked    int           `json:"checked"`
	Skipped    int           `json:"skipped"`
	Restricted bool          `json:"restricted"`
	Warnings   []linkWarning `json:"warnings"`
}

// Checking an unsaved draft is an explicit author action. Never send private
// paragraphs to a remote endpoint or require a successful check to publish.
func checkArticleLinks(w http.ResponseWriter, r *http.Request) error {
	var form publishArticle
	if err := decodeRequestBody(r, &form); err != nil || len(form.Content) > 1<<20 || !form.Visibility.Valid() || content.Validate(form.Content) != nil {
		return writeStatus(w, 400)
	}
	report := linkReport{Warnings: []linkWarning{}}
	a := model.Article{Content: form.Content, Visibility: form.Visibility}
	if !a.Public() {
		report.Restricted = true
		return writeJSON(w, 200, report)
	}
	select {
	case articleChecks <- struct{}{}:
		defer func() { <-articleChecks }()
	default:
		return writeStatus(w, 429)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(articleMarkdown("", a.ContentFor(nil, nil))))
	if err != nil {
		return err
	}
	base, err := url.Parse(publicBaseURL() + "/")
	if err != nil {
		return err
	}
	type target struct {
		address *url.URL
		warning linkWarning
	}
	var targets []target
	seen := map[string]bool{}
	doc.Find("a[href],img[src]").Each(func(i int, node *goquery.Selection) {
		kind, attr := "link", "href"
		if node.Is("img") {
			kind, attr = "image", "src"
		}
		raw := strings.TrimSpace(node.AttrOr(attr, ""))
		if strings.HasPrefix(raw, "#") || strings.HasPrefix(raw, "mailto:") || strings.HasPrefix(raw, "tel:") {
			return
		}
		address, err := base.Parse(raw)
		if err != nil || raw == "" {
			address = nil
		} else {
			address.Fragment = ""
			key := kind + address.String()
			if seen[key] {
				return
			}
			seen[key] = true
		}
		if len(targets) >= articleCheckLimit {
			report.Skipped++
			return
		}
		targets = append(targets, target{address, linkWarning{Position: i + 1, Kind: kind}})
	})
	// Bounded parallelism, but report failures in the same order as the draft.
	client := remoteReadClient(ctx)
	defer client.CloseIdleConnections()
	var workers sync.WaitGroup
	for n := 0; n < min(3, len(targets)); n++ {
		workers.Go(func() {
			for i := n; i < len(targets); i += 3 {
				target := &targets[i]
				checkDestination(ctx, client, base, target.address, &target.warning)
			}
		})
	}
	workers.Wait()
	for _, t := range targets {
		if t.warning.Reason == "skip" {
			report.Skipped++
			continue
		}
		report.Checked++
		if t.warning.Reason != "" {
			report.Warnings = append(report.Warnings, t.warning)
		}
	}
	return writeJSON(w, 200, report)
}

func checkDestination(ctx context.Context, client *http.Client, base, u *url.URL, out *linkWarning) {
	if u == nil || validateFetchURL(u.String()) != nil {
		out.Reason = "invalid"
		return
	}
	if strings.EqualFold(u.Hostname(), base.Hostname()) {
		checkLocalDestination(solitudes.System.DB.WithContext(ctx), u, out)
		return
	}
	ctx, cancel := context.WithTimeout(egress.WithRetryBudget(ctx), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		out.Reason = "invalid"
		return
	}
	// Check both server blocks and image blocks on every hop. Never call
	// arbitrary local routes via a redirect, or forward draft credentials.
	fetch := guardedFetch(client, false)
	if out.Kind == "image" {
		fetch = guardedFetch(fetch, true)
	}
	policy := fetch.CheckRedirect
	fetch.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) > 2 || strings.EqualFold(next.URL.Hostname(), base.Hostname()) {
			return http.ErrUseLastResponse
		}
		return policy(next, via)
	}
	resp, err := fetch.Do(req)
	if err != nil {
		out.Reason = "unknown"
		return
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 404 || resp.StatusCode == 410:
		out.Reason = "missing"
		out.Status = resp.StatusCode
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		out.Reason = "unknown"
		out.Status = resp.StatusCode
	case out.Kind == "image" && !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "image/"):
		out.Reason = "format"
	}
}

func checkLocalDestination(db *gorm.DB, u *url.URL, out *linkWarning) {
	path := u.EscapedPath()
	var query *gorm.DB
	switch {
	case strings.HasPrefix(path, "/read/") && strings.HasSuffix(path, "/poll"):
		out.Kind = "poll"
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/read/"), "/poll")
		if !canonicalPollID(id) {
			out.Reason = "invalid"
			return
		}
		// Closed polls remain readable. Never apply voting eligibility here.
		query = publicTopicPolls(db).Where("id=?", id)
	case strings.HasPrefix(path, "/upload/"):
		file, err := os.OpenInRoot("data/upload", strings.TrimPrefix(u.Path, "/upload/"))
		if err != nil {
			out.Reason = "missing"
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			out.Reason = "missing"
			return
		}
		if out.Kind == "image" {
			var header [512]byte
			n, _ := file.Read(header[:])
			if !strings.HasPrefix(http.DetectContentType(header[:n]), "image/") && !strings.HasSuffix(strings.ToLower(path), ".svg") {
				out.Reason = "format"
			}
		}
		return
	case siteurl.IsSystemPath(path):
		out.Reason = "skip"
		return
	default:
		slug, err := siteurl.DecodeArticleSlug(strings.TrimPrefix(path, "/"))
		if err != nil {
			out.Reason = "skip"
			return
		}
		query = model.ReadableArticles(db, nil, nil).Where("slug=?", slug)
	}
	var count int64
	if err := query.Model(&model.Article{}).Count(&count).Error; err != nil {
		out.Reason = "unknown"
	} else if count == 0 {
		out.Reason = "missing"
	}
}
