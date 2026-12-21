//go:build postgres_test

package router

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

const spoilerBody = "opening\n\n```spoiler\n**ending**\n```\n\ncredits"

func TestPostgresNoteComparisonKeepsWarnings(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/{slug}/compare/{versions}", articleCompare)
	v := notePollForm("revisions")
	v.Set("cw", "Plot twist")
	v.Set("content", "Original\n\n```access:private\nrestricted\n```")
	a := publishNotePoll(t, s, save, v)
	revision := model.ArticleHistory{ArticleID: a.ID, Title: a.Title, Version: 1, Content: a.Content, ContentWarning: a.ContentWarning}
	if err := s.db.Create(&revision).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&a).Updates(map[string]any{"content": spoilerBody, "content_warning": "", "version": 2}).Error; err != nil {
		t.Fatal(err)
	}
	for _, pair := range []string{"v1...v2", "v2...v2"} {
		code, page, _ := s.page(t, "GET", "/revisions/compare/"+pair, "", nil)
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
		if err != nil {
			t.Fatal(err)
		}
		folded := doc.Find("details.content-warning:not([open]) .compare-changes")
		if code != 200 || !strings.Contains(folded.Text(), "ending") || strings.Contains(folded.Text(), "restricted") || folded.Find("pre").Length() > 0 || strings.Contains(page, "Plot twist") != (pair == "v1...v2") {
			t.Errorf("comparison %s exposed hidden text or lost warning (HTTP %d): %q", pair, code, folded.Text())
		}
	}
}

func TestPostgresNoteContentWarning(t *testing.T) {
	s, save := editorSite(t)
	v := notePollForm("warning-poll")
	v.Set("content", spoilerBody+"\n\n```access:private\nprivate-part\n```")
	v.Set("cw", "  plot <twist>  ")
	a := publishNotePoll(t, s, save, v)
	read := outboxReader(t, s.fediverseTestSite)
	obj := read(articleObjectIDOf(&a))
	if obj.String("summary") != "plot <twist>" || obj["sensitive"] != true || obj["anyOf"] == nil || !strings.Contains(obj.String("content"), "<strong>ending</strong>") || strings.Contains(obj.String("content"), "private-part") || strings.Contains(obj.String("content"), "spoiler") {
		t.Errorf("wrong federated warning/poll/filtered body: %v", obj)
	}
	s.pages.Get("/{slug}", article)
	s.pages.Get("/notes/", notes)
	s.pages.Get("/account/publish", publish)
	for _, path := range []string{"/warning-poll", "/notes/"} {
		code, page, _ := s.page(t, "GET", path, "", nil)
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
		if err != nil {
			t.Fatal(err)
		}
		warning := doc.Find("details.content-warning")
		part := warning.Find("details.spoiler")
		if code != 200 || warning.ChildrenFiltered("summary").Text() != "plot <twist>" || warning.Is("[open]") || part.Is("[open]") || part.Find("strong").Text() != "ending" || strings.Contains(part.Text(), "opening") || !strings.Contains(warning.Text(), "credits") || !strings.Contains(warning.Text(), "Coffee") || strings.Contains(page, "private-part") || strings.Contains(doc.Find("head").Text(), "ending") {
			t.Errorf("%s: missing closed warning around body, spoiler and poll or exposed hidden content, status %d", path, code)
		}
	}
	if code, body, _ := s.page(t, "GET", "/account/publish?id="+a.ID, "author-session", nil); code != 200 || !strings.Contains(body, `value="plot &lt;twist&gt;"`) {
		t.Errorf("warning lost on editing %d", code)
	}
	item := publicFeedItems([]model.Article{a})[0]
	if strings.Contains(item.Content+item.Description, "ending") || !strings.Contains(item.Content, "plot") || strings.Contains(item.Content, "<twist>") {
		t.Errorf("unsafe feed: %s", item.Content)
	}
	doc := solitudes.CurrentSearchDocument(&a)
	if strings.Contains(doc.Content, "ending") || doc.Choices != "" {
		t.Error("search excerpt or choices bypass warning")
	}
	edit := articleForm(a, model.VisibilityPublic, "")
	edit.Set("cw", "")
	if code := save(edit); code != 200 {
		t.Fatal(code)
	}
	if obj = read(articleObjectIDOf(&a)); obj["sensitive"] != true || obj.String("summary") == "" || strings.Contains(obj.String("summary"), "twist") {
		t.Error("partial spoiler alone needs fallback warning")
	}
	edit.Set("content", "no spoilers")
	if code := save(edit); code != 200 {
		t.Fatal(code)
	}
	if obj = read(articleObjectIDOf(&a)); obj["sensitive"] == true || obj.String("summary") != "" {
		t.Error("removed warning still federated")
	}
}

