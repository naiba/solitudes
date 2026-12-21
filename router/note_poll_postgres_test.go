//go:build postgres_test

package router

import (
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func notePollForm(slug string) url.Values {
	v := articleForm(model.Article{Slug: slug, Content: "Choose a drink\n\n" + "```access:private\nforbidden\n```"}, model.VisibilityPublic, "Note")
	v.Set("object_type", "Question")
	v.Set("poll_choices", "Tea\nCoffee")
	v.Set("poll_unit", "hours")
	v.Set("poll_duration", "24")
	v.Set("poll_multiple", "1")
	return v
}

func publishNotePoll(t *testing.T, s *followingTestSite, save func(url.Values) int, v url.Values) model.Article {
	t.Helper()
	if code := save(v); code != 200 {
		t.Fatalf("publish poll: %d", code)
	}
	var a model.Article
	if err := s.db.Take(&a, "slug=?", v.Get("slug")).Error; err != nil {
		t.Fatal(err)
	}
	return a
}

func TestPostgresNotePollPublication(t *testing.T) {
	s, save := editorSite(t)
	p := publishNotePoll(t, s, save, notePollForm("drinks"))
	read := outboxReader(t, s.fediverseTestSite)
	obj := read(articleObjectIDOf(&p))
	if obj.Type() != "Question" || obj["oneOf"] != nil || obj["anyOf"] == nil || obj.String("endTime") == "" || obj["votersCount"] != float64(0) {
		t.Errorf("a public poll must be a multiple-choice Question: %v", obj)
	}
	if created := queuedPayloads(t, s.db, "Create", articleObjectIDOf(&p)); len(created) != 1 || activitypub.Object(created[0]).Embedded("object").Type() != "Question" {
		t.Errorf("poll deliveries: %v", created)
	}
	first := read(read(actorID(s.author.ID) + "/outbox").String("first"))
	if data, _ := json.Marshal(first); !strings.Contains(string(data), `"anyOf"`) || !strings.Contains(string(data), `"name":"Coffee"`) {
		t.Errorf("outbox missing poll: %s", data)
	}
	s.pages.Get("/{slug}", article)
	s.pages.Get("/notes/", notes)
	for _, path := range []string{"/drinks", "/notes/"} {
		for _, token := range []string{"", "reader-session"} {
			code, body, _ := s.page(t, "GET", path, token, nil)
			if code != 200 || !strings.Contains(body, "Coffee") || !strings.Contains(body, "Tea") || strings.Contains(body, "forbidden") || strings.Contains(body, `name="choice"`) != (token != "") || token == "" && !strings.Contains(body, `/login?return_to=`) {
				t.Errorf("poll missing, leaked or wrong access on %s %s: %d", path, token, code)
			}
		}
	}
}

func TestPostgresNotePollValidation(t *testing.T) {
	s, save := editorSite(t)
	for _, c := range []struct{ slug, key, value string }{
		{"one-option", "poll_choices", "Alone"},
		{"duplicate", "poll_choices", "Tea\n Tea "},
		{"empty-option", "poll_choices", "A\n\nB"},
		{"too-many", "poll_choices", numberedPollChoices(33)},
		{"long-option", "poll_choices", "A\n" + strings.Repeat("茶", 51)},
		{"long-emoji", "poll_choices", "A\n" + strings.Repeat("👩🏽‍💻", 51)},
		{"no-unit", "poll_unit", ""},
		{"no-duration", "poll_duration", ""},
		{"zero", "poll_duration", "0"},
		{"too-long", "poll_duration", "731"},
		{"not-question", "object_type", "Note"}, {"unknown", "object_type", "Survey"},
		{"private", "visibility", "private"},
		{"page", "template", "2"},
	} {
		v := notePollForm(c.slug)
		v.Set(c.key, c.value)
		if code := save(v); code != 400 {
			t.Errorf("%s: got %d, want 400", c.slug, code)
		}
	}
	var n int64
	if err := s.db.Model(&model.Article{}).Where("id<>?", s.post.ID).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("invalid polls published: %d %v", n, err)
	}
}

