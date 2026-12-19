//go:build postgres_test

package router

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
)

func pollReference(p model.Article) string {
	return "[Poll](/read/" + p.ID + "/poll)"
}

func articlePollPage(t *testing.T, s *followingTestSite, token string) *goquery.Selection {
	t.Helper()
	code, body, _ := s.page(t, "GET", articlePathOf(&s.post), token, nil)
	if code != 200 {
		t.Fatalf("article %s: %d", s.post.Slug, code)
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	article := doc.Find("#article-body")
	if article.Length() != 1 {
		t.Fatal("article body missing")
	}
	return article
}

func TestPostgresTopicPollThemeResults(t *testing.T) {
	for _, name := range []string{"indie", "cactus", "folio"} {
		t.Run(name, func(t *testing.T) {
			s := newFollowingTestSite(t, name)
			themes, err := theme.LoadThemes("resource/themes")
			if err != nil {
				t.Fatal(err)
			}
			model.SyncThemeConfig(solitudes.System.Config(), themes)
			s.pages.Get("/", index)
			s.pages.Get("/tags/{tag}/", tags)
			s.pages.Get("/{slug}", article)
			s.pages.Post("/api/topic-vote", requireAccount, voteOnTopic)
			if err := s.db.Model(&s.reader).Update("role", model.RoleUser).Error; err != nil {
				t.Fatal(err)
			}
			poll, err := newPoll("Tea\nCoffee", "5", "minutes", false, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			p := model.Article{Slug: "drinks", AuthorID: &s.author.ID, RawTags: "Topic", TopicPoll: poll,
				Content: topicPollForm("drinks").Get("content"), TemplateID: solitudes.ArticleTemplateID, Visibility: model.VisibilityPublic, Version: 1}
			if err := s.db.Create(&p).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Model(&s.post).Update("content", pollReference(p)).Error; err != nil {
				t.Fatal(err)
			}
			if code, _, _ := s.page(t, "POST", "/api/topic-vote", "author-session", topicVoteForm(p, "Coffee")); code != 303 {
				t.Fatal(code)
			}
			cardAt := func(path, token string) *goquery.Selection {
				t.Helper()
				code, body, _ := s.page(t, "GET", path, token, nil)
				doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
				if code != 200 || err != nil || strings.Contains(body, "forbidden") {
					t.Fatalf("%s as %q: status %d, private text leaked or invalid page: %v", path, token, code, err)
				}
				card := doc.Find(".topic-poll")
				if card.Length() != 1 || card.Find("time[datetime]").Length() != 1 {
					t.Fatalf("%s as %q: missing poll or deadline", path, token)
				}
				return card
			}
			paths := []string{"/", "/tags/Topic/", articlePathOf(&p), articlePathOf(&s.post)}
			for _, path := range paths {
				guest := cardAt(path, "")
				reader := cardAt(path, "reader-session")
				if guest.Find("form, progress, .topic-poll-option strong").Length() != 0 || guest.Find(".topic-poll-status a[href^='/login']").Length() != 1 ||
					reader.Find("input[name=choice][type=radio]").Length() != 2 || reader.Find("progress, .topic-poll-option strong").Length() != 0 {
					t.Errorf("%s: incorrect ballot controls or results visible before voting", path)
				}
			}
			// Time passes without an editor saving the article or anyone voting again.
			if q := s.db.Exec("UPDATE articles SET topic_poll=jsonb_set(topic_poll,'{EndsAt}',to_jsonb(now()-interval '1 minute')) WHERE id=?", p.ID); q.Error != nil || q.RowsAffected != 1 {
				t.Fatalf("expire poll: rows=%d error=%v", q.RowsAffected, q.Error)
			}
			for _, path := range paths {
				for _, token := range []string{"", "reader-session"} {
					card := cardAt(path, token)
					if card.Find("form, input, button, a[href^='/login']").Length() != 0 || card.Find(".topic-poll-status strong").Length() != 1 ||
						card.Find("progress[aria-label=Tea][value='0'][max='1']").Length() != 1 || card.Find("progress[aria-label=Coffee][value='1'][max='1']").Length() != 1 {
						t.Errorf("%s as %q: closed poll must show final counts and no voting controls: %s", path, token, card.Text())
					}
				}
			}
			if code, _, _ := s.page(t, "POST", "/api/topic-vote", "reader-session", topicVoteForm(p, "Tea")); code != 303 {
				t.Fatal(code)
			}
			checkTopicVotes(t, s, p, 1, 0, 1)
		})
	}
}

func TestPostgresArticlePollReferences(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/{slug}", article)
	s.pages.Post("/api/topic-vote", requireAccount, voteOnTopic)
	drinks := publishTopicPoll(t, s, save, topicPollForm("drinks"))
	f := topicPollForm("snacks")
	f.Set("content", "What to eat?")
	f.Set("poll_choices", "Pear\nCake")
	f.Del("poll_multiple")
	snacks := publishTopicPoll(t, s, save, f)
	s.post.Content = strings.Join([]string{"## Breakfast", pollReference(drinks), "Next question", pollReference(snacks), "Repeat", pollReference(drinks)}, "\n\n")
	if code := save(articleForm(s.post, model.VisibilityPublic, "Food")); code != 200 {
		t.Fatalf("publish: %d", code)
	}
	guest := articlePollPage(t, s, "")
	cards := guest.ChildrenFiltered(".topic-poll")
	if cards.Length() != 3 || guest.Find("form").Length() != 0 {
		t.Fatalf("expected 3 inline polls and no guest ballot, got %d polls, %d forms", cards.Length(), guest.Find("form").Length())
	}
	if !strings.Contains(cards.First().Text(), "Choose a drink") || strings.Contains(guest.Text(), "forbidden") || !strings.Contains(cards.Eq(1).Text(), "What to eat?") || cards.Eq(1).Prev().Text() != "Next question" || cards.Last().Prev().Text() != "Repeat" {
		t.Fatal("incorrect poll order or public question text", guest.Text())
	}
	anchor := cards.Last().AttrOr("id", "")
	if anchor == "" || anchor == cards.First().AttrOr("id", "") {
		t.Fatal("duplicate poll anchors")
	}
	target := articlePathOf(&s.post) + "#" + anchor
	login, err := url.Parse(cards.Last().Find(".topic-poll-status a").AttrOr("href", ""))
	if err != nil || login.Path != "/login" || login.Query().Get("return_to") != target {
		t.Fatalf("login should return to %s: %v", target, login)
	}
	member := articlePollPage(t, s, "reader-session").ChildrenFiltered(".topic-poll")
	if member.Find("input[type=checkbox]").Length() != 4 || member.Find("input[type=radio]").Length() != 2 {
		t.Fatal("single and multiple choice forms missing")
	}
	ballot := url.Values{"choice": {"Coffee"}}
	member.Last().Find("input[type=hidden]").Each(func(_ int, input *goquery.Selection) {
		ballot.Set(input.AttrOr("name", ""), input.AttrOr("value", ""))
	})
	if code, _, loc := s.page(t, "POST", "/api/topic-vote", "reader-session", ballot); code != 303 || loc != target {
		t.Fatalf("article vote: %d %q, want %s", code, loc, target)
	}
	checkTopicVotes(t, s, drinks, 1, 0, 1)
	checkTopicVotes(t, s, snacks, 0, 0, 0)
	member = articlePollPage(t, s, "reader-session").ChildrenFiltered(".topic-poll")
	if member.Find("form").Length() != 1 || member.Eq(1).Find("form").Length() != 1 || member.Find("progress[value='1']").Length() != 2 {
		t.Fatal("repeat references must share the original vote, leaving other questions open")
	}
	if code, _, _ := s.page(t, "POST", "/api/topic-vote", "reader-session", topicVoteForm(drinks, "Tea")); code != 303 {
		t.Fatalf("original poll: %d", code)
	}
	checkTopicVotes(t, s, drinks, 1, 0, 1)
	read := outboxReader(t, s.fediverseTestSite)
	obj := read(articleObjectIDOf(&s.post))
	if obj.Type() != "Article" || !strings.Contains(obj.String("content"), "/read/"+drinks.ID+"/poll") || strings.Contains(obj.String("content"), "Coffee") || obj["anyOf"] != nil {
		t.Fatalf("article must federate as links only: %v", obj)
	}
}

func TestPostgresArticlePollVisibility(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/{slug}", article)
	p := publishTopicPoll(t, s, save, topicPollForm("coffee"))
	ref := pollReference(p)
	content := strings.Join([]string{
		"See " + ref + " here", "`" + ref + "`", "```md\n" + ref + "\n```",
		"> " + ref, "[Remote](https://remote.test/read/" + p.ID + "/poll)",
		"[Not a poll](/read/" + s.post.ID + "/poll)", "[Invalid](/read/invalid/poll)",
		"```access:private\n" + ref + "\n```",
	}, "\n\n")
	if err := s.db.Model(&s.post).Update("content", content).Error; err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "reader-session"} {
		body := articlePollPage(t, s, token)
		if body.Find(".topic-poll").Length() != 0 || strings.Contains(body.Text(), "Coffee") || body.Find("blockquote a").Length() != 1 || body.Find("code").Length() < 2 {
			t.Fatalf("expanded non-reference or inaccessible polls for %q: %s", token, body.Text())
		}
	}
	author := articlePollPage(t, s, "author-session")
	if author.Find(".topic-poll").Length() != 1 || strings.Contains(author.Text(), "forbidden") {
		t.Fatalf("author should see exactly one public question in private fragment: %s", author.Text())
	}
	if code := save(articleForm(p, model.VisibilityPrivate, "Topic")); code != 200 {
		t.Fatal(code)
	}
	author = articlePollPage(t, s, "author-session")
	if author.Find(".topic-poll").Length() != 0 || strings.Contains(author.Text(), "Coffee") {
		t.Fatal("private poll options exposed")
	}
}

func TestPostgresArticlePollSources(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/admin/publish", publish)
	s.pages.Get("/read/{id}/poll", readTopicPoll)
	s.pages.Get("/read/{id}/article.md", articleMachineContent)
	s.pages.Get("/{slug}", article)
	p := publishTopicPoll(t, s, save, topicPollForm("question"))
	path := "/read/" + p.ID + "/poll"
	if err := s.db.Model(&s.post).Update("content", pollReference(p)).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&p).Update("slug", "Renamed + 茶?").Error; err != nil {
		t.Fatal(err)
	}
	if code, _, loc := s.page(t, "GET", path, "", nil); code != 302 || loc != articlePathOf(&p)+"#topic-poll-"+p.ID {
		t.Errorf("stable link after rename: %d %q", code, loc)
	}
	if code, body, _ := s.page(t, "GET", "/read/"+s.post.ID+"/article.md", "author-session", nil); code != 200 || !strings.Contains(body, path) || strings.Contains(body, "Coffee") {
		t.Errorf("machine representation: %d %s", code, body)
	}
	if body := articlePollPage(t, s, ""); body.Find(".topic-poll strong a").AttrOr("href", "") != articlePathOf(&p)+"#topic-poll-"+p.ID {
		t.Errorf("poll missing after rename: %s", body.Text())
	}
	if code, body, _ := s.page(t, "GET", "/admin/publish?id="+s.post.ID, "author-session", nil); code != 200 || !strings.Contains(body, `id="pollReferences"`) || !strings.Contains(body, "name: 'embed-polls'") || strings.Contains(body, `id="topicPollDialog"`) {
		t.Errorf("editor missing poll picker: %d", code)
	}
	if err := s.db.Delete(&p).Error; err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{path, "/read/invalid/poll", "/read/" + s.post.ID + "/poll"} {
		if code, _, _ := s.page(t, "GET", target, "author-session", nil); code != 404 {
			t.Errorf("unavailable source %s: %d", target, code)
		}
	}
	body := articlePollPage(t, s, "reader-session")
	if body.Find(".topic-poll").Length() != 0 || body.Find("a").AttrOr("href", "") != path {
		t.Fatal("deleted poll should revert to the original Markdown link")
	}
}

