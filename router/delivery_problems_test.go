package router

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	html "github.com/gofiber/template/html/v2"

	"github.com/naiba/solitudes/pkg/translator"
)

func TestDeliveryReasonExplainsTheAnswer(t *testing.T) {
	for status, want := range map[int]string{
		0: "delivery_reason_unreachable", 401: "delivery_reason_signature", 403: "delivery_reason_refused",
		404: "delivery_reason_gone", 410: "delivery_reason_gone", 413: "delivery_reason_too_large",
		400: "delivery_reason_rejected", 422: "delivery_reason_rejected", 429: "delivery_reason_unreachable",
		500: "delivery_reason_unreachable", 503: "delivery_reason_unreachable",
	} {
		if got := deliveryReason(status); got != want {
			t.Errorf("HTTP %d: %s, want %s", status, got, want)
		}
	}
	if activityName(map[string]any{"type": "Update", "object": map[string]any{"type": "Person"}}) != profileUpdateActivity ||
		activityName(map[string]any{"type": "Delete", "object": "https://x.example/1"}) != "Delete" {
		t.Fatal("activity names")
	}
}

// The shared workspace lists failures and links to them from the bio
// field. Each public theme links only the owner back to those details.
func TestEveryThemeShowsDeliveryProblems(t *testing.T) {
	t.Chdir("..")
	workspace := html.New("resource/themes/admin/default/templates", ".html")
	setFuncMap(workspace)
	if err := workspace.Load(); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	problems := deliveryProblems{
		Profile:    []deliveryProblem{{Host: "mastodon.example", Reason: "delivery_reason_too_large", Status: 413, At: at, Profile: true}},
		Failed:     []deliveryProblem{{Host: "strict.example", Reason: "delivery_reason_refused", Status: 403, At: at}},
		FailedMore: 3, Retrying: 2,
	}
	for _, theme := range []string{"cactus", "folio", "indie"} {
		publicCatalog, workspaceCatalog := translator.Build(theme, "default")
		publicTr, _ := publicCatalog.GetTranslator("zh")
		tr, _ := workspaceCatalog.GetTranslator("zh")
		translated := &translator.Translator{Translator: tr, Trans: tr}
		engine := html.New("resource/themes/site/"+theme+"/templates", ".html")
		setFuncMap(engine)
		if err := engine.Load(); err != nil {
			t.Fatal(err)
		}
		render := func(view string, value deliveryProblems) *goquery.Document {
			t.Helper()
			var output bytes.Buffer
			templates, catalog := workspace, translated
			if strings.HasPrefix(view, "site/") {
				templates, catalog = engine, &translator.Translator{Translator: publicTr, Trans: publicTr}
			}
			if err := templates.Render(&output, view, viewData{"problems": value, "tr": catalog}); err != nil {
				t.Fatalf("%s %s: %v", theme, view, err)
			}
			doc, err := goquery.NewDocumentFromReader(&output)
			if err != nil {
				t.Fatal(err)
			}
			return doc
		}
		doc := render("admin/delivery_problems", problems)
		notice := doc.Find(`[data-testid="delivery-problems"]`)
		if notice.Length() != 1 || notice.AttrOr("id", "") != "fediverse-delivery" {
			t.Fatalf("%s: notice missing", theme)
		}
		// Folded by default to one line that still says how many servers
		// missed the profile (1) and other content (1 listed + 3 more).
		if _, open := notice.Attr("open"); open || goquery.NodeName(notice) != "details" {
			t.Errorf("%s: delivery problems must start folded", theme)
		}
		summary := notice.Find(`[data-testid="delivery-problems-summary"]`)
		wantSummary := translated.T("delivery_summary_profile", "1") + translated.T("delivery_summary_separator") + translated.T("delivery_summary_content", "4")
		if summary.Length() != 1 || goquery.NodeName(summary) != "summary" || summary.Find(".delivery-notice-count").Text() != wantSummary {
			t.Errorf("%s: folded summary %q, want %q", theme, summary.Find(".delivery-notice-count").Text(), wantSummary)
		}
		if !strings.Contains(summary.Text(), translated.T("delivery_see_details")) || !strings.Contains(summary.Text(), translated.T("delivery_collapse")) {
			t.Errorf("%s: summary lacks its open and close labels", theme)
		}
		if script := doc.Find("script").Text(); !strings.Contains(script, "hashchange") || !strings.Contains(script, `a[href="#fediverse-delivery"]`) {
			t.Errorf("%s: links to the details must open them", theme)
		}
		onlyContent := render("admin/delivery_problems", deliveryProblems{Failed: problems.Failed}).Find(".delivery-notice-count").Text()
		if onlyContent != translated.T("delivery_summary_content", "1") {
			t.Errorf("%s: summary with content problems only %q", theme, onlyContent)
		}
		profile := doc.Find(`[data-testid="delivery-profile-problem"]`)
		if profile.Length() != 1 || !strings.Contains(profile.Text(), "mastodon.example") || !strings.Contains(profile.Text(), translated.T("delivery_reason_too_large")) || !strings.Contains(profile.Text(), "HTTP 413") {
			t.Errorf("%s: profile problem %q", theme, profile.Text())
		}
		if content := doc.Find(`[data-testid="delivery-content-problem"]`); content.Length() != 1 || !strings.Contains(content.Text(), "strict.example") {
			t.Errorf("%s: content problem %q", theme, content.Text())
		}
		if !strings.Contains(doc.Find(`[data-testid="delivery-more"]`).Text(), "3") || !strings.Contains(doc.Find(`[data-testid="delivery-retrying"]`).Text(), "2") {
			t.Errorf("%s: counts of more and retrying servers", theme)
		}
		warning := render("admin/delivery_bio_warning", problems).Find(`[data-testid="bio-delivery-warning"]`)
		if warning.Length() != 1 || warning.Find("a").AttrOr("href", "") != "#fediverse-delivery" || !strings.Contains(warning.Text(), "1") {
			t.Errorf("%s: introduction field warning %q", theme, warning.Text())
		}
		owner := render("site/delivery_owner_notice", problems).Find(`[data-testid="delivery-owner-notice"]`)
		if owner.Length() != 1 || owner.Find("a").AttrOr("href", "") != "/account#fediverse-delivery" {
			t.Errorf("%s: owner notice on the profile page", theme)
		}
		// Nothing wrong: nothing shown.
		for _, view := range []string{"admin/delivery_problems", "admin/delivery_bio_warning", "site/delivery_owner_notice"} {
			if text := strings.TrimSpace(render(view, deliveryProblems{Retrying: 1}).Text()); text != "" {
				t.Errorf("%s %s without refusals: %q", theme, view, text)
			}
		}
	}
}