func noteVoteForm(p model.Article, choices ...string) url.Values {
	return url.Values{"id": {p.ID}, "generation": {strconv.Itoa(p.FederationGeneration)}, "choice": choices}
}

func checkNoteVotes(t *testing.T, s *followingTestSite, p model.Article, voters int64, counts ...int64) model.Article {
	t.Helper()
	var article model.Article
	if err := s.db.Take(&article, "id=?", p.ID).Error; err != nil {
		t.Fatal(err)
	}
	if article.NotePoll == nil || article.NotePoll.Voters != voters || !slices.Equal(article.NotePoll.Counts, counts) {
		t.Fatalf("expected %d voters %v, got %+v", voters, counts, article.NotePoll)
	}
	var n, total int64
	for _, c := range counts {
		total += c
	}
	if err := s.db.Model(&model.NoteVote{}).Where("article_id=?", p.ID).Count(&n).Error; err != nil || n != total {
		t.Fatalf("vote records: got %d, expected %d (%v)", n, total, err)
	}
	return article
}

// The normal test pool has one connection. Give both requests their own
// transaction on the same isolated schema and release them at the row lock.
func submitConcurrentNoteBallots(t *testing.T, s *followingTestSite, p model.Article) {
	t.Helper()
	db := concurrentRequestDB(t, s.db)
	var ready atomic.Int32
	release := make(chan struct{})
	if err := db.Callback().Query().Before("gorm:query").Register("test:concurrent-note-ballots", func(tx *gorm.DB) {
		if _, locking := tx.Statement.Clauses["FOR"]; !locking || tx.Statement.Table != "articles" {
			return
		}
		if ready.Add(1) == 2 {
			close(release)
		}
		select {
		case <-release:
		case <-time.After(5 * time.Second):
			t.Error("second ballot did not reach the article lock")
		}
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 2)
	for range 2 {
		go func() {
			code, _, loc := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, "Tea", "Coffee"))
			if loc != articlePathOf(&p)+"#note-poll-"+p.ID {
				t.Errorf("unexpected location %q", loc)
			}
			done <- code
		}()
	}
	for range 2 {
		if code := <-done; code != 303 {
			t.Errorf("member vote: %d", code)
		}
	}
	if ready.Load() != 2 {
		t.Fatalf("expected both transactions to lock the article, got %d", ready.Load())
	}
}

