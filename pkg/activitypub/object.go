package activitypub

import (
	"strings"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
)

// Object is a decoded ActivityStreams document. Properties may hold a
// string, an embedded object or a list of either; the helpers below read
// them in every form servers actually send.
type Object map[string]any

// ID returns the id of a property that is either an id string or an object.
func ID(value any) string {
	switch typed := value.(type) {
	case Object: // Locally built activities must have the same keys after JSON decoding.
		return ID(map[string]any(typed))
	case []string:
		if len(typed) > 0 {
			return typed[0]
		}
	case string:
		return typed
	case map[string]any:
		if id, ok := typed["id"].(string); ok {
			return id
		}
		if href, ok := typed["href"].(string); ok {
			return href
		}
	case []any:
		if len(typed) > 0 {
			return ID(typed[0])
		}
	}
	return ""
}

// IDs returns the ids of a property holding one value or a list.
func IDs(value any) []string {
	if ids, ok := value.([]string); ok {
		return append([]string(nil), ids...)
	}
	list, ok := value.([]any)
	if !ok {
		if id := ID(value); id != "" {
			return []string{id}
		}
		return nil
	}
	var ids []string
	for _, item := range list {
		if id := ID(item); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// String returns a string property, or "" when it is absent.
func (o Object) String(name string) string {
	value, _ := o[name].(string)
	return value
}

// Embedded returns a property as an object when it is embedded, or nil when
// it is only an id.
func (o Object) Embedded(name string) Object {
	if value, ok := o[name].(Object); ok {
		return value
	}
	if value, ok := o[name].(map[string]any); ok {
		return Object(value)
	}
	return nil
}

// Type returns the first type of the object.
func (o Object) Type() string {
	switch typed := o["type"].(type) {
	case string:
		return typed
	case []any:
		if len(typed) > 0 {
			value, _ := typed[0].(string)
			return value
		}
	}
	return ""
}

// HasAudience distinguishes an omitted address on a partial edit from
// an explicit restriction, including blind recipients and empty lists.
func (o Object) HasAudience() bool {
	for _, field := range []string{"to", "cc", "audience", "bto", "bcc"} {
		if _, ok := o[field]; ok {
			return true
		}
	}
	return false
}

// IsPublic reports whether the object is addressed to everyone, in any of
// the spellings of the public collection.
func (o Object) IsPublic() bool {
	for _, field := range []string{"to", "cc", "audience"} {
		for _, audience := range IDs(o[field]) {
			if audience == PublicAudience || audience == "as:Public" || audience == "Public" {
				return true
			}
		}
	}
	return false
}

// HTMLToText turns the HTML content of a remote post into plain text that is
// safe to print escaped: paragraphs become blank lines, line breaks stay,
// links keep their visible text. Nothing of the markup survives.
func HTMLToText(html string, limit int) string {
	document, err := goquery.NewDocumentFromReader(strings.NewReader("<div>" + html + "</div>"))
	if err != nil {
		return ""
	}
	document.Find("script, style").Remove()
	document.Find("br").ReplaceWithHtml("\n")
	document.Find("p, li, blockquote, pre, h1, h2, h3, h4, h5, h6").Each(func(_ int, block *goquery.Selection) {
		block.AppendHtml("\n\n")
	})
	var lines []string
	for _, line := range strings.Split(document.Text(), "\n") {
		lines = append(lines, strings.Join(strings.Fields(line), " "))
	}
	text := strings.TrimSpace(strings.Join(lines, "\n"))
	for strings.Contains(text, "\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
	}
	if utf8.RuneCountInString(text) > limit {
		text = string([]rune(text)[:limit-1]) + "…"
	}
	return text
}

// DeliveryKey is how the delivery queue keys an activity: its name (its
// type and its object's type, as "Create Note") and the object it is
// about. An Undo is about what the activity it withdraws is about (the
// post liked or boosted, the account followed), as that activity is.
// The queue and the migration of the rows queued before these keys were
// stored both use it, so they agree.
func DeliveryKey(activity map[string]any) (name, objectID string) {
	kind, _ := activity["type"].(string)
	name = kind
	objectID = ID(activity["object"])
	if object := Object(activity).Embedded("object"); object != nil {
		objectType, _ := object["type"].(string)
		if objectType != "" {
			name = kind + " " + objectType
		}
		if kind == "Undo" && objectType != "" {
			objectID = ID(object["object"])
		}
	}
	return name, objectID
}
