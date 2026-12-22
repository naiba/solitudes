package router

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

func TestRemoteEditClocks(t *testing.T) {
	early := time.Date(2026, 1, 1, 12, 0, 0, 123456000, time.UTC)
	middle, late := early.Add(time.Hour), early.Add(2*time.Hour)
	if got := remoteRevision(activitypub.Object{"updated": "2026-01-01T13:00:00.123456999+01:00"}); got == nil || *got != early {
		t.Fatalf("revision not normalized to UTC microseconds: %v", got)
	}
	for _, tc := range []struct {
		name                     string
		body, audience, incoming *time.Time
		visibility               string
		edit, narrow, withdraw   bool
	}{
		{"undated first update", nil, nil, nil, model.AudienceDirect, true, true, false},
		{"undated restriction", &late, &late, nil, model.AudienceDirect, false, true, false},
		{"older than both", &middle, &late, &early, model.AudienceDirect, false, false, false},
		{"repeated timestamp", &middle, &middle, &middle, model.AudienceDirect, false, false, false},
		{"new body only", &early, &late, &middle, model.AudienceDirect, true, false, false},
		{"new recipients only", &late, &early, &middle, model.AudienceDirect, false, true, false},
		{"both advance", &middle, &early, &late, model.AudienceFollowers, true, true, false},
		{"public access revoked", &late, nil, &early, model.AudiencePublic, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := model.RemotePost{Content: "original", Visibility: tc.visibility, RemoteUpdatedAt: tc.body, AudienceUpdatedAt: tc.audience}
			incoming := model.RemotePost{Content: "edited", RemoteUpdatedAt: tc.incoming}
			object := activitypub.Object{"content": "edited", "to": []string{"https://example.org/recipient"}}
			changes, narrow, withdraw := applicablePostEdit(&stored, &incoming, object)
			want := map[string]any{}
			if tc.edit {
				want["content"] = "edited"
				if tc.incoming != nil {
					want["remote_updated_at"] = tc.incoming
				}
			}
			if !maps.Equal(changes, want) || narrow != tc.narrow || withdraw != tc.withdraw {
				t.Fatalf("changes=%v narrow=%v withdraw=%v, want %v %v %v", changes, narrow, withdraw, want, tc.narrow, tc.withdraw)
			}
		})
	}
}

func TestPartialPostWithdrawal(t *testing.T) {
	// Each readable field can be present or absent before the edit, and
	// explicitly cleared or omitted by the sender, independently.
	const (
		body = 1 << iota
		title
		media
	)
	for present := 0; present <= body|title|media; present++ {
		for clear := 0; clear <= body|title|media; clear++ {
			stored := model.RemotePost{Summary: "warning", URL: "https://example.org/post", Sensitive: true}
			if present&body != 0 {
				stored.Content = "text"
			}
			if present&title != 0 {
				stored.Title = "headline"
			}
			if present&media != 0 {
				stored.Attachments = "[{}]"
			}
			object := activitypub.Object{"summary": "new warning"}
			want := map[string]any{"summary": "new warning"}
			if clear&body != 0 {
				object["content"] = ""
				want["content"] = ""
			}
			if clear&title != 0 {
				object["name"] = ""
				want["title"] = ""
			}
			if clear&media != 0 {
				object["attachment"] = []any{}
				want["attachments"] = ""
			}
			changes, narrow, withdraw := applicablePostEdit(&stored, &model.RemotePost{Summary: "new warning"}, object)
			if !maps.Equal(changes, want) || narrow || withdraw != (clear != 0 && present&^clear == 0) {
				t.Errorf("present=%03b cleared=%03b changes=%v narrow=%v withdraw=%v", present, clear, changes, narrow, withdraw)
			}
		}
	}
}

func TestPrivateCreateEquivalence(t *testing.T) {
	at := time.Unix(0, 0).UTC()
	stored := model.RemotePost{
		Kind: "fediverse", Visibility: model.AudienceDirect, AuthorID: "author", ObjectID: "object",
		Content: "text", Title: "title", Summary: "summary", Attachments: "[{}]", Sensitive: true,
		InReplyTo: "parent", URL: "permalink", RemoteUpdatedAt: &at, Addressees: "alice bob",
	}
	for _, tc := range []struct {
		name   string
		change func(*model.RemotePost)
		same   bool
	}{
		{"reordered recipients", func(p *model.RemotePost) { p.Addressees = "bob alice" }, true},
		{"different conversation", func(p *model.RemotePost) { p.Addressees = "alice carol" }, false},
		{"kind", func(p *model.RemotePost) { p.Kind = "feed" }, false},
		{"author", func(p *model.RemotePost) { p.AuthorID = "another" }, false},
		{"object", func(p *model.RemotePost) { p.ObjectID = "other" }, false},
		{"audience", func(p *model.RemotePost) { p.Visibility = model.AudienceFollowers }, false},
		{"body", func(p *model.RemotePost) { p.Content = "" }, false},
		{"title", func(p *model.RemotePost) { p.Title = "" }, false},
		{"warning", func(p *model.RemotePost) { p.Summary = "" }, false},
		{"media", func(p *model.RemotePost) { p.Attachments = "" }, false},
		{"sensitivity", func(p *model.RemotePost) { p.Sensitive = false }, false},
		{"parent", func(p *model.RemotePost) { p.InReplyTo = "" }, false},
		{"permalink", func(p *model.RemotePost) { p.URL = "" }, false},
		{"missing revision", func(p *model.RemotePost) { p.RemoteUpdatedAt = nil }, false},
		{"different revision", func(p *model.RemotePost) { later := at.Add(time.Second); p.RemoteUpdatedAt = &later }, false},
		{"same instant", func(p *model.RemotePost) { local := at.In(time.FixedZone("east", 3600)); p.RemoteUpdatedAt = &local }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			incoming := stored
			tc.change(&incoming)
			if samePrivateCreate(&stored, &incoming) != tc.same {
				t.Errorf("want equivalent=%v", tc.same)
			}
		})
	}
	deleted := stored
	deleted.DeletedAt = &at
	if samePrivateCreate(&deleted, &stored) {
		t.Error("deleted message accepted a new recipient")
	}
}