func TestPostgresNotePollMemberBallot(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/note-vote", requireAccount, voteOnNote)
	s.pages.Get("/{slug}", article)
	if err := s.db.Model(&s.reader).Updates(map[string]any{"role": model.RoleUser, "username": nil}).Error; err != nil {
		t.Fatal(err)
	}
	p := publishNotePoll(t, s, save, notePollForm("member-vote"))
	if code, _, loc := s.page(t, "POST", "/api/note-vote", "", noteVoteForm(p, "Tea")); code != 302 || loc != "/login" {
		t.Fatalf("anonymous ballot %d %q", code, loc)
	}
	for _, bad := range [][]string{nil, {"Coffee", "Coffee"},
		{"Tea", "unknown"},
		{"Tea", "Coffee", "Tea"}} {
		if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, bad...)); code != 400 {
			t.Errorf("invalid %q: %d", bad, code)
		}
	}
	for _, generation := range []string{"", "-1", "invalid", "9223372036854775808"} {
		form := noteVoteForm(p, "Tea")
		if generation == "" {
			form.Del("generation")
		} else {
			form.Set("generation", generation)
		}
		if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", form); code != 400 {
			t.Errorf("generation %q: %d", generation, code)
		}
	}
	// Losing verification after authentication must also invalidate a
	// submitted ballot, even though this request already has an account.
	changeBeforeLocking(t, s.db, "accounts", func(db *gorm.DB) {
		if err := db.Model(&s.reader).Update("email_verified_at", nil).Error; err != nil {
			t.Fatal(err)
		}
	})
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, "Tea")); code != 403 {
		t.Errorf("verification lost during submission: %d", code)
	}
	if code, _, loc := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, "Tea")); code != 302 || loc != "/login" {
		t.Errorf("unverified session: %d %q", code, loc)
	}
	if err := s.db.Model(&s.reader).Update("email_verified_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	checkNoteVotes(t, s, p, 0, 0, 0)
	if rows := queuedPayloads(t, s.db, "Update", articleObjectIDOf(&p)); len(rows) != 0 {
		t.Fatal("invalid ballots queued a tally")
	}
	submitConcurrentNoteBallots(t, s, p)
	voted := checkNoteVotes(t, s, p, 1, 1, 1)
	if rows := queuedPayloads(t, s.db, "Update", articleObjectIDOf(&p)); len(rows) != 1 || activitypub.Object(rows[0]).Embedded("object")["votersCount"] != float64(1) {
		t.Fatalf("concurrent ballots queued incorrect tally: %v", rows)
	}
	if !voted.UpdatedAt.Equal(p.UpdatedAt) || !voted.NotePoll.LastVote.After(p.UpdatedAt) {
		t.Fatal("voting must only advance the poll clock")
	}
	if code, body, _ := s.page(t, "GET", "/member-vote", "reader-session", nil); code != 200 || strings.Contains(body, `name="choice"`) || strings.Count(body, `<progress aria-label=`) != 2 {
		t.Errorf("no results after voting: %d", code)
	}
	if err := retag("Note", "other"); err != nil {
		t.Fatal(err)
	}
	var changed model.Article
	if err := s.db.First(&changed, "id=?", p.ID).Error; err != nil || changed.RawTags != "other" || changed.ObjectType != "Question" || changed.NotePoll == nil || changed.NotePoll.Voters != 1 {
		t.Fatalf("tag rename damaged the question: %+v %v", changed, err)
	}
	if code := save(articleForm(changed, model.VisibilityPublic, "")); code != 200 {
		t.Fatalf("remove last tag: %d", code)
	}
	replaced := notePollForm(p.Slug)
	replaced.Set("id", p.ID)
	replaced.Set("poll_choices", "A\nB")
	if code := save(replaced); code != 400 {
		t.Fatalf("replaced live options: %d", code)
	}
	p.Content = "Updated introduction"
	if code := save(articleForm(p, model.VisibilityPublic, "Note")); code != 200 {
		t.Fatalf("edit: %d", code)
	}
	edited := checkNoteVotes(t, s, p, 1, 1, 1)
	if !edited.NotePoll.EndsAt.Equal(*p.NotePoll.EndsAt) || !slices.Equal(edited.NotePoll.Choices, p.NotePoll.Choices) {
		t.Fatal("editing changed the poll")
	}
	if code := save(articleForm(p, model.VisibilityPrivate, "Note")); code != 200 {
		t.Fatalf("withdraw %d", code)
	}
	withdrawn := checkNoteVotes(t, s, p, 1, 1, 1)
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "author-session", noteVoteForm(withdrawn, "Tea")); code != 404 {
		t.Errorf("vote on private note: %d", code)
	}
	if len(queuedPayloads(t, s.db, "Update", articleObjectIDOf(&p))) != 0 || len(queuedPayloads(t, s.db, "Create", articleObjectIDOf(&p))) != 0 || len(queuedPayloads(t, s.db, "Delete", articleObjectIDOf(&p))) != 1 {
		t.Error("withdrawal must cancel ballot broadcasts")
	}
	if code := save(articleForm(p, model.VisibilityPublic, "Note")); code != 200 {
		t.Fatalf("republish %d", code)
	}
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "author-session", noteVoteForm(p, "Tea")); code != 404 {
		t.Errorf("stale generation: %d", code)
	}
	checkNoteVotes(t, s, p, 1, 1, 1)
	if err := s.db.Delete(&p).Error; err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := s.db.Model(&model.NoteVote{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("orphan ballots %d %v", n, err)
	}
}

