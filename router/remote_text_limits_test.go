package router

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestRemoteTextIsCutOnACharacterBoundary(t *testing.T) {
	useShortPostTestSite(t)
	author := &model.RemoteActor{ID: "https://social.example/users/lin", URL: "https://social.example/@lin"}
	// Each character takes three bytes; the limit falls inside one.
	content := "<p>" + strings.Repeat("中", maxRemotePostHTML/3+10) + "</p>"
	post, ok := readRemotePost(activitypub.Object{"id": "https://social.example/notes/1", "type": "Note", "attributedTo": author.ID,
		"content": content, "to": []any{activitypub.PublicAudience}}, author)
	if !ok {
		t.Fatal("the post was not read")
	}
	if !utf8.ValidString(post.Content) {
		t.Fatal("a long post was cut inside a character: PostgreSQL refuses to store it")
	}
	if cut := cutUTF8("ab中", 3); cut != "ab" {
		t.Fatalf("cutUTF8 = %q", cut)
	}
}

func TestPlainTextSourcesMentionOnlyTheTargetItself(t *testing.T) {
	const story = "https://example.test/story"
	for _, tc := range []struct {
		text, target string
		taken, want  bool
	}{
		{"", story, false, false}, {"See " + story + "-2 for more.", story, false, false},
		{"Read " + story + ".", story, false, true}, {"Read " + story + ".", story, true, false},
		{"Read " + story + ".", story + ".", true, true}, {story, story + ".", false, false},
		{"Read (" + story + "#c1)", story, true, true}, {"Read (" + story + ").", story, true, true},
		{story + "(2)", story, true, false}, {"(" + story + "(2)).", story + "(2)", true, true}, {story + "(a(b))", story + "(a(b))", true, true},
		{story + "?", story, true, true}, {story + "?!", story, true, true},
		{story + ".?", story, true, false}, {story + ".?", story + ".", true, true},
		{story + "?page=2?", story, false, false}, {story + "%3F?", story, false, false},
		{"Nothing here.", story, false, false},
	} {
		got, err := textMentions(tc.text, []string{tc.target}, func(paths []string) (bool, error) {
			if len(paths) != 1 || paths[0] != "/story." {
				t.Fatal(paths)
			}
			return tc.taken, nil
		})
		if err != nil || got != tc.want {
			t.Errorf("%q -> %s: %v %v", tc.text, tc.target, got, err)
		}
	}
	unavailable := errors.New("lookup unavailable")
	if found, err := textMentions(story+".", []string{story}, func([]string) (bool, error) { return false, unavailable }); found || !errors.Is(err, unavailable) {
		t.Fatal(found, err)
	}
}

func TestPlainBacklinkWithMultipleAddresses(t *testing.T) {
	const story = "https://example.test/story"
	const alias = "https://example.test/old-name"
	for _, tc := range []struct {
		text string
		want bool
	}{
		{story + "?copy=2 and " + alias + "%3F?", false},
		{story + "-other? or " + alias + "?", true},
		{story + ".? and " + alias + "?page=2?", false},
		{story + ".? and " + alias + "?!", true},
		{alias + "?! and " + story + ".?", true},
	} {
		found, err := textMentions(tc.text, []string{story, alias}, func(paths []string) (bool, error) {
			if len(paths) != 1 || paths[0] != "/story." {
				t.Fatalf("%q: unexpected longer article paths %v", tc.text, paths)
			}
			return true, nil
		})
		if err != nil || found != tc.want {
			t.Errorf("%q: found %t, want %t, error %v", tc.text, found, tc.want, err)
		}
	}
}

func TestPunctuationArticleBacklink(t *testing.T) {
	for _, target := range []string{"https://example.test/...", "https://example.test/%21"} {
		address := "https://example.test/...."
		if strings.HasSuffix(target, "%21") {
			address = "https://example.test/!."
		}
		checked := false
		got, err := textMentions(address, []string{target}, func(paths []string) (bool, error) {
			checked = true
			if len(paths) != 1 || paths[0] != strings.TrimPrefix(address, "https://example.test") {
				t.Fatal(paths)
			}
			return false, nil
		})
		if err != nil || !checked || !got {
			t.Error(target, checked, got, err)
		}
	}
}
