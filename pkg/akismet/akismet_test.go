package akismet

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/naiba/solitudes/pkg/egress"
)

// useServer points the package at a local Akismet stand-in that answers
// every request with the given status and body.
func useServer(t *testing.T, status int, answer string) *[]*http.Request {
	t.Helper()
	var seen []*http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("form: %v", err)
		}
		seen = append(seen, r)
		w.WriteHeader(status)
		w.Write([]byte(answer))
	}))
	t.Cleanup(server.Close)
	previousEndpoint, previousClient := Endpoint, Client
	t.Cleanup(func() { Endpoint, Client = previousEndpoint, previousClient })
	Endpoint = func(key, method string) string { return server.URL + "/" + url.PathEscape(key) + "/" + method }
	Client = func() *http.Client { return server.Client() }
	return &seen
}

func TestCheckSendsOnlyFilledFieldsToTheKeyEndpoint(t *testing.T) {
	seen := useServer(t, http.StatusOK, "false\n")
	spam, err := Check(&Comment{Blog: "https://blog.example/", UserIP: "203.0.113.7", CommentType: "reply",
		CommentAuthor: "Alice", CommentContent: "Hello"}, "secret-key")
	if err != nil || spam {
		t.Fatalf("Check = %v, %v; want ham", spam, err)
	}
	if len(*seen) != 1 {
		t.Fatalf("requests: %d", len(*seen))
	}
	request := (*seen)[0]
	if request.Method != http.MethodPost || request.URL.Path != "/secret-key/comment-check" ||
		!strings.HasPrefix(request.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		t.Fatalf("request %s %s %q", request.Method, request.URL.Path, request.Header.Get("Content-Type"))
	}
	want := url.Values{"blog": {"https://blog.example/"}, "user_ip": {"203.0.113.7"}, "comment_type": {"reply"},
		"comment_author": {"Alice"}, "comment_content": {"Hello"}}
	if got := request.PostForm; got.Encode() != want.Encode() {
		t.Fatalf("form %v, want %v", got, want)
	}
}

func TestCheckReadsTheAnswerAndTreatsFailuresAsSpam(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		answer   string
		spam     bool
		hasError bool
	}{
		{"spam", http.StatusOK, "true", true, false},
		{"ham", http.StatusOK, "false", false, false},
		{"invalid key", http.StatusOK, "invalid", true, true},
		{"server error", http.StatusInternalServerError, "false", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useServer(t, tc.status, tc.answer)
			spam, err := Check(&Comment{CommentContent: "x"}, "k")
			if spam != tc.spam || (err != nil) != tc.hasError {
				t.Fatalf("Check = %v, %v; want spam=%v error=%v", spam, err, tc.spam, tc.hasError)
			}
		})
	}
}

func TestSubmitSpamAndHamUseTheirMethods(t *testing.T) {
	seen := useServer(t, http.StatusOK, "Thanks for making the web a better place.")
	if err := SubmitSpam(&Comment{CommentContent: "buy"}, "k"); err != nil {
		t.Fatal(err)
	}
	if err := SubmitHam(&Comment{CommentContent: "hello"}, "k"); err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 2 || (*seen)[0].URL.Path != "/k/submit-spam" || (*seen)[1].URL.Path != "/k/submit-ham" ||
		(*seen)[0].PostForm.Get("comment_content") != "buy" || (*seen)[1].PostForm.Get("comment_content") != "hello" {
		t.Fatalf("submissions: %v", *seen)
	}
	useServer(t, http.StatusForbidden, "")
	if err := SubmitSpam(&Comment{CommentContent: "buy"}, "k"); err == nil {
		t.Fatal("a refused submission reported success")
	}
}

// Requests go through the outgoing proxy: with none configured, nothing is
// sent and the check counts as spam.
func TestCheckWithoutProxyFailsClosed(t *testing.T) {
	previousEndpoint := Endpoint
	t.Cleanup(func() { Endpoint = previousEndpoint })
	Endpoint = func(key, method string) string { return "https://akismet.invalid/" + method }
	if err := egress.Configure(""); err != nil {
		t.Fatal(err)
	}
	spam, err := Check(&Comment{CommentContent: "x"}, "k")
	if !spam || !errors.Is(err, egress.ErrNoProxy) {
		t.Fatalf("Check without a proxy = %v, %v; want spam with an error", spam, err)
	}
}