func TestPostgresNotePollTallyRollback(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/note-vote", requireAccount, voteOnNote)
	p := publishNotePoll(t, s, save, notePollForm("tally-rollback"))
	id := articleObjectIDOf(&p)
	// The votes and the new totals have already been written when queueing
	// fails. Neither may commit, and the reader must be free to retry.
	if err := s.db.Exec("ALTER TABLE fediverse_deliveries ADD CONSTRAINT reject_tally CHECK (activity <> 'Update Question')").Error; err != nil {
		t.Fatal(err)
	}
	form := noteVoteForm(p, "Tea", "Coffee")
	if code, body, _ := s.page(t, "POST", "/api/note-vote", "reader-session", form); code != 500 || strings.Contains(body, "reject_tally") {
		t.Fatalf("failed delivery returned %d: %.100s", code, body)
	}
	unchanged := checkNoteVotes(t, s, p, 0, 0, 0)
	if !unchanged.NotePoll.LastVote.IsZero() || len(queuedPayloads(t, s.db, "Create", id)) != 1 || len(queuedPayloads(t, s.db, "Update", id)) != 0 {
		t.Fatal("failed delivery changed poll revision or queue")
	}
	if err := s.db.Exec("ALTER TABLE fediverse_deliveries DROP CONSTRAINT reject_tally").Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", form); code != 303 {
		t.Fatalf("retry: %d", code)
	}
	checkNoteVotes(t, s, p, 1, 1, 1)
	if updates := queuedPayloads(t, s.db, "Update", id); len(updates) != 1 || activitypub.Object(updates[0]).Embedded("object")["votersCount"] != float64(1) {
		t.Fatalf("wrong tally after retry: %v", updates)
	}
}

func TestPostgresNotePollFederatedBallots(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/note-vote", requireAccount, voteOnNote)
	p := publishNotePoll(t, s, save, notePollForm("mixed-vote"))
	f := newFollowableServer(t)
	vote := func(id, name string) map[string]any {
		v := f.note("bob", id, "", false)
		v["to"], v["name"], v["inReplyTo"] = []string{actorID(s.author.ID)}, name, articleObjectIDOf(&p)
		return map[string]any{"type": "Create", "id": v["id"].(string) + "/vote", "actor": f.actor("bob"), "object": v}
	}
	send := func(a map[string]any) { sendToAuthorInbox(t, s, f, "bob", a) }
	s.inbox(t, f, "bob", vote("wrong", "Tea"))
	send(vote("not-listed", "Water"))
	withdrawn := vote("withdrawn", "Tea")
	if err := revokeRemoteCreate(s.db, f.actor("bob"), activitypub.ID(withdrawn["object"])); err != nil {
		t.Fatal(err)
	}
	send(withdrawn)
	public := vote("public", "Tea")
	public["to"] = []string{activitypub.PublicAudience}
	send(public)
	checkNoteVotes(t, s, p, 0, 0, 0)
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, "Tea")); code != 303 {
		t.Fatalf("member vote: %d", code)
	}
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, "Coffee")); code != 303 {
		t.Fatalf("duplicate: %d", code)
	}
	checkNoteVotes(t, s, p, 1, 1, 0)
	var queued model.FediverseDelivery
	if err := s.db.Take(&queued, "object_id=? AND activity='Update Question'", articleObjectIDOf(&p)).Error; err != nil {
		t.Fatal(err)
	}
	retry := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	if err := s.db.Model(&queued).Updates(map[string]any{"attempts": 3, "next_attempt_at": retry}).Error; err != nil {
		t.Fatal(err)
	}
	stale := queued.UpdatedAt
	send(vote("first", "Tea"))
	send(vote("first", "Coffee"))
	checkNoteVotes(t, s, p, 2, 2, 0)
	send(vote("second", "Coffee"))
	send(vote("again", "Tea"))
	checkNoteVotes(t, s, p, 2, 2, 1)
	if result := s.db.Where("updated_at=?", stale).Delete(&queued); result.Error != nil || result.RowsAffected != 0 {
		t.Fatalf("old in-flight response deleted new tally: %v", result.Error)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows, "object_id=? AND activity='Update Question'", articleObjectIDOf(&p)).Error; err != nil || len(rows) != 1 || rows[0].Attempts != 3 || !rows[0].NextAttemptAt.Equal(retry) {
		t.Fatalf("lost backoff or repeated updates: %+v %v", rows, err)
	}
	body := rows[0].Payload
	if !strings.Contains(body, `"votersCount":2`) || !strings.Contains(body, `"totalItems":2`) || !strings.Contains(body, `"totalItems":1`) || strings.Contains(body, "forbidden") || strings.Contains(body, f.actor("bob")) || strings.Contains(body, s.reader.ID) {
		t.Fatalf("wrong or private tally: %s", body)
	}
	var n int64
	if err := s.db.Model(&model.RemotePost{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("ballot stored as message: %d %v", n, err)
	}
}

