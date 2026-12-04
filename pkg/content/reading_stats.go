package content

import (
	"crypto/sha256"
	"math"
	"strings"
	"sync"
	"unicode"

	"github.com/88250/lute"
	"github.com/88250/lute/ast"
	luteHTML "github.com/88250/lute/html"
	"github.com/88250/lute/parse"
)

// Reading speeds used for the estimate: Chinese, Japanese and Korean are read
// by the glyph, Latin scripts by the word.
const (
	glyphsPerMinute = 400
	wordsPerMinute  = 230
)

const readingStatsCacheCapacity = 512

type readingStats struct{ words, minutes int }

// Bounded by clearing: the values are two integers per content hash, so a
// full reset is cheaper than tracking recency.
var readingStatsCache = struct {
	sync.Mutex
	entries map[[32]byte]readingStats
}{entries: make(map[[32]byte]readingStats)}

// ReadingStats reports how much there is to read: the number of words (a
// Chinese, Japanese or Korean glyph counts as one) and the minutes it takes.
// Headings count; code blocks, images and raw HTML do not.
//
// It always measures the public form of the text. A restricted fragment must
// not change the figure an anonymous reader is shown, or the count would tell
// them how much is being withheld.
func ReadingStats(markdown string) (words, minutes int) {
	key := sha256.Sum256([]byte(markdown))
	readingStatsCache.Lock()
	cached, ok := readingStatsCache.entries[key]
	readingStatsCache.Unlock()
	if ok {
		return cached.words, cached.minutes
	}
	stats := measureReading(markdown)
	readingStatsCache.Lock()
	if len(readingStatsCache.entries) >= readingStatsCacheCapacity {
		readingStatsCache.entries = make(map[[32]byte]readingStats)
	}
	readingStatsCache.entries[key] = stats
	readingStatsCache.Unlock()
	return stats.words, stats.minutes
}

func measureReading(markdown string) readingStats {
	engine := lute.New()
	tree := parse.Parse("", []byte(Public(markdown)), engine.ParseOptions)
	var text strings.Builder
	ast.Walk(tree.Root, func(n *ast.Node, entering bool) ast.WalkStatus {
		if !entering {
			if n.IsBlock() {
				text.WriteByte(' ')
			}
			return ast.WalkContinue
		}
		switch n.Type {
		case ast.NodeCodeBlock, ast.NodeImage, ast.NodeHTMLBlock, ast.NodeLinkRefDefBlock:
			return ast.WalkSkipChildren
		case ast.NodeText, ast.NodeLinkText, ast.NodeCodeSpanContent, ast.NodeHTMLEntity, ast.NodeBackslashContent:
			text.WriteString(luteHTML.UnescapeString(string(n.Tokens)))
		case ast.NodeSoftBreak, ast.NodeHardBreak:
			text.WriteByte(' ')
		}
		return ast.WalkContinue
	})

	glyphs, latin, inWord := 0, 0, false
	for _, r := range text.String() {
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul):
			glyphs++
			inWord = false
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if !inWord {
				latin++
				inWord = true
			}
		default:
			inWord = false
		}
	}
	if glyphs+latin == 0 {
		return readingStats{}
	}
	minutes := int(math.Ceil(float64(glyphs)/glyphsPerMinute + float64(latin)/wordsPerMinute))
	return readingStats{words: glyphs + latin, minutes: max(minutes, 1)}
}
