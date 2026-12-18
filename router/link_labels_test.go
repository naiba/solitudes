package router

import (
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/pkg/usercontent"
)

func TestReadableURLLabelsPreserveDestinations(t *testing.T) {
	const raw = "https://www.xn--fiqs8s.com/abcdefghijklmnopqrstuvwxyz0123456789?x=1&y=2"
	const label = "中国.com/abcdefghijklmnopqrstuvwxyz0123…"
	for name, tc := range map[string]struct{ markup, href string }{
		"article":             {mdRender("", raw), raw},
		"empty label":         {mdRender("", "[]("+raw+")"), raw},
		"profile":             {usercontent.IntroductionHTML(raw, nil), raw},
		"summary":             {string(bioSummary(raw)), externalLink(raw)},
		"comment":             {string(commentHTML(raw, true)), externalLink(raw)},
		"empty comment label": {string(commentHTML("[]("+raw+")", true)), externalLink(raw)},
		"timeline":            {string(remoteContentHTML("<a href='" + raw + "'>" + raw + "</a>")), externalLink(raw)},
	} {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(tc.markup))
		if err != nil {
			t.Fatal(err)
		}
		a := doc.Find("a")
		if a.Length() != 1 || a.Text() != label || a.AttrOr("href", "") != tc.href {
			t.Errorf("%s: %s", name, tc.markup)
		}
	}
	if got := profileLinkLabel(raw); got != label {
		t.Errorf("profile link %q", got)
	}
}

func TestReadableURLLabelsOnlyAffectPresentation(t *testing.T) {
	const dest = "https://www.xn--fiqs8s.com/path?"
	stored := usercontent.RemoteHTML("<a href='"+dest+"'>"+dest+"</a>", nil)
	if !strings.Contains(stored, ">"+dest+"</a>") {
		t.Errorf("stored remote link lost original text: %s", stored)
	}
	for raw, want := range map[string]string{dest: "中国.com/path?", "https://[2001:db8::1]:8080/": "[2001:db8::1]:8080", "mailto:user@example.org": "mailto:user@example.org"} {
		if got := usercontent.ReadableLinkText(raw); got != want {
			t.Errorf("label %q = %q, want %q", raw, got, want)
		}
	}
	const markup = "[**读这里**](" + dest + ") [](https://example.org/%3Cem%3E)"
	for _, rendered := range []string{mdRender("", markup), usercontent.IntroductionHTML(markup, nil), usercontent.CommentHTML(markup, nil)} {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(rendered))
		if err != nil {
			t.Fatal(err)
		}
		links := doc.Find("a")
		if links.Length() != 2 || links.First().Find("strong").Text() != "读这里" || links.First().AttrOr("href", "") != dest || links.Last().Text() != "example.org/<em>" || links.Last().Children().Length() != 0 {
			t.Errorf("anchor formatting or escaping changed: %s", rendered)
		}
	}
}
