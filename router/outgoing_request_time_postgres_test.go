//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// A notification and a delivery each get the time their worker gives
// them (outgoingWebmentionTimeout, deliveryTimeout). The fetch client's
// own, shorter, time ended them first: a server taking longer than 15
// seconds to answer never received a notification given 30.
func TestPostgresOutgoingRequestsTakeTheTimeTheirWorkerGives(t *testing.T) {
	site := newFediverseTestSite(t)
	if d := publicFetchClient().Transport.(interface{ HeaderTimeout() time.Duration }).HeaderTimeout(); d > 0 && d < outgoingWebmentionTimeout {
		t.Errorf("header deadline %s", d)
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head><link rel="webmention" href="/endpoint"></head></html>`))
	}))
	t.Cleanup(slow.Close)
	// Shorter than the server takes, as the fetch client's time is
	// shorter than the workers'.
	client := &http.Client{Timeout: 100 * time.Millisecond}
	if !webmentionEnabled() {
		t.Fatal("Webmention is off")
	}
	if err := queueOutgoingWebmentions("https://example.test/hello-fediverse", &site.post.ID, nil, map[string]bool{slow.URL + "/post": true}); err != nil {
		t.Fatal(err)
	}
	sendDueWebmentions(client)
	var notification model.OutgoingWebmention
	if err := site.db.Take(&notification, "target = ?", slow.URL+"/post").Error; err != nil || notification.Status != model.OutgoingWebmentionSent {
		t.Fatalf("a notification the endpoint took 300ms to take: %+v %v", notification, err)
	}
	delivery := model.FediverseDelivery{AccountID: site.author.ID, Inbox: slow.URL + "/inbox", Payload: `{"type":"Create"}`, Activity: "Create Note",
		ObjectID: "https://example.test/ap/articles/slow", NextAttemptAt: time.Now()}
	if err := site.db.Create(&delivery).Error; err != nil {
		t.Fatal(err)
	}
	deliverActivity(client, &delivery)
	var left int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("id = ?", delivery.ID).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatal("a delivery the inbox took 300ms to take stays queued")
	}
}
