package router

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestArticleMentionText(t *testing.T) {
	for _, tc := range []struct {
		body string
		want []string
	}{
		{"", nil},
		{"@3birds@social.example，收到吗？向 **@Alice@example.com** 打招呼。(@alice@EXAMPLE.com).", []string{"@3birds@social.example", "@alice@example.com"}},
		{"@robot_name@social.example.com:8443! @echo@bots.example.org?", []string{"@robot_name@social.example.com:8443", "@echo@bots.example.org"}},
		{"john@example.com hi@eve@example.com @@eve@example.com https://example.com/@eve@example.org /@eve@example.com @eve@example.org/path", nil},
		{"[ @eve@example.org ](https://example.com/) ![@eve@example.org](photo.png) <b title='@eve@example.org'>x</b> <!-- @eve@example.org -->", nil},
		{"<pre>@eve@example.org</pre><script>@eve@example.org</script><span hidden>@eve@example.org</span>", nil},
	} {
		obj := activitypub.Object{"content": articleMarkdown("", tc.body)}
		var handles []string
		linkArticleMentions(obj, func(h string) string { handles = append(handles, h); return "https://example.org/users/" + h })
		if !slices.Equal(handles, tc.want) || len(activitypub.IDs(obj["cc"])) != len(tc.want) {
			t.Errorf("%q: %v, want %v; HTML %s", tc.body, handles, tc.want, obj.String("content"))
		}
	}
	var text strings.Builder
	for i := range maxArticleMentions + 2 {
		fmt.Fprintf(&text, "@user%d@example.com ", i)
	}
	calls := 0
	obj := activitypub.Object{"content": text.String()}
	linkArticleMentions(obj, func(h string) string { calls++; return "" })
	if calls != maxArticleMentions || obj.String("content") != text.String() || obj["tag"] != nil {
		t.Fatalf("failed lookups: %d %+v", calls, obj)
	}
}