func TestLocalFailureGrace(t *testing.T) {
	start := time.Unix(0, 0)
	local := fmt.Errorf("fetch: %w", &egress.LocalError{Err: errors.New("proxy unavailable")})
	for _, tc := range []struct {
		name                 string
		err                  error
		since                *time.Time
		elapsed              time.Duration
		deferWork, keepStart bool
	}{
		{"first", local, nil, 0, true, true},
		{"plaintext at handshake", http.ErrSchemeMismatch, nil, 0, true, true},
		{"plaintext after grace", http.ErrSchemeMismatch, &start, 72 * time.Hour, false, true},
		{"before deadline", local, &start, 72*time.Hour - time.Microsecond, true, true},
		{"deadline", local, &start, 72 * time.Hour, false, true},
		{"after deadline", local, &start, 73 * time.Hour, false, true},
		{"remote failure resets", errors.New("remote refused"), &start, time.Hour, false, false},
		{"success resets", nil, &start, time.Hour, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deferWork, since := takeLocalFailure(tc.err, tc.since, start.Add(tc.elapsed))
			if deferWork != tc.deferWork || (since != nil) != tc.keepStart || since != nil && !since.Equal(start) {
				t.Errorf("defer=%v since=%v", deferWork, since)
			}
		})
	}
}

func TestRemoteRevisionPrecision(t *testing.T) {
	stored := time.Date(2026, 1, 1, 12, 0, 0, 123456000, time.UTC)
	for _, tc := range []struct {
		name         string
		value        any
		valid, later bool
	}{
		{"null", nil, false, false}, {"empty", "", false, false}, {"wrong type", false, false, false},
		{"invalid day", "2026-02-30T00:00:00Z", false, false},
		{"zero time", "0001-01-01T00:00:00Z", true, false},
		{"previous microsecond", "2026-01-01T12:00:00.123455999Z", true, false},
		{"same microsecond", "2026-01-01T13:00:00.123456999+01:00", true, false},
		{"following microsecond", "2026-01-01T12:00:00.123457Z", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			revision := remoteRevision(activitypub.Object{"updated": tc.value})
			if (revision != nil) != tc.valid || staleRevision(&stored, revision) == tc.later || staleRevision(nil, revision) {
				t.Fatalf("updated=%v revision=%v want valid=%v later=%v", tc.value, revision, tc.valid, tc.later)
			}
		})
	}
	if remoteRevision(nil) != nil || staleRevision(nil, nil) {
		t.Fatal("missing revision fabricated a clock")
	}
}

func TestRemoteEditZeroValues(t *testing.T) {
	stored := model.RemotePost{Content: "kept", Sensitive: true, Summary: "warning", Visibility: model.AudiencePublic}
	for _, tc := range []struct {
		name     string
		object   activitypub.Object
		want     map[string]any
		withdraw bool
	}{
		{"omitted fields", nil, map[string]any{}, false},
		{"empty object", activitypub.Object{}, map[string]any{}, false},
		{"metadata cleared", activitypub.Object{"sensitive": false, "summary": nil}, map[string]any{"sensitive": false, "summary": ""}, false},
		{"null text", activitypub.Object{"content": nil}, map[string]any{"content": ""}, true},
		{"explicit empty audience", activitypub.Object{"to": []any{}}, map[string]any{}, true},
		{"null audience", activitypub.Object{"cc": nil}, map[string]any{}, true},
		{"public with empty copy list", activitypub.Object{"to": activitypub.PublicAudience, "cc": []any{}}, map[string]any{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changes, narrow, withdraw := applicablePostEdit(&stored, &model.RemotePost{}, tc.object)
			if !maps.Equal(changes, tc.want) || narrow || withdraw != tc.withdraw {
				t.Fatalf("changes %v narrow=%t withdraw=%t", changes, narrow, withdraw)
			}
		})
	}
	for _, tc := range []struct {
		content  string
		readable bool
	}{
		{"", false}, {" \n\t", false}, {"<p><br></p>", false}, {"<img src='https://example.org/photo'>", true}, {"<b>字</b>", true},
	} {
		if readablePost(&model.RemotePost{Content: tc.content, Summary: "warning", URL: "https://example.org/post"}) != tc.readable {
			t.Errorf("content %q want readable=%t", tc.content, tc.readable)
		}
	}
}
