package router

import (
	"strings"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

func TestCommentExcerptMentionBoundaries(t *testing.T) {
	profiles := map[string]model.CommentMention{
		"@reader":              {Name: "小满"},
		"@rain@social.example": {Name: "@听雨"},
		"@writer":              {Name: `<b> & "@reader"`},
		"@long":                {Name: strings.Repeat("长", 300)},
	}
	const local = `<span class="excerpt-mention" title="@reader">@小满</span>`
	const remote = `<span class="excerpt-mention" title="@rain@social.example">@听雨</span>`
	for _, tc := range []struct {
		name, content string
		markdown      bool
		limit         int
		want          string
	}{
		{"empty", "", true, 0, ""},
		{"unknown", "@missing", false, 0, "@missing"},
		{"addresses", "a@reader https://example.org/@reader @reader@ @reader.xyz @reader@invalid", false, 0, "a@reader https://example.org/@reader @reader@ @reader.xyz @reader@invalid"},
		{"prose", "谢谢@reader，和 @rain@social.example！", true, 0, "谢谢" + local + "，和 " + remote + "！"},
		{"literal", "@reader `@reader` [@reader](https://example.org) ![@reader](https://example.org/p.png)", true, 0, local + " @reader @reader 🖼 @reader"},
		{"case", "@READER", true, 0, strings.Replace(local, "@reader", "@READER", 1)},
		{"escaped", "@writer", false, 0, `<span class="excerpt-mention" title="@writer">@&lt;b&gt; &amp; &#34;@reader&#34;</span>`},
		{"one rune", "@reader", false, 1, "…"},
		{"exact", "@reader", false, 3, local},
		{"within name", "@long", false, 5, `<span class="excerpt-mention" title="@long">@长长长</span>…`},
		{"last rune", "看 @reader!", false, 5, `看 <span class="excerpt-mention" title="@reader">@小</span>…`},
		{"before name", "看 @reader", false, 3, "看…"},
		{"after name", "@reader 好", true, 4, local + "…"},
		{"between names", "@reader @rain@social.example", false, 5, local + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := string(commentExcerpt(tc.content, tc.markdown, "activitypub", "", tc.limit, profiles)); got != tc.want {
				t.Errorf("excerpt = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCommentSummaryText(t *testing.T) {
	const content = "**@reader**\n\n`@reader` [@reader](https://example.org) @writer"
	profiles := map[string]model.CommentMention{"@reader": {Name: "小满"}, "@writer": {Name: "  "}}
	if got := commentSummaryText(content, true, profiles); got != "@小满 @reader @reader @writer" {
		t.Errorf("summary = %q", got)
	}
	if got := commentSummaryText(content, true, nil); got != "@reader @reader @reader @writer" {
		t.Errorf("summary without targets = %q", got)
	}
}
