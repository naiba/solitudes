package pagination

import "testing"

func TestParsePageBounds(t *testing.T) {
	for _, raw := range []string{"-1", "0", "1001", "99999999999999999999", "1.5", "abc"} {
		if _, err := Parse(raw); err == nil {
			t.Errorf("accepted page %q", raw)
		}
	}
	for _, raw := range []string{"", "1", "2", "1000"} {
		if _, err := Parse(raw); err != nil {
			t.Errorf("rejected page %q: %v", raw, err)
		}
	}
}

func TestPagingRejectsUnsafeBoundsBeforeQuery(t *testing.T) {
	for _, input := range []Param{{Page: -1}, {Page: MaxPage + 1}, {Limit: -1}, {Limit: 101}} {
		if _, err := Paging(&input, nil); err == nil {
			t.Errorf("accepted %+v", input)
		}
	}
}

func TestNewPaginatorForRankedWindows(t *testing.T) {
	for _, tc := range []struct {
		page, total, pages, prev, next int
	}{
		{1, 0, 1, 1, 1},
		{1, 20, 1, 1, 1},
		{2, 41, 3, 1, 3},
		{3, 41, 3, 2, 3},
		{MaxPage, MaxPage*20 + 1, MaxPage + 1, MaxPage - 1, MaxPage},
	} {
		rows := []string{"visible"}
		pg := NewPaginator(tc.page, 20, tc.total, &rows)
		if pg.Records != &rows || pg.Page != tc.page || pg.Limit != 20 || pg.Offset != (tc.page-1)*20 || pg.TotalRecord != tc.total || pg.TotalPage != tc.pages || pg.PrevPage != tc.prev || pg.NextPage != tc.next {
			t.Errorf("page metadata %+v, want %+v", pg, tc)
		}
	}
}
