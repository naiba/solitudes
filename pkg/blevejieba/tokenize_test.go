package blevejieba

import (
	"testing"

	"github.com/yanyiwu/gojieba"
)

// Tokens are words: spaces and punctuation are left out, and the words keep
// their positions, so phrases match as before.
func TestTokenizeLeavesOutSpacesAndPunctuation(t *testing.T) {
	tokenizer := &JiebaTokenizer{jieba: gojieba.NewJieba(), useHmm: true, tokenizeMode: gojieba.SearchMode}
	defer tokenizer.jieba.Free()
	tokens := tokenizer.Tokenize([]byte("Slow web, 慢网络。 C++ 3.5"))
	var terms []string
	positions := map[string]int{}
	for _, token := range tokens {
		terms = append(terms, string(token.Term))
		positions[string(token.Term)] = token.Position
	}
	for _, term := range terms {
		hasWordCharacter := false
		for _, r := range term {
			if isWordCharacter(r) {
				hasWordCharacter = true
			}
		}
		if !hasWordCharacter {
			t.Fatalf("token %q is not a word: %q", term, terms)
		}
	}
	if positions["slow"] != 1 || positions["web"] != 3 {
		t.Fatalf("positions changed: %v", positions)
	}
	for _, want := range []string{"slow", "web", "网络", "c++", "3.5"} {
		if _, ok := positions[want]; !ok {
			t.Errorf("%q is missing from %q", want, terms)
		}
	}
}