func TestPostgresNotePollSingleAndClosed(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/note-vote", requireAccount, voteOnNote)
	s.pages.Get("/{slug}", article)
	v := notePollForm("single")
	v.Del("poll_multiple")
	v.Set("poll_duration", "720")
	if err := s.db.Model(&s.author).Update("username", nil).Error; err != nil {
		t.Fatal(err)
	}
	s.author.Username = nil
	p := publishNotePoll(t, s, save, v)
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, "Tea", "Coffee")); code != 400 {
		t.Errorf("multiple choices on single poll: %d", code)
	}
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, "Coffee")); code != 303 {
		t.Errorf("non-federated ballot %d", code)
	}
	checkNoteVotes(t, s, p, 1, 0, 1)
	if len(queuedPayloads(t, s.db, "Update", articleObjectIDOf(&p))) != 0 {
		t.Fatal("non-federated poll sent")
	}
	if err := s.db.Exec("UPDATE articles SET note_poll=jsonb_set(note_poll,'{EndsAt}',to_jsonb(now()-interval '1 second')) WHERE id=?", p.ID).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "author-session", noteVoteForm(p, "Tea")); code != 303 {
		t.Errorf("vote after closing: %d", code)
	}
	checkNoteVotes(t, s, p, 1, 0, 1)
	if code, body, _ := s.page(t, "GET", "/single", "", nil); code != 200 || strings.Contains(body, `name="choice"`) || strings.Count(body, "<progress ") != 2 {
		t.Errorf("anonymous closed results: %d", code)
	}
}

func numberedPollChoices(n int) string {
	options := make([]string, n)
	for i := range options {
		options[i] = "选项 " + strconv.Itoa(i+1)
	}
	return strings.Join(options, "\n")
}

func TestPostgresNotePollChoiceLimit(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/note-vote", requireAccount, voteOnNote)
	v := notePollForm("many-options")
	v.Set("poll_choices", numberedPollChoices(32))
	p := publishNotePoll(t, s, save, v)
	read := outboxReader(t, s.fediverseTestSite)
	check := func(count int64) {
		t.Helper()
		poll := decodePoll(encodePoll(read(articleObjectIDOf(&p))))
		if poll == nil || !poll.Multiple || len(poll.Options) != 32 || poll.EndsAt == nil {
			t.Fatalf("incomplete Question: %+v", poll)
		}
		for i, option := range poll.Options {
			if option.Name != "选项 "+strconv.Itoa(i+1) || option.Votes == nil || *option.Votes != count {
				t.Fatalf("option %d: %+v, expected %d votes", i+1, option, count)
			}
		}
	}
	check(0)
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, p.NotePoll.Choices...)); code != 303 {
		t.Fatalf("vote for every option: %d", code)
	}
	counts := make([]int64, 32)
	for i := range counts {
		counts[i] = 1
	}
	checkNoteVotes(t, s, p, 1, counts...)
	check(1)
}