func TestPostgresArticlePollPicker(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/admin/api/polls", articlePollChoices)
	s.pages.Get("/read/{id}/poll", readTopicPoll)
	s.pages.Get("/{slug}", article)
	s.pages.Post("/api/topic-vote", requireAccount, voteOnTopic)
	if err := s.db.Model(&s.reader).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "reader-session"} {
		if code, _, _ := s.page(t, "GET", "/admin/api/polls", token, nil); code != 403 {
			t.Fatalf("picker available to %q: %d", token, code)
		}
	}
	if code, _, _ := s.page(t, "GET", "/admin/api/polls?page=0", "author-session", nil); code != 400 {
		t.Fatalf("zero page: %d", code)
	}
	p := publishTopicPoll(t, s, save, topicPollForm("open-poll"))
	if err := s.db.Model(&s.post).Update("content", pollReference(p)).Error; err != nil {
		t.Fatal(err)
	}
	list := func(page string, count, total int, closed bool) {
		t.Helper()
		code, body, _ := s.page(t, "GET", "/admin/api/polls?page="+page, "author-session", nil)
		var data struct {
			Polls []struct {
				ID, Question, Slug string
				Closed             bool
			}
			Total int
			Pages int
		}
		if code != 200 || json.Unmarshal([]byte(body), &data) != nil || len(data.Polls) != count || data.Total != total || data.Pages != (total+9)/10 || strings.Contains(body, "forbidden") {
			t.Fatalf("poll list: %d %s", code, body)
		}
		if count == 1 {
			choice := data.Polls[0]
			if choice.ID != p.ID || choice.Slug != p.Slug || choice.Question != "Choose a drink" || choice.Closed != closed {
				t.Fatalf("wrong picker entry: %s", body)
			}
		}
	}
	list("1", 1, 1, false)
	list("2", 0, 1, false)
	ballot := topicVoteForm(p, "Tea")
	ballot.Set("article_slug", "//remote.test")
	ballot.Set("position", "1")
	if code, _, loc := s.page(t, "POST", "/api/topic-vote", "reader-session", ballot); code != 303 || loc != articlePathOf(&p)+"#topic-poll-"+p.ID {
		t.Fatalf("unsafe redirect: %d %s", code, loc)
	}
	if err := s.db.Exec("UPDATE articles SET topic_poll=jsonb_set(topic_poll,'{EndsAt}',to_jsonb(now()-interval '1 second')) WHERE id=?", p.ID).Error; err != nil {
		t.Fatal(err)
	}
	list("1", 1, 1, true)
	// Expiration stops voting, including from forms opened before the deadline.
	// It leaves the public Question, its stable URL and each embed readable.
	if code, _, _ := s.page(t, "POST", "/api/topic-vote", "author-session", topicVoteForm(p, "Coffee")); code != 303 {
		t.Fatalf("late ballot: %d", code)
	}
	checkTopicVotes(t, s, p, 1, 1, 0)
	for _, token := range []string{"", "reader-session", "author-session"} {
		card := articlePollPage(t, s, token).Find(".topic-poll")
		if card.Length() != 1 || card.Find("form,a[href^='/login']").Length() != 0 || card.Find("progress[value='1']").Length() != 1 || card.Find("progress[value='0']").Length() != 1 {
			t.Fatalf("closed card must show final results for %q: %s", token, card.Text())
		}
	}
	if code, _, loc := s.page(t, "GET", "/read/"+p.ID+"/poll", "", nil); code != 302 || loc != articlePathOf(&p)+"#topic-poll-"+p.ID {
		t.Fatalf("closed poll URL: %d %s", code, loc)
	}
	obj := outboxReader(t, s.fediverseTestSite)(articleObjectIDOf(&p))
	result := decodePoll(encodePoll(obj))
	if obj.Type() != "Question" || obj.String("closed") == "" || obj["closed"] != obj["endTime"] || result == nil || !result.Closed || result.Voters == nil || *result.Voters != 1 || result.Options[0].Votes == nil || *result.Options[0].Votes != 1 {
		t.Fatalf("expired Question lost its closure or tally: %v", obj)
	}
	if code := save(articleForm(p, model.VisibilityPrivate, "Topic")); code != 200 {
		t.Fatal(code)
	}
	list("1", 0, 0, false)
	if code, _, _ := s.page(t, "GET", "/read/"+p.ID+"/poll", "author-session", nil); code != 404 {
		t.Fatalf("stable URL exposed private source: %d", code)
	}
}

