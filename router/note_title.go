package router

import (
	"strings"
	"time"
)

// Only format timestamps generated for untitled short posts. The title and
// URL can both be numeric by choice, and the URL can change independently.
func noteTitle(title string, generated bool, dateLayout string) string {
	if !generated {
		return title
	}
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
