package router

import "testing"

func TestNoteTitleReadsATimestampAsADate(t *testing.T) {
	for name, tc := range map[string]struct{ title, layout, want string }{
		"a timestamp to the second":         {"20000229123456", "2006年01月02日", "2000年02月29日 12:34"},
		"a timestamp to the minute":         {"200101010000", "Jan 02, 2006", "Jan 01, 2001 00:00"},
		"a format that carries the time":    {"20000229123456", "2006年01月02日 15:04", "2000年02月29日 12:34"},
		"a title in words":                  {"Garden diary", "2006年01月02日", "Garden diary"},
		"a title that opens with a year":    {"2000 年观察记录", "2006年01月02日", "2000 年观察记录"},
		"digits that are no date":           {"20010229123456", "2006年01月02日", "20010229123456"},
		"a number of another length":        {"1234567890123", "2006年01月02日", "1234567890123"},
		"a year alone":                      {"2026", "2006年01月02日", "2026"},
		"an empty title":                    {"", "2006年01月02日", ""},
		"a timestamp with words around it":  {"20000229123456 notes", "2006年01月02日", "20000229123456 notes"},
		"full-width digits are not a stamp": {"２００００２２９１２３４５６", "2006年01月02日", "２００００２２９１２３４５６"},
	} {
		if got := noteTitle(tc.title, false, tc.layout); got != tc.title {
			t.Errorf("%s: changed explicit title %q to %q", name, tc.title, got)
		}
		if got := noteTitle(tc.title, true, tc.layout); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
