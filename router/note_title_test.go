package router

import "testing"

// A note published without a title is stored under its timestamp. Shown as
// it is stored, a page was headed "20261114040103" and the reader circle
// announced that someone "published 20261114040103".
func TestNoteTitleReadsATimestampAsADate(t *testing.T) {
	for name, tc := range map[string]struct{ title, layout, want string }{
		"a timestamp to the second":         {"20261114040103", "2006年01月02日", "2026年11月14日 04:01"},
		"a timestamp to the minute":         {"202512250223", "Jan 02, 2006", "Dec 25, 2025 02:23"},
		"a format that carries the time":    {"20261114040103", "2006年01月02日 15:04", "2026年11月14日 04:01"},
		"a title in words":                  {"Vibe coding", "2006年01月02日", "Vibe coding"},
		"a title that opens with a year":    {"2025 年终总结", "2006年01月02日", "2025 年终总结"},
		"digits that are no date":           {"20261399040103", "2006年01月02日", "20261399040103"},
		"a number of another length":        {"1234567890123", "2006年01月02日", "1234567890123"},
		"a year alone":                      {"2026", "2006年01月02日", "2026"},
		"an empty title":                    {"", "2006年01月02日", ""},
		"a timestamp with words around it":  {"20261114040103 notes", "2006年01月02日", "20261114040103 notes"},
		"full-width digits are not a stamp": {"２０２６１１１４０４０１０３", "2006年01月02日", "２０２６１１１４０４０１０３"},
	} {
		if got := noteTitle(tc.title, tc.layout); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