func TestPostgresArticlePollLoginAndHistory(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/{slug}", article)
	s.pages.Get("/{slug}/{version}", article)
	if err := s.db.AutoMigrate(&model.ArticleHistory{}); err != nil {
		t.Fatal(err)
	}
	members := publishTopicPoll(t, s, save, topicPollForm("early-question"))
	visible := publishTopicPoll(t, s, save, topicPollForm("public-question"))
	s.post.Content = "```access:members\n" + pollReference(members) + "\n```\n\n" + pollReference(visible)
	if err := s.db.Model(&s.post).Update("content", s.post.Content).Error; err != nil {
		t.Fatal(err)
	}
	guest := articlePollPage(t, s, "")
	if guest.Find(".topic-poll").Length() != 1 {
		t.Fatalf("guest ballot count: %s", guest.Text())
	}
	login, err := url.Parse(guest.Find(".topic-poll-status a").AttrOr("href", ""))
	if err != nil {
		t.Fatal(err)
	}
	body := articlePollPage(t, s, "reader-session")
	cards := body.Find(".topic-poll")
	if cards.Length() != 2 || login.Query().Get("return_to") != articlePathOf(&s.post)+"#"+cards.Last().AttrOr("id", "") {
		t.Errorf("a members-only poll above another question broke its login target: %s", login)
	}
	feed := publicFeedItems([]model.Article{s.post})[0].Content
	if strings.Contains(feed, members.ID) || !strings.Contains(feed, publicBaseURL()+"/read/"+visible.ID+"/poll") || strings.Contains(feed, "Coffee") {
		t.Errorf("feed must contain only public links: %s", feed)
	}
	updated := articleForm(s.post, model.VisibilityPublic, "Food")
	updated.Set("new_version", "1")
	updated.Set("content", "New edition")
	if code := save(updated); code != 200 {
		t.Fatal(code)
	}
	if code, html, _ := s.page(t, "GET", articlePathOf(&s.post)+"/v1", "reader-session", nil); code != 200 || !strings.Contains(html, "/read/"+visible.ID+"/poll") || strings.Contains(html, "/api/topic-vote") || strings.Contains(html, "Coffee") {
		t.Errorf("historical body should keep the links without an active ballot: %d", code)
	}
}

