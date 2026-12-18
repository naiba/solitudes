//go:build !postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

func TestPublicProfilePageNumbersAreBounded(t *testing.T) {
	app := newTestRouter()
	app.Get("/users/:id", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		_, err := profilePageNumber(writer, httpRequest, "comments_page")
		return err
	})
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"", 200}, {"1", 200}, {"1000", 200}, {"0", 400}, {"-1", 400}, {"1001", 400}, {"9999999999999999999999999", 400}, {"abc", 400},
	} {
		resp, err := testRequest(app, httptest.NewRequest(http.MethodGet, "/users/any?comments_page="+tc.value, nil))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("comments_page=%q: %d, want %d", tc.value, resp.StatusCode, tc.want)
		}
	}
}

func TestProfilePathPrefersTheUsername(t *testing.T) {
	name := "ada"
	disabled := time.Now()
	for _, tc := range []struct {
		account model.Account
		want    string
	}{
		{model.Account{ID: "a1", Username: &name}, "/@ada"},
		{model.Account{ID: "a2"}, "/users/a2"},
		// /@username does not serve disabled accounts, so they keep the id address.
		{model.Account{ID: "a3", Username: &name, DisabledAt: &disabled}, "/users/a3"},
	} {
		if got := profilePath(&tc.account); got != tc.want {
			t.Errorf("profilePath(%s) = %q, want %q", tc.account.ID, got, tc.want)
		}
		if got := profilePathOf(tc.account); got != tc.want {
			t.Errorf("profilePathOf(%s) = %q, want %q", tc.account.ID, got, tc.want)
		}
	}
	if got := profilePathOf(readerCircleMember{ID: "r1", Username: &name}); got != "/@ada" {
		t.Errorf("reader circle member path %q", got)
	}
}
