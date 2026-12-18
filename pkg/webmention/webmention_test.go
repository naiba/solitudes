package webmention

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const target = "https://blog.example/post"

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestInspectReadsResponseTypes(t *testing.T) {
	for _, tc := range []struct {
		name, property, want string
	}{
		{"reply", "u-in-reply-to", TypeReply},
		{"like", "u-like-of", TypeLike},
		{"repost", "u-repost-of", TypeRepost},
		{"bookmark", "u-bookmark-of", TypeBookmark},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := `<div class="h-entry">
				<a class="p-author h-card" href="https://alice.example/"><img class="u-photo" src="/me.jpg" alt="">Alice</a>
				<a class="` + tc.property + `" href="` + target + `">post</a>
				<div class="e-content">Great   post,
				thanks!</div>
				<a class="u-url" href="/notes/1"><time class="dt-published" datetime="2026-12-08T16:14:21+01:00">8 Dec</time></a>
			</div>`
			got := Inspect([]byte(page), mustURL(t, "https://alice.example/notes/1"), target)
			if got == nil {
				t.Fatal("a page linking to the target was rejected")
			}
			if got.Type != tc.want {
				t.Fatalf("type = %q, want %q", got.Type, tc.want)
			}
			if got.AuthorName != "Alice" || got.AuthorURL != "https://alice.example/" || got.AuthorPhoto != "https://alice.example/me.jpg" {
				t.Fatalf("author = %q %q %q", got.AuthorName, got.AuthorURL, got.AuthorPhoto)
			}
			if got.URL != "https://alice.example/notes/1" {
				t.Fatalf("url = %q", got.URL)
			}
			if got.Published == nil || got.Published.UTC().Format("2006-01-02T15:04") != "2026-12-08T15:14" {
				t.Fatalf("published = %v", got.Published)
			}
			wantContent := ""
			if tc.want == TypeReply {
				wantContent = "Great post, thanks!"
			}
			if got.Content != wantContent {
				t.Fatalf("content = %q, want %q", got.Content, wantContent)
			}
		})
	}
}

