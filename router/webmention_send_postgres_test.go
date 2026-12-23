//go:build postgres_test

package router

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// webmentionReceiver is another site with an endpoint; it records which
// targets were notified.
type webmentionReceiver struct {
	server *httptest.Server
	mu     sync.Mutex
	pings  []string
}

func newWebmentionReceiver(t *testing.T) *webmentionReceiver {
	receiver := &webmentionReceiver{}
	receiver.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/endpoint" {
			r.ParseForm()
			receiver.mu.Lock()
			receiver.pings = append(receiver.pings, r.PostForm.Get("source")+" -> "+r.PostForm.Get("target"))
			receiver.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><head><link rel=\"webmention\" href=\"/endpoint\"></head><body>post</body></html>"))
	}))
	t.Cleanup(receiver.server.Close)
	return receiver
}

func (r *webmentionReceiver) drain() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	pings := r.pings
	r.pings = nil
	return pings
}

func (r *webmentionReceiver) expect(t *testing.T, want ...string) {
	t.Helper()
	got := r.drain()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("received %v, want %v", got, want)
	}
}

func TestPostgresWebmentionFirstCitationSurvivesLaterEditions(t *testing.T) {
	site, publish := editorSite(t)
	other := newWebmentionReceiver(t)
	first, second, third := other.server.URL+"/first", other.server.URL+"/second", other.server.URL+"/third"
	const original = "https://example.test/hello-fediverse/v1 -> "
	const next = "https://example.test/renamed/v2 -> "
	article := site.post
	save := func(version uint, links ...string) {
		t.Helper()
		article.Content = "Body."
		for _, link := range links {
			article.Content += " [link](" + link + ")"
		}
		form := articleForm(article, model.VisibilityPublic, "")
		if article.Version != version {
			form.Set("new_version", "1")
		}
		if code := publish(form); code != http.StatusOK {
			t.Fatalf("publish v%d: %d", version, code)
		}
		if err := site.db.Take(&article, "id=?", article.ID).Error; err != nil || article.Version != version {
			t.Fatalf("stored version %d, want %d: %v", article.Version, version, err)
		}
		sendDueWebmentions(newFediverseClient())
	}
	save(1, first, second)
	other.expect(t, original+first, original+second)
	save(1, second, first+"#other")
	other.expect(t)
	article.Slug = "renamed"
	save(2, first, third)
	other.expect(t, next+third)
	save(3, first, second, third)
	other.expect(t)
	verifyReader(t, site)
	if code, id := postComment(t, site, "Comment on the latest edition"); code != http.StatusOK || id == "" {
		t.Fatalf("comment on v3: %d %q", code, id)
	}
	var pending int64
	if err := site.db.Model(&model.OutgoingWebmention{}).Where("article_id=? AND status=?", article.ID, model.OutgoingWebmentionPending).Count(&pending).Error; err != nil || pending != 0 {
		t.Fatalf("comment refreshed archived citations: %d pending, %v", pending, err)
	}
	save(3, first)
	other.expect(t)
	var links []model.SentWebmention
	if err := site.db.Order("target").Find(&links).Error; err != nil || len(links) != 3 ||
		links[0].Target != first || links[0].ArticleVersion != 1 || links[1].Target != second || links[1].ArticleVersion != 1 ||
		links[2].Target != third || links[2].ArticleVersion != 2 {
		t.Fatalf("first citations: %+v %v", links, err)
	}
	var history []model.ArticleHistory
	if err := site.db.Order("version").Find(&history).Error; err != nil || len(history) != 2 ||
		!strings.Contains(history[0].Content, second) || strings.Contains(history[1].Content, second) {
		t.Fatalf("archived citations: %+v %v", history, err)
	}
	if code := publish(articleForm(article, model.VisibilityPrivate, "")); code != http.StatusOK {
		t.Fatalf("withdraw: %d", code)
	}
	sendDueWebmentions(newFediverseClient())
	other.expect(t, original+first, original+second, next+third)
	if err := sendArticleWebmentions(&article, true); err != nil {
		t.Fatal(err)
	}
	sendDueWebmentions(newFediverseClient())
	other.expect(t)
}