func TestPostgresOpenEndedNotePoll(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/{slug}", article)
	s.pages.Get("/account/publish", publish)
	s.pages.Post("/api/note-vote", requireAccount, voteOnNote)
	v := notePollForm("ongoing")
	v.Del("poll_duration")
	v.Set("poll_unit", "unlimited")
	p := publishNotePoll(t, s, save, v)
	if p.NotePoll == nil || p.NotePoll.EndsAt != nil || !p.NotePoll.Open() {
		t.Fatalf("open-ended poll: %+v", p.NotePoll)
	}
	read := outboxReader(t, s.fediverseTestSite)
	obj := read(articleObjectIDOf(&p))
	if obj.Type() != "Question" || obj["anyOf"] == nil || obj["endTime"] != nil || obj["closed"] != nil {
		t.Fatalf("wanted a Question with no end: %v", obj)
	}
	if code, body, _ := s.page(t, "GET", "/account/publish?id="+p.ID, "author-session", nil); code != 200 || !strings.Contains(body, `id="closeNotePoll"`) || strings.Contains(body, `id="pollReferences"`) {
		t.Fatalf("open poll controls missing: %d", code)
	}
	s.post.Content = pollReference(p)
	if code := save(articleForm(s.post, model.VisibilityPublic, "Drinks")); code != 200 {
		t.Fatal(code)
	}
	card := articlePollPage(t, s, "reader-session").Find(".note-poll")
	if card.Find("time").Length() != 0 || card.Find("input[name=choice]").Length() != 2 {
		t.Fatalf("open-ended poll missing from article: %s", card.Text())
	}
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "reader-session", noteVoteForm(p, "Coffee")); code != 303 {
		t.Fatalf("vote: %d", code)
	}
	edit := articleForm(p, model.VisibilityPublic, "Note")
	if code := save(edit); code != 200 || !checkNoteVotes(t, s, p, 1, 0, 1).NotePoll.Open() {
		t.Fatalf("body edit closed the poll: %d", code)
	}
	edit.Set("close_poll", "1")
	if code := save(edit); code != 200 {
		t.Fatalf("close: %d", code)
	}
	obj = read(articleObjectIDOf(&p))
	updates := queuedPayloads(t, s.db, "Update", articleObjectIDOf(&p))
	if obj.String("closed") == "" || obj["closed"] != obj["endTime"] || len(updates) == 0 || activitypub.Object(updates[len(updates)-1]).Embedded("object")["closed"] != obj["closed"] {
		t.Fatalf("missing final update: %v", obj)
	}
	if code, _, _ := s.page(t, "POST", "/api/note-vote", "author-session", noteVoteForm(p, "Tea")); code != 303 {
		t.Fatalf("late ballot: %d", code)
	}
	if checkNoteVotes(t, s, p, 1, 0, 1).NotePoll.Open() || articlePollPage(t, s, "").Find(".note-poll progress").Length() != 2 {
		t.Fatal("closed poll must expose the final tally and reject new votes")
	}
	if code := save(edit); code != 400 {
		t.Fatalf("must not overwrite a recorded deadline: %d", code)
	}
}

func TestPostgresNotePollBallotDuringClose(t *testing.T) {
	s, save := editorSite(t)
	v := notePollForm("last-ballot")
	v.Del("poll_duration")
	v.Set("poll_unit", "unlimited")
	p := publishNotePoll(t, s, save, v)
	edit := articleForm(p, model.VisibilityPublic, "Note")
	edit.Set("close_poll", "1")
	// A ballot commits after preparing the final Update but before the
	// editor locks the article. Voting does not change the body revision.
	changeBeforeLocking(t, s.db, "articles", func(db *gorm.DB) {
		if err := db.Transaction(func(tx *gorm.DB) error {
			vote := model.NoteVote{ArticleID: p.ID, Voter: "local:" + s.reader.ID, Choice: 0}
			if err := tx.Create(&vote).Error; err != nil {
				return err
			}
			p.NotePoll.LastVote = time.Now().UTC()
			p.NotePoll.Voters, p.NotePoll.Counts[0] = 1, 1
			return tx.Model(&p).Select("NotePoll").UpdateColumns(&p).Error
		}); err != nil {
			t.Fatal(err)
		}
	})
	if code := save(edit); code != 409 {
		t.Fatalf("stale close: %d", code)
	}
	if !checkNoteVotes(t, s, p, 1, 1, 0).NotePoll.Open() || len(queuedPayloads(t, s.db, "Update", articleObjectIDOf(&p))) != 0 {
		t.Fatal("conflicting close changed the poll or sent a stale tally")
	}
	if code := save(edit); code != 200 {
		t.Fatalf("retry closing: %d", code)
	}
	updates := queuedPayloads(t, s.db, "Update", articleObjectIDOf(&p))
	if len(updates) != 1 || checkNoteVotes(t, s, p, 1, 1, 0).NotePoll.Open() {
		t.Fatal("retry must close the poll and send one final tally")
	}
	final := decodePoll(encodePoll(activitypub.Object(updates[0]).Embedded("object")))
	if final == nil || !final.Closed || final.Voters == nil || *final.Voters != 1 || final.Options[0].Votes == nil || *final.Options[0].Votes != 1 {
		t.Fatalf("final Update lost the last ballot: %v", updates)
	}
}