func TestInspectRejectsPagesWithoutALinkToTheTarget(t *testing.T) {
	for name, page := range map[string]string{
		"text only":        `<p>I read https://blog.example/post today</p>`,
		"other page":       `<a href="https://blog.example/other">other</a>`,
		"prefix of target": `<a href="https://blog.example/post-two">two</a>`,
		"script data":      `<script>var u = "https://blog.example/post"</script>`,
		"different scheme": `<a href="ftp://blog.example/post">ftp</a>`,
	} {
		if got := Inspect([]byte(page), mustURL(t, "https://alice.example/"), target); got != nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
}

func TestInspectResolvesLinksLikeABrowser(t *testing.T) {
	for name, page := range map[string]string{
		"relative to source": `<a href="../post">it</a>`,
		"base element":       `<base href="https://blog.example/archive/"><a href="../post#comments">it</a>`,
		"host case and port": `<a href="HTTPS://Blog.Example:443/post">it</a>`,
		"image":              `<img src="https://blog.example/post" alt="">`,
	} {
		source := "https://alice.example/x/y"
		if name == "relative to source" {
			source = "https://blog.example/notes/y"
		}
		got := Inspect([]byte(page), mustURL(t, source), target)
		if got == nil || got.Type != TypeMention {
			t.Errorf("%s: got %+v, want a mention", name, got)
		}
	}
}

func TestInspectWithoutMicroformatsCreditsTheSourceSite(t *testing.T) {
	got := Inspect([]byte(`<p>See <a href="https://blog.example/post">this</a>.</p>`), mustURL(t, "https://bob.example/2026/notes"), target)
	if got == nil || got.Type != TypeMention || got.AuthorName != "bob.example" || got.AuthorURL != "https://bob.example/" || got.URL != "https://bob.example/2026/notes" || got.Content != "" {
		t.Fatalf("got %+v", got)
	}
}

func TestInspectPicksTheEntryThatRespondsInAFeed(t *testing.T) {
	page := `<div class="h-feed">
		<article class="h-entry"><p class="p-name">Unrelated</p><a class="u-in-reply-to" href="https://else.example/">x</a></article>
		<article class="h-entry"><a class="p-author h-card" href="https://carol.example/">Carol</a><a class="u-like-of" href="https://blog.example/post">liked</a></article>
	</div>`
	got := Inspect([]byte(page), mustURL(t, "https://carol.example/"), target)
	if got == nil || got.Type != TypeLike || got.AuthorName != "Carol" {
		t.Fatalf("got %+v", got)
	}
}

func TestInspectDropsUnsafeAuthorLinksAndClipsContent(t *testing.T) {
	page := `<div class="h-entry"><div class="p-author h-card"><a class="u-url p-name" href="javascript:alert(1)">Eve</a><img class="u-photo" src="data:image/png;base64,AAAA" alt=""></div>
		<a class="u-in-reply-to" href="https://blog.example/post">re</a><div class="e-content">` + strings.Repeat("é", MaxContentRunes+50) + `</div></div>`
	got := Inspect([]byte(page), mustURL(t, "https://eve.example/1"), target)
	if got == nil {
		t.Fatal("rejected")
	}
	// The author's own link was unsafe, so the source site stands in for it.
	if got.AuthorURL != "https://eve.example/" || got.AuthorPhoto != "" {
		t.Fatalf("unsafe author links kept: %q %q", got.AuthorURL, got.AuthorPhoto)
	}
	if n := len([]rune(got.Content)); n != MaxContentRunes || !strings.HasSuffix(got.Content, "…") {
		t.Fatalf("content has %d runes", n)
	}
}

func TestEndpointFromLinkHeader(t *testing.T) {
	for header, want := range map[string]string{
		`</a>; title="x\", ; rel=webmention"; rel=other, </wm>; rel=webmention`: "/wm",
		`</a>; title="x\"; rel=webmention; more"; rel=other`:                    "",
		`</a>; title="x\\"; rel=other, </wm>; rel=webmention`:                   "/wm",
		`<https://e.example/wm>; rel="webmention"`:                              "https://e.example/wm",
		`<https://e.example/wm>; rel=webmention`:                                "https://e.example/wm",
		`<https://e.example/wm>; rel="webmention somethingelse"`:                "https://e.example/wm",
		`<https://e.example/a>; rel="other", </wm?x=1,2>; rel="webmention"`:     "/wm?x=1,2",
		`<https://e.example/a>; title="a; rel=webmention"; rel="other"`:         "",
		`<https://e.example/wm>; rel="not-webmention"`:                          "",
	} {
		got, _ := endpointFromLinkHeader(header)
		if got != want {
			t.Errorf("%s: got %q, want %q", header, got, want)
		}
	}
}

func TestDiscoverEndpointFollowsTheSpecificationOrder(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/header", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Link", `<https://e.example/other>; rel="other"`)
		w.Header().Add("Link", `</from-header?version=1>; rel="webmention"`)
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<link rel="webmention" href="/from-html">`))
	})
	mux.HandleFunc("/document-order", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(`<body><a rel="nofollow webmention" href="relative/endpoint">a</a><link rel="webmention" href="/later"></body>`))
	})
	mux.HandleFunc("/empty-href", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<link rel="webmention" href="">`))
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/moved/page", http.StatusFound)
	})
	mux.HandleFunc("/moved/page", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<link rel="webmention" href="endpoint">`))
	})
	mux.HandleFunc("/none", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/x">x</a>`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	for path, want := range map[string]string{
		"/header":         server.URL + "/from-header?version=1",
		"/document-order": server.URL + "/relative/endpoint",
		"/empty-href":     server.URL + "/empty-href",
		"/redirect":       server.URL + "/moved/endpoint",
	} {
		got, err := DiscoverEndpoint(context.Background(), server.Client(), server.URL+path)
		if err != nil || got != want {
			t.Errorf("%s: got %q (%v), want %q", path, got, err, want)
		}
	}
	if _, err := DiscoverEndpoint(context.Background(), server.Client(), server.URL+"/none"); err != ErrNoEndpoint {
		t.Errorf("a page without an endpoint: %v", err)
	}
}

