// Package akismet checks comments with the Akismet spam service. It replaces
// a library that built its own HTTP client: every request here goes through
// the outgoing proxy, so Akismet never sees the server's address.
package akismet

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
)

// Comment carries the fields Akismet reads; empty ones are not sent.
type Comment struct {
	Blog               string
	UserIP             string
	UserAgent          string
	Referrer           string
	Permalink          string
	CommentType        string
	CommentAuthor      string
	CommentAuthorEmail string
	CommentAuthorURL   string
	CommentContent     string
}

// Endpoint is the API address for a key; tests point it at a local server.
var Endpoint = func(key, method string) string {
	return "https://" + url.PathEscape(key) + ".rest.akismet.com/1.1/" + method
}

// Client sends the requests; tests replace it.
var Client = func() *http.Client { return egress.Client(15*time.Second, false) }

func post(comment *Comment, key, method string) (string, error) {
	form := url.Values{}
	for name, value := range map[string]string{
		"blog": comment.Blog, "user_ip": comment.UserIP, "user_agent": comment.UserAgent, "referrer": comment.Referrer,
		"permalink": comment.Permalink, "comment_type": comment.CommentType, "comment_author": comment.CommentAuthor,
		"comment_author_email": comment.CommentAuthorEmail, "comment_author_url": comment.CommentAuthorURL, "comment_content": comment.CommentContent,
	} {
		if value != "" {
			form.Set(name, value)
		}
	}
	client := Client()
	defer client.CloseIdleConnections()
	response, err := client.Post(Endpoint(key, method), "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("akismet answered %s", response.Status)
	}
	return strings.TrimSpace(string(body)), nil
}

// Check reports whether Akismet classifies the comment as spam. On any
// failure it reports spam along with the error, so callers that keep the
// comment hide it for review rather than publish it unchecked.
func Check(comment *Comment, key string) (bool, error) {
	answer, err := post(comment, key, "comment-check")
	if err != nil {
		return true, err
	}
	switch answer {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return true, errors.New("akismet: " + answer)
}

// SubmitSpam reports a comment Akismet missed.
func SubmitSpam(comment *Comment, key string) error {
	_, err := post(comment, key, "submit-spam")
	return err
}

// SubmitHam reports a comment Akismet wrongly flagged.
func SubmitHam(comment *Comment, key string) error {
	_, err := post(comment, key, "submit-ham")
	return err
}