func TestPostgresNotePollDurationAndGraphemes(t *testing.T) {
	s, save := editorSite(t)
	for _, tc := range []struct {
		unit, length, slug string
		want               time.Duration
	}{
		{"minutes", "5", "shortest", 5 * time.Minute},
		{"hours", "24", "default-day", 24 * time.Hour},
		{"days", "30", "thirty-days", 30 * 24 * time.Hour},
		{"month", "", "longest", 2629746 * time.Second},
	} {
		v := notePollForm(tc.slug)
		v.Set("poll_unit", tc.unit)
		v.Set("poll_duration", tc.length)
		choice := strings.Repeat("👩🏽‍💻", 50)
		v.Set("poll_choices", choice+"\n"+strings.Repeat("e\u0301", 50))
		p := publishNotePoll(t, s, save, v)
		obj := shortPostObject(&p, p.ContentFor(nil, nil))
		if obj["published"] != p.CreatedAt.UTC().Format(time.RFC3339Nano) || obj["endTime"] != p.CreatedAt.Add(tc.want).UTC().Format(time.RFC3339Nano) {
			t.Errorf("%s: federated timestamps differ from saved limits: %v to %v", tc.slug, obj["published"], obj["endTime"])
		}
		if p.NotePoll == nil || p.NotePoll.EndsAt == nil || !p.NotePoll.EndsAt.Equal(p.CreatedAt.Add(tc.want)) || p.NotePoll.Choices[0] != choice {
			t.Fatalf("%s: unexpected deadline or altered graphemes: %v", tc.slug, p.NotePoll)
		}
	}
}

// An administrator may retry a failed Create after an Update has already
// arrived. Retrying either must expose the latest tally, never the voters.
func TestPostgresNotePollFailedDelivery(t *testing.T) {
	s, save := editorSite(t)
	p := publishNotePoll(t, s, save, notePollForm("retry-tally"))
	id := articleObjectIDOf(&p)
	cast := func(accountID, name string) {
		t.Helper()
		if _, err := (noteBallot{id: p.ID, generation: p.FederationGeneration, choices: []string{name}, accountID: accountID}).submit(); err != nil {
			t.Fatal(err)
		}
	}
	cast(s.author.ID, "Tea")
	if q := s.db.Model(&model.FediverseDelivery{}).Where("object_id=?", id).Updates(map[string]any{"attempts": 7, "failed": true, "last_status": 502}); q.Error != nil || q.RowsAffected != 2 {
		t.Fatalf("mark failed: %d %v", q.RowsAffected, q.Error)
	}
	cast(s.reader.ID, "Coffee")
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows, "object_id=?", id).Error; err != nil || len(rows) != 2 {
		t.Fatalf("failed queue changed: %d %v", len(rows), err)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		var a activitypub.Object
		if err := json.Unmarshal([]byte(row.Payload), &a); err != nil {
			t.Fatal(err)
		}
		obj := a.Embedded("object")
		if !row.Failed || row.Attempts != 7 || row.LastStatus != 502 || obj.String("id") != id || obj["votersCount"] != float64(2) || strings.Contains(row.Payload, s.reader.ID) {
			t.Errorf("%s lost failure state or current tally: failed=%t attempts=%d voters=%v", row.Activity, row.Failed, row.Attempts, obj["votersCount"])
		}
		seen[a.Type()] = true
	}
	if !seen["Create"] || !seen["Update"] {
		t.Fatalf("delivery kinds %v", seen)
	}
}