func TestSendPostsSourceAndTargetAsAForm(t *testing.T) {
	var form url.Values
	var contentType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		r.ParseForm()
		form = r.PostForm
		if r.URL.Query().Get("token") != "keep" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	if err := Send(context.Background(), server.Client(), server.URL+"/wm?token=keep", "https://me.example/a", target); err != nil {
		t.Fatal(err)
	}
	if contentType != "application/x-www-form-urlencoded" || form.Get("source") != "https://me.example/a" || form.Get("target") != target {
		t.Fatalf("sent %q %v", contentType, form)
	}
	if err := Send(context.Background(), server.Client(), server.URL+"/wm", "https://me.example/a", target); err == nil {
		t.Fatal("a rejected notification was reported as sent")
	}
}

// A notification is a POST to the endpoint itself: a 301, 302 or 303 is
// not followed, and counts as not sent (it is retried); 307 and 308 keep
// the POST and are followed (see TestSendFollowsRedirectsThatKeepThePost).
// Followed, a 302 turned the POST into a GET without the form, and the
// page it led to, answering 200, counted as a notification received.
func TestSendDoesNotFollowRedirectsThatDropThePost(t *testing.T) {
	landed := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/landing" {
			landed++
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/landing", http.StatusFound)
	}))
	defer server.Close()
	err := Send(context.Background(), server.Client(), server.URL+"/endpoint", "https://source.example/a", "https://target.example/b")
	var status *EndpointStatusError
	if !errors.As(err, &status) || status.Status != http.StatusFound || landed != 0 {
		t.Fatalf("a redirected notification: %v, the page it led to asked %d times", err, landed)
	}
}

// A 307 or 308 keeps the POST and its form (an endpoint moved to https,
// or given a trailing slash), and is followed within the client's own
// redirect checks. Refused like the others, the notification was retried
// until it failed, never reaching the endpoint.
func TestSendFollowsRedirectsThatKeepThePost(t *testing.T) {
	var received []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moved/":
			r.ParseForm()
			received = append(received, r.Method+" "+r.PostForm.Get("source"))
			w.WriteHeader(http.StatusAccepted)
		case "/permanent":
			http.Redirect(w, r, "/moved/", http.StatusPermanentRedirect)
		case "/temporary":
			http.Redirect(w, r, "/moved/", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	for _, path := range []string{"/permanent", "/temporary"} {
		if err := Send(context.Background(), server.Client(), server.URL+path, "https://source.example/a", "https://target.example/b"); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	if strings.Join(received, ",") != "POST https://source.example/a,POST https://source.example/a" {
		t.Fatalf("the endpoint received %v", received)
	}
	// The client's own checks still decide where it may go.
	refused := errors.New("refused by the client")
	client := server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return refused }
	if err := Send(context.Background(), client, server.URL+"/permanent", "https://source.example/a", "https://target.example/b"); !errors.Is(err, refused) || len(received) != 2 {
		t.Fatalf("a redirect the client refuses: %v, endpoint received %d", err, len(received))
	}
}
func TestHeaderEndpointIgnoresOversizeBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</send>; rel=webmention")
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(strings.Repeat("a", MaxDocumentBytes+1)))
	}))
	defer server.Close()
	if got, err := DiscoverEndpoint(t.Context(), server.Client(), server.URL); err != nil || got != server.URL+"/send" {
		t.Errorf("endpoint %q %v", got, err)
	}
	if _, _, err := Fetch(t.Context(), server.Client(), "GET", server.URL); err == nil {
		t.Error("verification accepted a prefix")
	}
}
