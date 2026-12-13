//go:build !postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/naiba/solitudes"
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

func TestProfileUpdateRequiresOwnerAndSameOrigin(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	owner := testAccount(t, db, model.RoleUser)
	other := model.Account{ID: "20000000-0000-4000-8000-000000000002", Email: "other@example.com", Nickname: "Other", Role: model.RoleUser}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	previousLookup := sessionLookup
	t.Cleanup(func() { sessionLookup = previousLookup })
	sessionLookup = func(token string) (*model.Account, error) {
		if token == "owner" {
			return &owner, nil
		}
		return nil, errNoAccount
	}
	app := newTestRouter()
	app.Use(auth, csrfGuard)
	app.Post("/account/profile", requireAccount, updateAccountProfile)
	request := func(token, origin, nickname, bio string) int {
		t.Helper()
		form := url.Values{"nickname": {nickname}, "bio": {bio}, "directory_visible": {"on"}, "account_id": {other.ID}}
		req := httptest.NewRequest(http.MethodPost, "/account/profile", strings.NewReader(form.Encode()))
		req.Host = "localhost:8080"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		}
		resp, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := request("", "http://localhost:8080", "Intruder", "bio"); got != http.StatusFound {
		t.Fatalf("anonymous update status %d", got)
	}
	if got := request("owner", "https://evil.example", "Intruder", "bio"); got != http.StatusForbidden {
		t.Fatalf("cross-origin update status %d", got)
	}
	if got := request("owner", "http://localhost:8080", "", "bio"); got != http.StatusBadRequest {
		t.Fatalf("empty nickname status %d", got)
	}
	if got := request("owner", "http://localhost:8080", "Name", strings.Repeat("x", 501)); got != http.StatusBadRequest {
		t.Fatalf("oversized bio status %d", got)
	}
	if got := request("owner", "http://localhost:8080", "New Name", "Public bio"); got != http.StatusSeeOther {
		t.Fatalf("owner update status %d", got)
	}
	var savedOwner, savedOther model.Account
	if err := db.Take(&savedOwner, "id = ?", owner.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Take(&savedOther, "id = ?", other.ID).Error; err != nil {
		t.Fatal(err)
	}
	if savedOwner.Nickname != "New Name" || savedOwner.Bio != "Public bio" || savedOwner.DirectoryHidden ||
		savedOther.Nickname != "Other" || savedOther.Bio != "" || savedOther.DirectoryHidden {
		t.Fatalf("profile ownership mismatch owner=%+v other=%+v", savedOwner, savedOther)
	}
}

func TestProfileUpdateValidatesFediverseUsernameAndLinks(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	owner := testAccount(t, db, model.RoleUser)
	taken := "taken_name"
	other := model.Account{ID: "20000000-0000-4000-8000-000000000003", Email: "taken@example.com", Nickname: "Taken", Role: model.RoleUser, Username: &taken}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	previousLookup := sessionLookup
	t.Cleanup(func() { sessionLookup = previousLookup })
	sessionLookup = func(token string) (*model.Account, error) { return &owner, nil }
	app := newTestRouter()
	app.Use(auth, csrfGuard)
	app.Post("/account/profile", requireAccount, updateAccountProfile)
	update := func(fields url.Values) int {
		t.Helper()
		fields.Set("nickname", "Owner")
		req := httptest.NewRequest(http.MethodPost, "/account/profile", strings.NewReader(fields.Encode()))
		req.Host = "localhost:8080"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://localhost:8080")
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "owner"})
		resp, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, tc := range []struct {
		name   string
		fields url.Values
		want   int
	}{
		{"spaces in username", url.Values{"username": {"has space"}}, http.StatusBadRequest},
		{"overlong username", url.Values{"username": {strings.Repeat("a", 31)}}, http.StatusBadRequest},
		{"username of another account", url.Values{"username": {"Taken_Name"}}, http.StatusConflict},
		{"link without scheme", url.Values{"links": {"example.com"}}, http.StatusBadRequest},
		{"too many links", url.Values{"links": {strings.Repeat("https://example.com/\n", 11)}}, http.StatusBadRequest},
		{"bad federation value", url.Values{"federation_enabled": {"yes"}}, http.StatusBadRequest},
	} {
		if got := update(tc.fields); got != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := update(url.Values{"username": {"Owner_1"}, "links": {"https://a.example/\r\nhttps://b.example/"}, "introduction": {"Hello"}, "federation_enabled": {"on"}}); got != http.StatusSeeOther {
		t.Fatalf("valid update status %d", got)
	}
	var saved model.Account
	if err := db.Take(&saved, "id = ?", owner.ID).Error; err != nil {
		t.Fatal(err)
	}
	if saved.Username == nil || *saved.Username != "owner_1" || saved.Links != "https://a.example/\nhttps://b.example/" ||
		saved.Introduction != "Hello" || !saved.FederationEnabled {
		t.Fatalf("saved profile %+v", saved)
	}
	// Followers know the handle, so it may be renamed but never cleared.
	if got := update(url.Values{"username": {""}}); got != http.StatusBadRequest {
		t.Fatalf("clearing the username: status %d", got)
	}
	db.Take(&saved, "id = ?", owner.ID)
	if saved.Username == nil || *saved.Username != "owner_1" {
		t.Fatalf("username after a refused clear: %v", saved.Username)
	}
}
