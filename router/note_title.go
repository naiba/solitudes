package router

import (
	"strings"
	"time"
)

// noteTitle returns the title to print for an article. A note ("Topic")
// published without a title is stored under its timestamp, the same value as
// its slug (see publish). Printed as stored it headed its page
// "20261114040103"; it is read back as the date it stands for, in the
// reader's date format. Any other title is returned unchanged.
//
// The title alone decides: lists and feeds carry a title but not always the
// tags or the slug, and no author titles a piece with fourteen digits that
// happen to be a valid moment.
func noteTitle(title, dateLayout string) string {
	layout := ""
	switch len(title) {
	case len("20060102150405"):
		layout = "20060102150405"
	case len("200601021504"):
		layout = "200601021504"
	default:
		return title
	}
	for _, digit := range []byte(title) {
		if digit < '0' || digit > '9' {
			return title
		}
	}
	moment, err := time.Parse(layout, title)
	if err != nil {
		return title
	}
	// A catalog's date format may already carry the time of day.
	if strings.Contains(dateLayout, "15") || strings.Contains(dateLayout, "03") {
		return moment.Format(dateLayout)
	}
	return moment.Format(dateLayout + " 15:04")
}
