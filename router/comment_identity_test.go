package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestFillCommentEntryTrustsAuthenticatedAccount(t *testing.T) {
	for _, tt := range []struct {
		name                             string
		account                          *model.Account
		wantID                           bool
		wantName, wantEmail, wantWebsite string
		wantAdmin                        bool
	}{
		{"member", &model.Account{ID: "account-user", Role: model.RoleUser, Nickname: "Member", Email: "member@example.test"}, true, "Member", "member@example.test", "", false},
		{"editor", &model.Account{ID: "account-editor", Role: model.RoleEditor, Nickname: "Editor", Email: "editor@example.test"}, true, "Editor", "editor@example.test", "", false},
		{"admin", &model.Account{ID: "account-admin", Role: model.RoleAdmin, Nickname: "Admin", Email: "admin@example.test"}, true, "Admin", "admin@example.test", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestRouter()
			app.Post("/comment", func(writer http.ResponseWriter, httpRequest *http.Request) error {
				if tt.account != nil {
					requestValue(httpRequest, solitudes.CtxAccount, tt.account)
				}
				cm := &model.Comment{}
				form := &commentForm{Content: "Hello", Version: 1}
				if err := fillCommentEntry(tt.account, cm, form, &model.Article{ID: "article-id"}); err != nil {
					return err
				}
				if (cm.AccountID != nil) != tt.wantID || cm.Nickname != tt.wantName || cm.Email != tt.wantEmail || cm.Website != tt.wantWebsite || (cm.PublicRole() == string(model.RoleAdmin)) != tt.wantAdmin {
					t.Errorf("stored comment identity: %+v", cm)
				}
				// Comments written on the site are Markdown; older ones stay plain text.
				if !cm.Markdown {
					t.Error("a comment written on the site is not marked as Markdown")
				}
				if cm.AccountID != nil && *cm.AccountID != tt.account.ID {
					t.Errorf("account id = %q, want %q", *cm.AccountID, tt.account.ID)
				}
				return writeStatus(writer, http.StatusOK)
			})
			resp, err := testRequest(app, httptest.NewRequest(http.MethodPost, "/comment", nil))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}
		})
	}
}

// Guest commenting was removed: a comment always belongs to a signed-in
// account, whatever nickname or address an anonymous request supplies.
func TestCommentingRequiresAnAccount(t *testing.T) {
	app := newTestRouter()
	app.Post("/comment", commentHandler)
	body := strings.NewReader(`{"nickname":"Visitor","email":"visitor@example.test","website":"https://example.test","content":"Hello","slug":"post","version":1}`)
	request := httptest.NewRequest(http.MethodPost, "/comment", body)
	request.Header.Set("Content-Type", "application/json")
	response, err := testRequest(app, request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous comment status %d, want 401", response.StatusCode)
	}
}