func TestPostgresNoteWarningValidation(t *testing.T) {
	s, save := editorSite(t)
	for i, tc := range []struct{ key, value string }{{"cw", strings.Repeat("字", 301)}, {"cw", "ab\x00cd"}, {"content", "```spoiler\nmissing close"}, {"content", "````spoiler\n```access:private\nsecret\n```\n````"}, {"audience", "followers"}} {
		v := notePollForm(fmt.Sprintf("invalid-warning-%d", i))
		v.Set(tc.key, tc.value)
		if code := save(v); code != 400 {
			t.Errorf("invalid %s got %d", tc.key, code)
		}
	}
	v := articleForm(model.Article{Slug: "max-warning", ObjectType: model.ObjectNote, Content: "text"}, model.VisibilityPublic, "")
	v.Set("cw", strings.Repeat("字", 300))
	if code := save(v); code != 200 {
		t.Fatal(code)
	}
	for _, audience := range []string{"followers", "unlisted"} {
		form := url.Values{"action": {"publish_status"}, "audience": {audience}, "body": {"```access:private\nsecret\n```"}}
		if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 400 {
			t.Errorf("sent restricted Markdown to %s: %d", audience, code)
		}
		form.Set("body", spoilerBody)
		if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
			t.Fatalf("publish %s: %d", audience, code)
		}
		var status model.FederatedStatus
		if err := s.db.Take(&status, "audience=?", audience).Error; err != nil {
			t.Fatal(err)
		}
		obj := statusDocument(&status)
		if obj["sensitive"] != true || obj["summary"] == "" || strings.Contains(obj["content"].(string), "spoiler") || !strings.Contains(obj["content"].(string), "ending") {
			t.Errorf("off-list spoiler %v", obj)
		}
	}
}

func TestPostgresNoteSpoilerDiscovery(t *testing.T) {
	s, save := editorSite(t)
	v := notePollForm("hidden-ending")
	v.Set("content", "Opening\n\n```spoiler\n[Review](https://public.example/review)\n```\n\n````access:private\n```spoiler\n[Draft](https://private.example/draft)\n```\n````")
	v.Set("cw", "**ending details**")
	v.Set("content", v.Get("content")+"\n\n![ending](https://media.example/cover.png)")
	a := publishNotePoll(t, s, save, v)
	if media, err := publicMediaArticles(s.db.Where("id = ?", a.ID), 0, 1); err != nil || len(media) != 0 {
		t.Errorf("media list included an image behind a warning: %d, %v", len(media), err)
	}
	if got := articleOutboundLinks(&a); len(got) != 1 || got[0] != "https://public.example/review" {
		t.Errorf("wrong public links: %v", got)
	}
	s.pages.Get("/llms.txt", llmsDirectory)
	s.pages.Get("/read/:id/article.md", articleMachineContent)
	for _, path := range []string{"/llms.txt", "/read/" + a.ID + "/article.md"} {
		code, body, _ := s.page(t, "GET", path, "author-session", nil)
		if code != 200 || strings.Contains(body, "Opening") || strings.Contains(body, "private.example") || strings.Contains(body, "public.example") || !strings.Contains(body, `\*\*ending details\*\*`) {
			t.Errorf("machine preview %s: %d, %q", path, code, body)
		}
	}
}
