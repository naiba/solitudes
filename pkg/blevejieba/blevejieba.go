package blevejieba

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/blevesearch/bleve/v2/analysis"
	"github.com/blevesearch/bleve/v2/registry"
	"github.com/liuzl/gocc"
	"github.com/yanyiwu/gojieba"
)

var goccI *gocc.OpenCC

func init() {
	var err error
	goccI, err = gocc.New("t2s")
	if err != nil {
		panic(err)
	}
	registry.RegisterAnalyzer("jieba", analyzerConstructor)
	registry.RegisterTokenizer("jieba", tokenizerConstructor)
	fmt.Println("[bleve-jieba] inited")
}

// JiebaTokenizer ..
type JiebaTokenizer struct {
	jieba        *gojieba.Jieba
	useHmm       bool
	tokenizeMode gojieba.TokenizeMode
}

// CleanText folds a token for the index: lower case, and Traditional
// Chinese to Simplified. OpenCC only changes Chinese characters, so ASCII
// tokens (English words, numbers, spaces, punctuation: most tokens of most
// posts) skip it. Run on every token, the conversion made searching, which
// re-indexes its candidate posts to highlight them, take over 200 ms and
// allocate over 100 MB per request.
func CleanText(text string) string {
	text = strings.ToLower(text)
	if isASCII(text) {
		return text
	}
	textNew, err := goccI.Convert(text)
	if err != nil {
		return text
	}
	return textNew
}

func isASCII(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// Tokenize ..
func (s *JiebaTokenizer) Tokenize(sentence []byte) analysis.TokenStream {
	result := make(analysis.TokenStream, 0)
	words := s.jieba.Tokenize(string(sentence), s.tokenizeMode, s.useHmm)
	for pos, word := range words {
		// Jieba returns spaces and punctuation as words of their own. Kept,
		// a query with a space in it matched every document with one, and
		// a search went through hundreds of posts that only shared a
		// space with it. Positions stay those of all words, so phrases
		// line up in the index and the query alike.
		if !hasWordCharacter(word.Str) {
			continue
		}
		token := analysis.Token{
			Start:    word.Start,
			End:      word.End,
			Position: pos + 1,
			Term:     []byte(CleanText(word.Str)),
			Type:     analysis.Ideographic,
		}
		result = append(result, &token)
	}
	return result
}

func hasWordCharacter(word string) bool {
	for _, r := range word {
		if isWordCharacter(r) {
			return true
		}
	}
	return false
}

func isWordCharacter(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

func tokenizerConstructor(config map[string]interface{}, cache *registry.Cache) (analysis.Tokenizer, error) {
	useHmm, ok := config["useHmm"].(bool)
	if !ok {
		return nil, errors.New("must specify useHmm")
	}
	tokenizeMode, ok := config["tokenizeMode"].(float64)
	if !ok {
		return nil, errors.New("must specify tokenizeMode")
	}
	tokenizer := &JiebaTokenizer{
		jieba:        gojieba.NewJieba(),
		useHmm:       useHmm,
		tokenizeMode: gojieba.TokenizeMode(tokenizeMode),
	}
	return tokenizer, nil
}

func analyzerConstructor(config map[string]interface{}, cache *registry.Cache) (analysis.Analyzer, error) {
	tokenizerName, ok := config["tokenizer"].(string)
	if !ok {
		return nil, errors.New("must specify tokenizer")
	}
	tokenizer, err := cache.TokenizerNamed(tokenizerName)
	if err != nil {
		return nil, err
	}
	jbtk, ok := tokenizer.(*JiebaTokenizer)
	if !ok {
		return nil, errors.New("tokenizer must be of type jieba")
	}
	alz := &JiebaAnalyzer{
		Tokenizer: jbtk,
	}
	return alz, nil
}

// JiebaAnalyzer from analysis.DefaultAnalyzer
type JiebaAnalyzer struct {
	CharFilters  []analysis.CharFilter
	Tokenizer    *JiebaTokenizer
	TokenFilters []analysis.TokenFilter
}

func (a *JiebaAnalyzer) Analyze(input []byte) analysis.TokenStream {
	if a.CharFilters != nil {
		for _, cf := range a.CharFilters {
			input = cf.Filter(input)
		}
	}
	tokens := a.Tokenizer.Tokenize(input)
	if a.TokenFilters != nil {
		for _, tf := range a.TokenFilters {
			tokens = tf.Filter(tokens)
		}
	}
	return tokens
}

func (a *JiebaAnalyzer) Free() {
	if a.Tokenizer != nil {
		a.Tokenizer.jieba.Free()
	} else {
		panic("JiebaAnalyzer.Tokenizer is nil, this should not happen")
	}
}