func TestPostgresSendingWebmentionsTellsAddedRemovedAndWithdrawnLinks(t *testing.T) {
	site := newFediverseTestSite(t)
	other := newWebmentionReceiver(t)
	first, second := other.server.URL+"/first", other.server.URL+"/second"
	article := site.post
	article.Content = "Read [this](" + first + "#part) and [that](" + second + "). Also [mine](https://example.test/other)."
	if err := sendArticleWebmentions(&article, false); err != nil {
		t.Fatal(err)
	}
	sendDueWebmentions(newFediverseClient())
	source := "https://example.test/hello-fediverse/v1"
	other.expect(t, source+" -> "+first, source+" -> "+second)
	var remembered int64
	if err := site.db.Model(&model.SentWebmention{}).Where("article_id = ?", article.ID).Count(&remembered).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if remembered != 2 {
		t.Fatalf("remembered %d targets", remembered)
	}

	// Only the removed link needs to be rechecked.
	article.Content = "Read [this](" + first + ")."
	if err := sendArticleWebmentions(&article, false); err != nil {
		t.Fatal(err)
	}
	sendDueWebmentions(newFediverseClient())
	other.expect(t, source+" -> "+second)
	var remaining []model.SentWebmention
	if err := site.db.Find(&remaining, "article_id=?", article.ID).Error; err != nil || len(remaining) != 1 || remaining[0].Target != first {
		t.Fatalf("after edit: %v %v", remaining, err)
	}

	// A restricted article mentions nobody: the remaining site is told once more.
	article.Visibility = model.VisibilityMembers
	if err := sendArticleWebmentions(&article, true); err != nil {
		t.Fatal(err)
	}
	sendDueWebmentions(newFediverseClient())
	if pings := other.drain(); len(pings) != 1 || pings[0] != source+" -> "+first {
		t.Fatalf("withdrawal notified %v", pings)
	}
	if err := site.db.Model(&model.SentWebmention{}).Where("article_id = ?", article.ID).Count(&remembered).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if remembered != 0 {
		t.Fatalf("a withdrawn article still remembers %d targets", remembered)
	}
	// Every send is kept for the administrator with its result.
	var rows []model.OutgoingWebmention
	if err := site.db.Order("target").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("outgoing log has %d rows, want 2", len(rows))
	}
	for _, row := range rows {
		if !row.Withdrawn || row.Status != model.OutgoingWebmentionSent || row.Endpoint != other.server.URL+"/endpoint" || row.SentAt == nil || row.Error != "" {
			t.Errorf("outgoing row %+v, want sent through the endpoint", row)
		}
	}
	// Queuing a target again starts a fresh send instead of piling up rows.
	if rows[0].Attempts != 1 || rows[1].Attempts != 1 {
		t.Errorf("attempts = %d and %d, want 1 each after a fresh queue", rows[0].Attempts, rows[1].Attempts)
	}
}

