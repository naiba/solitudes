//go:build postgres_test

package router

import (
	"errors"
	"gorm.io/gorm"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

// A redirect is an answer: whatever goes wrong after it (the redirect is
// refused, or where it leads cannot be reached) concerns the delivery it
// answered, counted as one failed attempt. Taken for the server being
// unreachable, an inbox redirecting to a private address, another port,
// another server or itself put off every delivery to its server, and gave
// them all up once this one ran out of attempts.
func TestPostgresARefusedRedirectCountsAgainstItsDeliveryOnly(t *testing.T) {
	site := newFediverseTestSite(t)
	previousClient := newFediverseClient
	newFediverseClient = publicFetchClient
	t.Cleanup(func() { newFediverseClient = previousClient })
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(other.Close)
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/malformed":
			w.Header().Set("Location", "http://%zz")
			w.WriteHeader(307)
		case "/private": // refused by host policy before DNS
			http.Redirect(w, r, "http://private.example/inbox", http.StatusPermanentRedirect)
		case "/port":
			http.Redirect(w, r, "http://inbox.example:8443/inbox", http.StatusPermanentRedirect)
		case "/elsewhere":
			http.Redirect(w, r, "http://other.example/inbox", http.StatusTemporaryRedirect)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusPermanentRedirect)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(inbox.Close)
	egresstest.UseRouted(t, map[string][]string{"inbox.example": {"93.184.215.14"}, "private.example": {"127.0.0.1"}, "other.example": {"93.184.215.15"}}, nil,
		map[string]string{"93.184.215.14:80": inbox.Listener.Addr().String(), "127.0.0.1:80": other.Listener.Addr().String(),
			"93.184.215.15:80": other.Listener.Addr().String()})
	for _, path := range []string{"/malformed", "/private", "/port", "/elsewhere", "/loop", "/ok"} {
		delivery := model.FediverseDelivery{AccountID: site.author.ID, Inbox: "http://inbox.example" + path, Payload: `{"type":"Create"}`,
			Activity: "Create Note", ObjectID: "https://example.test/ap/articles/redirect" + path, NextAttemptAt: time.Now()}
		if err := site.db.Create(&delivery).Error; err != nil {
			t.Fatal(err)
		}
		reached, _ := deliverActivity(newFediverseClient(), &delivery)
		if !reached {
			t.Errorf("%s: the server answered, but was taken for unreachable", path)
		}
		var stored model.FediverseDelivery
		err := site.db.Take(&stored, "id = ?", delivery.ID).Error
		if path == "/ok" {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Error("the delivery the server took stays queued")
			}
			continue
		}
		if err != nil || stored.Attempts != 1 || stored.Failed || stored.LocalFailureSince != nil || stored.LastError == "" {
			t.Errorf("%s: %+v %v, want one failed attempt of this delivery", path, stored, err)
		}
		if path == "/loop" && !strings.Contains(stored.LastError, "too many redirects") {
			t.Errorf("a redirect loop left %q", stored.LastError)
		}
	}
	if hits := elsewhere.Load(); hits != 0 {
		t.Fatalf("a delivery was signed for and sent to another server %d times", hits)
	}
}
