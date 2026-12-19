package router

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestRemotePollOptionsAndBallots(t *testing.T) {
	option := func(name string) any { return map[string]any{"type": "Note", "name": name} }
	var options []any
	var names []string
	for i := range 33 {
		name := fmt.Sprintf("Choice %d", i)
		options = append(options, option(name))
		names = append(names, name)
	}
	for name, invalid := range map[string]any{
		"null": nil, "not a list": "Tea", "empty": []any{}, "one": options[:1], "too many": options,
		"duplicate": []any{options[0], options[0]}, "blank": []any{options[0], option("  ")},
		"invalid text": []any{options[0], option("A\x00B")}, "too long": []any{options[0], option(strings.Repeat("x", 501))},
		"wrong type": []any{options[0], map[string]any{"name": "B", "type": "Article"}},
	} {
		if raw := encodePoll(activitypub.Object{"type": "Question", "oneOf": invalid}); raw != "" {
			t.Errorf("accepted %s: %s", name, raw)
		}
	}
	for _, doc := range []activitypub.Object{
		{"type": "Note", "oneOf": options[:2]},
		{"type": "Question"},
		{"type": "Question", "oneOf": options[:2], "anyOf": options[:2]},
	} {
		if raw := encodePoll(doc); raw != "" {
			t.Errorf("accepted ambiguous poll %v", doc)
		}
	}
	for _, raw := range []string{"", "null", "{", `{"Options":[{"Name":"Tea"}]}`} {
		if got := decodePoll(raw); got != nil {
			t.Errorf("decoded incomplete poll %q", raw)
		}
	}
	for _, mode := range []string{"oneOf", "anyOf"} {
		p := decodePoll(encodePoll(activitypub.Object{"type": "Question", mode: options[:32]}))
		if p == nil || !p.Open() || p.Multiple != (mode == "anyOf") || !p.accepts(names[31:32]) || p.accepts(names[:32]) != p.Multiple {
			t.Fatalf("incorrect %s ballot rules: %+v", mode, p)
		}
		for _, choices := range [][]string{nil, {""}, {names[0], names[0]}, names, {"choice 0"}, {" " + names[0]}, {names[32]}} {
			if p.accepts(choices) {
				t.Errorf("%s accepted invalid ballot %q", mode, choices)
			}
		}
	}
}

func TestRemotePollPartialUpdates(t *testing.T) {
	const literal = " Tea 🍵 "
	options := []any{
		map[string]any{"type": "Note", "name": literal, "replies": map[string]any{"totalItems": 0}},
		map[string]any{"type": "Note", "name": "Coffee"},
	}
	doc := activitypub.Object{"type": "Question", "anyOf": options, "votersCount": 0, "closed": false}
	raw := encodePoll(doc)
	p := decodePoll(raw)
	if p == nil || !p.accepts([]string{literal}) || p.accepts([]string{strings.TrimSpace(literal)}) || p.Voters == nil || *p.Voters != 0 || p.Options[0].Votes == nil || *p.Options[0].Votes != 0 || p.Options[1].Votes != nil {
		t.Fatalf("lost exact name or confused hidden and zero counts: %s", raw)
	}
	if same, changed := updatedPoll(raw, doc); changed || same != raw {
		t.Fatal("replay changed the poll")
	}
	if _, changed := updatedPoll(raw, activitypub.Object{"anyOf": options[:1]}); changed {
		t.Fatal("incomplete choices replaced a valid poll")
	}
	for _, count := range []any{nil, -1, 1.5, "2", true, float64(1 << 63)} {
		if got := pollCount(count); got != nil {
			t.Errorf("accepted invalid count %v as %d", count, *got)
		}
	}
	for name, update := range map[string]activitypub.Object{
		"closed flag":      {"closed": true},
		"closed instant":   {"closed": "2020-01-01T00:00:00Z"},
		"elapsed deadline": {"endTime": time.Unix(1, 0).UTC().Format(time.RFC3339)},
		"invalid deadline": {"endTime": "not a timestamp"},
	} {
		t.Run(name, func(t *testing.T) {
			closed, changed := updatedPoll(raw, update)
			if !changed {
				t.Fatal("closing update ignored")
			}
			final, changed := updatedPoll(closed, activitypub.Object{"votersCount": 3, "closed": false})
			got := decodePoll(final)
			if !changed || got == nil || got.Open() || got.accepts([]string{literal}) || got.Voters == nil || *got.Voters != 3 || !got.Multiple || got.Options[0].Name != literal || got.Options[1].Name != "Coffee" {
				t.Fatalf("late tally reopened or erased the question: %s", final)
			}
		})
	}
}