// Sends used to run in a goroutine and vanished with a log line. They are now
// queued: a target without an endpoint is recorded as such, a refusal fails at
// once, a server error is retried later, and nothing goes out while
// Webmention is switched off.
func TestPostgresOutgoingWebmentionRecordsEachOutcome(t *testing.T) {
	site := newFediverseTestSite(t)
	var status int
	var mu sync.Mutex
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/endpoint":
			mu.Lock()
			defer mu.Unlock()
			w.WriteHeader(status)
		case "/plain":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html><body>no endpoint</body></html>"))
		default:
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<html><head><link rel="webmention" href="/endpoint"></head><body>post</body></html>`))
		}
	}))
	t.Cleanup(other.Close)
	setStatus := func(code int) { mu.Lock(); status = code; mu.Unlock() }
	find := func(target string) model.OutgoingWebmention {
		var row model.OutgoingWebmention
		if err := site.db.Take(&row, "target = ?", target).Error; err != nil {
			t.Fatalf("no outgoing row for %s: %v", target, err)
		}
		return row
	}
	article := site.post
	plain, post := other.URL+"/plain", other.URL+"/post"
	article.Content = "See [plain](" + plain + ") and [post](" + post + ")."

	// Switched off: nothing is queued or sent.
	solitudes.System.Config().Federation.WebmentionDisabled = true
	sendArticleWebmentions(&article, false)
	var count int64
	if err := site.db.Model(&model.OutgoingWebmention{}).Count(&count).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if count != 0 {
		t.Fatalf("queued %d sends while Webmention is off", count)
	}
	solitudes.System.Config().Federation.WebmentionDisabled = false

	setStatus(http.StatusServiceUnavailable)
	sendArticleWebmentions(&article, false)
	sendDueWebmentions(newFediverseClient())
	if row := find(plain); row.Status != model.OutgoingWebmentionNoEndpoint || row.Attempts != 1 {
		t.Errorf("target without endpoint: %+v", row)
	}
	retry := find(post)
	if retry.Status != model.OutgoingWebmentionPending || retry.Attempts != 1 || !strings.Contains(retry.Error, "503") || !retry.NextAttemptAt.After(time.Now()) {
		t.Fatalf("server error must be retried later: %+v", retry)
	}

	// Dropping and restoring a link in later editions must not replace a
	// pending first citation, reset its backoff or restart endpoint discovery.
	for _, body := range []string{"removed", article.Content} {
		article.Version++
		article.Content = body
		if err := sendArticleWebmentions(&article, false); err != nil {
			t.Fatal(err)
		}
	}
	if row := find(post); row.ID != retry.ID || row.Source != retry.Source || row.Attempts != retry.Attempts ||
		!row.NextAttemptAt.Equal(retry.NextAttemptAt) || !row.UpdatedAt.Equal(retry.UpdatedAt) || row.Withdrawn {
		t.Fatalf("pending delivery changed: %+v", row)
	}
	if row := find(plain); row.Status != model.OutgoingWebmentionNoEndpoint || row.Attempts != 1 {
		t.Fatalf("repeated discovery: %+v", row)
	}
	var countAfterEdits int64
	if err := site.db.Model(&model.OutgoingWebmention{}).Count(&countAfterEdits).Error; err != nil || countAfterEdits != 2 {
		t.Fatalf("unexpected deliveries: %d %v", countAfterEdits, err)
	}

	// Due again, the endpoint now refuses: that is final.
	if err := site.db.Model(&retry).Update("next_attempt_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	setStatus(http.StatusBadRequest)
	sendDueWebmentions(newFediverseClient())
	if row := find(post); row.Status != model.OutgoingWebmentionFailed || row.Attempts != 2 || !strings.Contains(row.Error, "400") || row.SentAt != nil {
		t.Errorf("refusal must fail at once: %+v", row)
	}
}

// What an article linked to is replaced in one step: deleted first and
// written again link by link, a failed write lost what it had linked to,
// and a link removed later was never told.
func TestPostgresTheLinksAnArticleSentToAreReplacedWhole(t *testing.T) {
	site := newFediverseTestSite(t)
	other := newWebmentionReceiver(t)
	first, second := other.server.URL+"/first", other.server.URL+"/second"
	if err := site.db.Create(&model.SentWebmention{ArticleID: site.post.ID, Target: first}).Error; err != nil {
		t.Fatal(err)
	}
	injected := errors.New("simulated lock timeout")
	hit := false
	name := "test:fail-creates-sent-webmentions"
	if err := site.db.Callback().Create().Before("gorm:create").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "sent_webmentions" {
			hit = true
			tx.AddError(injected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { site.db.Callback().Create().Remove(name) })
	article := site.post
	article.Content = "Now [that](" + second + ")."
	if err := sendArticleWebmentions(&article, false); !hit || !errors.Is(err, injected) {
		t.Fatalf("injection %v: %v", hit, err)
	}
	var remembered []model.SentWebmention
	if err := site.db.Where("article_id = ?", article.ID).Find(&remembered).Error; err != nil {
		t.Fatal(err)
	}
	if len(remembered) != 1 || remembered[0].Target != first {
		t.Fatalf("after a failed write the article remembers %+v", remembered)
	}
}

// Notifications to one endpoint go one at a time, whichever sites they
// are for: grouped by the target's site only, the sites sharing an
// endpoint (a service receiving for many blogs) were notified at once,
// each in its own group.
func TestPostgresOneEndpointIsNotifiedOneAtATime(t *testing.T) {
	site := newFediverseTestSite(t)
	var mu sync.Mutex
	inFlight, mostAtOnce, received := 0, 0, 0
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		received++
		mostAtOnce = max(mostAtOnce, inFlight)
		mu.Unlock()
		// Long enough for a second notification sent at once to arrive.
		// (Only "at most one at once" is asserted: a slow machine cannot
		// make it fail.)
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(endpoint.Close)
	var targets []string
	for i := 0; i < 2; i++ {
		address := []string{"https://bridge.example", "https://BRIDGE.example.:443"}[i]
		blog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Link", "<"+address+"/webmention>; rel=\"webmention\"")
			w.Write([]byte("post"))
		}))
		t.Cleanup(blog.Close)
		targets = append(targets, blog.URL+"/post")
	}
	article := site.post
	article.Content = "See [one](" + targets[0] + ") and [two](" + targets[1] + ")."
	if err := sendArticleWebmentions(&article, false); err != nil {
		t.Fatal(err)
	}
	client := newFediverseClient()
	transport := transportOf(client)
	client.Transport = requestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			u, err := req.URL.Parse(endpoint.URL + "/webmention")
			if err != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.URL = u
		}
		return transport.RoundTrip(req)
	})
	sendDueWebmentions(client)
	mu.Lock()
	defer mu.Unlock()
	if received != 2 || mostAtOnce != 1 {
		t.Fatalf("the shared endpoint received %d notifications, at most %d at once", received, mostAtOnce)
	}
}

func TestPostgresRedirectedEndpointsTakeTurns(t *testing.T) {
	site := newFediverseTestSite(t)
	var mu sync.Mutex
	inFlight, mostAtOnce, received := 0, 0, 0
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		received++
		mostAtOnce = max(mostAtOnce, inFlight)
		mu.Unlock()
		// Long enough for a second notification sent at once to arrive.
		// (Only "at most one at once" is asserted: a slow machine cannot
		// make it fail.)
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(endpoint.Close)
	var targets []string
	for i := 0; i < 2; i++ {
		blog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				http.Redirect(w, r, endpoint.URL+"/webmention", 307)
				return
			}
			w.Header().Set("Link", "</notify>; rel=\"webmention\"")
			w.Write([]byte("post"))
		}))
		t.Cleanup(blog.Close)
		targets = append(targets, blog.URL+"/post")
	}
	article := site.post
	article.Content = "See [one](" + targets[0] + ") and [two](" + targets[1] + ")."
	sendArticleWebmentions(&article, false)
	sendDueWebmentions(newFediverseClient())
	mu.Lock()
	defer mu.Unlock()
	if received != 2 || mostAtOnce != 1 {
		t.Fatalf("the shared endpoint received %d notifications, at most %d at once", received, mostAtOnce)
	}
}

// A notification waiting for its turn at a shared endpoint keeps its
// whole time for the request. The time was counted from the start: the
// last in line was out of time when its turn came, and its failure was
// counted against the endpoint, which never saw it.
func TestPostgresWaitingForASharedEndpointCostsNoAttempt(t *testing.T) {
	site := newFediverseTestSite(t)
	previous := outgoingWebmentionTimeout
	outgoingWebmentionTimeout = 700 * time.Millisecond
	t.Cleanup(func() { outgoingWebmentionTimeout = previous })
	var mu sync.Mutex
	received := 0
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		received++
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(endpoint.Close)
	var targets []string
	for i := 0; i < 4; i++ {
		blog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Link", "<"+endpoint.URL+"/webmention>; rel=\"webmention\"")
			w.Write([]byte("post"))
		}))
		t.Cleanup(blog.Close)
		targets = append(targets, "[a]("+blog.URL+"/post)")
	}
	article := site.post
	article.Content = "See " + strings.Join(targets, " and ") + "."
	sendArticleWebmentions(&article, false)
	// Four at once, 300ms each: the last waits 900ms, more than its time.
	sendDueWebmentions(newFediverseClient())
	var rows []model.OutgoingWebmention
	site.db.Find(&rows)
	if len(rows) != 4 {
		t.Fatalf("%d notifications queued, want 4", len(rows))
	}
	mu.Lock()
	defer mu.Unlock()
	for _, row := range rows {
		if row.Status != model.OutgoingWebmentionSent || row.Attempts != 1 {
			t.Fatalf("a notification that waited its turn: %s, %d attempts, %q (endpoint received %d)", row.Status, row.Attempts, row.Error, received)
		}
	}
}

// A notification whose turn does not come in time waits for a later
// pass: the endpoint was busy with this site's own notifications, which
// says nothing of it, so no attempt is counted.
func TestPostgresATurnThatDoesNotComeOnlyPutsTheNotificationOff(t *testing.T) {
	site := newFediverseTestSite(t)
	previous := endpointTurnWait
	endpointTurnWait = 100 * time.Millisecond
	t.Cleanup(func() { endpointTurnWait = previous })
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(endpoint.Close)
	var targets []string
	for i := 0; i < 2; i++ {
		blog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Link", "<"+endpoint.URL+"/webmention>; rel=\"webmention\"")
			w.Write([]byte("post"))
		}))
		t.Cleanup(blog.Close)
		targets = append(targets, "[a]("+blog.URL+"/post)")
	}
	article := site.post
	article.Content = "See " + strings.Join(targets, " and ") + "."
	sendArticleWebmentions(&article, false)
	sendDueWebmentions(newFediverseClient())
	var rows []model.OutgoingWebmention
	site.db.Order("status").Find(&rows)
	statuses := map[string]int{}
	for _, row := range rows {
		statuses[row.Status]++
		if row.Status == model.OutgoingWebmentionPending &&
			(row.Attempts != 0 || row.LocalFailureSince == nil || !strings.Contains(row.Error, "waited too long") || !row.NextAttemptAt.After(time.Now())) {
			t.Fatalf("the notification put off: %+v", row)
		}
	}
	if statuses[model.OutgoingWebmentionSent] != 1 || statuses[model.OutgoingWebmentionPending] != 1 {
		t.Fatalf("statuses %v, want one sent and one put off", statuses)
	}
}
