package blevejieba

import (
	"math/rand"
	"strings"
	"testing"
)

// The ASCII shortcut folds tokens as the full conversion does.
func TestCleanTextSkipsOpenCCOnlyWhereItChangesNothing(t *testing.T) {
	fullConversion := func(text string) string {
		text = strings.ToLower(text)
		converted, err := goccI.Convert(text)
		if err != nil {
			return text
		}
		return converted
	}
	tokens := []string{"", " ", "Hello", "GO", "v1.2.3", "C++", "e-mail", "100%", "@user", "#tag", "a_b", "\t", "~=!?", "繁體中文", "簡體", "測試Test", "後台", "中文", "Ｇｏ", "café"}
	random := rand.New(rand.NewSource(1215))
	for i := 0; i < 5000; i++ {
		var token strings.Builder
		for n := random.Intn(12); n > 0; n-- {
			token.WriteByte(byte(random.Intn(128)))
		}
		tokens = append(tokens, token.String())
	}
	for _, token := range tokens {
		if got, want := CleanText(token), fullConversion(token); got != want {
			t.Fatalf("CleanText(%q) = %q, the full conversion gives %q", token, got, want)
		}
	}
	if CleanText("繁體") != "繁体" {
		t.Fatalf("Traditional Chinese is not folded: %q", CleanText("繁體"))
	}
}
