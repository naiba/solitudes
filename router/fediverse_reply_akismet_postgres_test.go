//go:build postgres_test

package router

import (
	"net/http"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/akismet"
)

// A fediverse reply delivered again is stored once and checked once: it
// was sent to Akismet at every delivery before the repeat was dropped. A
// reply Akismet could not check waits for review, like other text: it was
// shown unchecked whenever Akismet failed.
func TestPostgresAFediverseReplyIsCheckedOnceAndHeldWhenUnchecked(t *testing.T) {
	site := newFediverseTestSite(t)
	solitudes.System.Config().Akismet = "test-key"
	recorder := useAkismetRecorder(t)
	remote := newFakeFediverseServer(t)
	deliver := func(id, content string) {
		t.Helper()
		note := map[string]any{"id": id, "type": "Note", "attributedTo": remote.actorID(), "inReplyTo": articleObjectID(site.post.ID),
			"content": content, "to": []any{activitypub.PublicAudience}, "published": "2026-12-01T10:00:00Z"}
		create := map[string]any{"id": id + "/activity", "type": "Create", "actor": remote.actorID(), "object": note}
		if status, body := site.do(t, remote.signedActivity(t, "/inbox", create)); status != http.StatusAccepted {
			t.Fatalf("reply: %d %s", status, body)
		}
	}
	kind := remote.server.URL + "/notes/kind"
	deliver(kind, "<p>Lovely post</p>")
	deliver(kind, "<p>Lovely post</p>")
	if checks := recorder.taken(); len(checks) != 1 {
		t.Fatalf("Akismet checks of one reply delivered twice: %d, want 1", len(checks))
	}
	var stored []model.Comment
	site.db.Find(&stored, "remote_id = ?", kind)
	if len(stored) != 1 || stored[0].IsSpam {
		t.Fatalf("the reply as stored: %+v", stored)
	}
	endpoint := akismet.Endpoint
	akismet.Endpoint = func(key, method string) string {
		if err := site.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: blockActorKey(remote.actorID())}).Error; err != nil {
			t.Fatal(err)
		}
		return endpoint(key, method)
	}
	var before, after int64
	counts := func(n *int64) error {
		return site.db.Model(&model.Article{}).Where("id=?", site.post.ID).Pluck("comment_num", n).Error
	}
	if err := counts(&before); err != nil {
		t.Fatal(err)
	}
	late := remote.server.URL + "/notes/late"
	deliver(late, "<p>During moderation</p>")
	var n int64
	if err := site.db.Model(&model.Comment{}).Where("remote_id=?", late).Count(&n).Error; err != nil || n != 0 {
		t.Error(n, err)
	}
	if err := counts(&after); err != nil || after != before {
		t.Error(before, after, err)
	}
	if err := site.db.Where("kind=?", model.FediverseBlockActor).Delete(&model.FediverseBlock{}).Error; err != nil {
		t.Fatal(err)
	}
	akismet.Endpoint = endpoint
	unchecked := remote.server.URL + "/notes/unchecked"
	deliver(unchecked, "<p>During an outage</p>")
	var held model.Comment
	if err := site.db.Take(&held, "remote_id = ?", unchecked).Error; err != nil || !held.IsSpam {
		t.Fatalf("a reply Akismet could not check: %+v %v, want held for review", held, err)
	}
}
