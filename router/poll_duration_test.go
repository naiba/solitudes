package router

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

func TestPollDurationBoundaries(t *testing.T) {
	for _, tc := range []struct {
		value, unit string
		want        time.Duration
	}{
		{"5", "minutes", 5 * time.Minute},
		{"43829", "minutes", 43829 * time.Minute},
		{"730", "hours", 730 * time.Hour},
		{"30", "days", 30 * 24 * time.Hour},
		{"", "month", 2629746 * time.Second},
		{"", "unlimited", 0},
	} {
		got, err := pollDuration(tc.value, tc.unit)
		if err != nil || got != tc.want {
			t.Errorf("%q %s: got %s %v, want %s", tc.value, tc.unit, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ value, unit string }{
		{"4", "minutes"}, {"43830", "minutes"}, {"731", "hours"}, {"31", "days"},
		{"", ""}, {"0", "minutes"}, {"-5", "hours"}, {"1.2", "days"}, {"24", "unknown"}, {"9223372036854775807", "days"},
	} {
		if got, err := pollDuration(tc.value, tc.unit); err == nil {
			t.Errorf("accepted %q %s as %s", tc.value, tc.unit, got)
		}
	}
}

func TestPollCreationAndExport(t *testing.T) {
	start := time.Date(2027, 1, 31, 8, 15, 0, 123456000, time.FixedZone("UTC+8", 8*60*60))
	for _, text := range []string{"", "Tea", " \nCoffee", "Tea\nTea ", "Tea\n\nCoffee", "Tea\nC\roffee", "Tea\nCo\x00ffee", "Tea\n\xff", strings.Repeat("e\u0301", 51) + "\nCoffee"} {
		p, err := newPoll(text, "5", "minutes", false, start)
		var invalid *httpError
		if p != nil || !errors.As(err, &invalid) || invalid.Code != 400 {
			t.Errorf("invalid choices %q returned poll=%+v err=%v", text, p, err)
		}
	}
	for _, tc := range []struct {
		unit, value string
		length      time.Duration
	}{
		{"minutes", "5", 5 * time.Minute}, {"month", "", 2629746 * time.Second}, {"unlimited", "", 0},
	} {
		t.Run(tc.unit, func(t *testing.T) {
			first := strings.Repeat("e\u0301", 50)
			p, err := newPoll(" "+first+" \r\n Coffee ", tc.value, tc.unit, true, start)
			if err != nil || !p.Multiple || !slices.Equal(p.Choices, []string{first, "Coffee"}) || !slices.Equal(p.Counts, []int64{0, 0}) || p.Voters != 0 || !p.LastVote.IsZero() {
				t.Fatalf("bad initial tally %+v %v", p, err)
			}
			object := map[string]any{"type": "Note", "content": "What to drink?"}
			addPollToObject(object, p)
			if object["type"] != "Question" || object["oneOf"] != nil || object["content"] != "What to drink?" {
				t.Fatalf("invalid question: %v", object)
			}
			if tc.length == 0 {
				if p.EndsAt != nil || object["endTime"] != nil || object["closed"] != nil {
					t.Fatal("unlimited question acquired a deadline")
				}
			} else if p.EndsAt == nil || !p.EndsAt.Equal(start.Add(tc.length)) || object["endTime"] != start.Add(tc.length).UTC().Format(time.RFC3339Nano) {
				t.Fatalf("deadline lost precision: %v", object["endTime"])
			}
			received := decodePoll(encodePoll(object))
			if received == nil || !received.Multiple || len(received.Options) != 2 || received.Options[0].Name != first || received.Options[1].Name != "Coffee" || received.Voters == nil || *received.Voters != 0 {
				t.Fatalf("round trip changed the poll: %+v", received)
			}
		})
	}
}

func TestPollZeroAndDeadline(t *testing.T) {
	for _, p := range []*model.Poll{nil, {}, {Choices: []string{"only"}}} {
		doc := map[string]any{"type": "Note"}
		addPollToObject(doc, p)
		if p.HasChoices() || p.Open() || len(doc) != 1 || doc["type"] != "Note" {
			t.Errorf("non-poll became a Question: %+v", doc)
		}
	}
	p := &model.Poll{Choices: []string{"Tea", "Coffee"}, Counts: []int64{0, 1}, Voters: 1}
	if !p.Open() {
		t.Fatal("open-ended poll rejected")
	}
	now := time.Now().UTC()
	for _, deadline := range []time.Time{{}, now.Add(-time.Hour), now, now.Add(time.Hour)} {
		p.EndsAt = &deadline
		doc := map[string]any{}
		addPollToObject(doc, p)
		open := deadline.After(now)
		if p.Open() != open || (doc["closed"] == nil) != open || !open && doc["closed"] != doc["endTime"] {
			t.Errorf("incorrect status at %v: %v", deadline, doc)
		}
		remote := decodePoll(encodePoll(doc))
		if remote == nil || remote.Open() != open || remote.Multiple || remote.Options[1].Votes == nil || *remote.Options[1].Votes != 1 {
			t.Errorf("deadline changed single-choice result: %+v", remote)
		}
	}
}
