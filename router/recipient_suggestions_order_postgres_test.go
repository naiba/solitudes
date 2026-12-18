//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// The account whose address was typed in full comes first among the
// suggestions, before closer accounts whose address begins the same way.
// Ranked by closeness alone, "@kai@r.example" suggested the followed
// "@kaiser@r.example" first.
func TestPostgresATypedAddressIsSuggestedFirst(t *testing.T) {
	site, _ := newGroupMessageSite(t)
	for _, name := range []string{"kaiser", "kai"} {
		actor := "https://r.example/users/" + name
		if err := site.db.Create(&model.RemoteActor{ID: actor, PreferredUsername: name, Name: name, Inbox: actor + "/inbox", FetchedAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFediverse, Target: "https://r.example/users/kaiser"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"@kai@r.example", "kai"} {
		status, body, _ := site.page(t, http.MethodGet, "/following/private/recipients?q="+query, "reader-session", nil)
		var suggestions []composeRecipient
		if err := json.Unmarshal([]byte(body), &suggestions); err != nil || status != http.StatusOK {
			t.Fatalf("%s: %d %s (%v)", query, status, body, err)
		}
		if len(suggestions) != 2 || suggestions[0].Value != "https://r.example/users/kai" {
			t.Fatalf("%s: suggestions %+v, want kai first", query, suggestions)
		}
	}
}