func TestPostgresArticlePollPickerSearch(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/admin/api/polls", articlePollChoices)
	original := topicPollForm("alpine-lake")
	original.Set("content", "去 **北疆** 徒步吗？\n\n```access:private\nsecret-trail\n```")
	oldest := publishTopicPoll(t, s, save, original)
	var archive []model.Article
	now := time.Now().UTC()
	for i := range 105 {
		name := "trip-" + strconv.Itoa(i)
		poll := &model.Poll{Choices: []string{"Yes", "No"}, Counts: []int64{0, 0}}
		if i%2 == 0 {
			end := now.Add(-time.Hour)
			poll.EndsAt = &end
		}
		archive = append(archive, model.Article{
			Slug: name, Content: "旅行调查 " + strconv.Itoa(i), RawTags: "Topic", TemplateID: oldest.TemplateID,
			AuthorID: &s.author.ID, TopicPoll: poll, CreatedAt: now, Visibility: model.VisibilityPublic,
		})
	}
	if err := s.db.Create(&archive).Error; err != nil {
		t.Fatal(err)
	}
	type entry struct {
		ID, Question, Slug string
		Closed             bool
	}
	get := func(query, status string, page, count, total int) []entry {
		t.Helper()
		params := url.Values{"q": {query}, "status": {status}, "page": {strconv.Itoa(page)}}
		code, body, _ := s.page(t, "GET", "/admin/api/polls?"+params.Encode(), "author-session", nil)
		var data struct {
			Polls []entry
			Total int
			Pages int
		}
		if code != 200 || json.Unmarshal([]byte(body), &data) != nil || len(data.Polls) != count || data.Total != total || data.Pages != (total+9)/10 || strings.Contains(body, "secret-trail") {
			t.Fatalf("query=%q status=%q page=%d: %d %.360s", query, status, page, code, body)
		}
		return data.Polls
	}
	first := get("", "", 1, 10, 106)
	last := get("", "", 11, 6, 106)
	if last[5].ID != oldest.ID || first[0].ID == last[0].ID {
		t.Fatal("unexpected order across pages")
	}
	if got := get(" 去 北疆 ", "open", 1, 1, 1)[0]; got.ID != oldest.ID || got.Question != "去 北疆 徒步吗？" || got.Closed {
		t.Fatalf("wrong search result %+v", got)
	}
	if get("ALPINE", "", 1, 1, 1)[0].ID != oldest.ID {
		t.Fatal("slug search lost older poll")
	}
	get("secret-trail", "", 1, 0, 0)
	get("%", "", 1, 0, 0)
	get("_", "", 1, 0, 0)
	get("旅行调查", "open", 1, 10, 52)
	seen := map[string]bool{}
	for page := 1; page <= 6; page++ {
		for _, entry := range get("旅行调查", "closed", page, min(10, 53-(page-1)*10), 53) {
			if !entry.Closed || seen[entry.ID] {
				t.Fatalf("repeated or open poll %+v", entry)
			}
			seen[entry.ID] = true
		}
	}
	for _, params := range []string{"status=invalid", "q=" + strings.Repeat("a", 161), "q=%00"} {
		if code, _, _ := s.page(t, "GET", "/admin/api/polls?"+params, "author-session", nil); code != 400 {
			t.Errorf("invalid query %q: %d", params, code)
		}
	}
	oldest.Content = "新的路线？"
	if code := save(articleForm(oldest, model.VisibilityPublic, "Topic")); code != 200 {
		t.Fatal(code)
	}
	get("北疆", "", 1, 0, 0)
	get("新的路线", "", 1, 1, 1)
	if code := save(articleForm(oldest, model.VisibilityPrivate, "Topic")); code != 200 {
		t.Fatal(code)
	}
	get("新的路线", "", 1, 0, 0)
	get("alpine", "", 1, 0, 0)
}
