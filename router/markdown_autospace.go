package router

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/88250/lute/ast"
	"github.com/88250/lute/editor"
	luteHtml "github.com/88250/lute/html"
	"golang.org/x/text/width"
)

// renderAutoSpacedText renders a text node as Lute's HTML renderer does
// with AutoSpace on and FixTermTypo off (render.HtmlRenderer.renderText),
// in linear time. Lute's render.Space0 builds its result one rune at a
// time with string concatenation, copying the text so far for every rune:
// a paragraph of a few thousand characters allocated megabytes, and the
// RSS and Atom feeds of long articles over 60 MB per request. The output
// is the same rune for rune (TestAutoSpaceMatchesLute).
func renderAutoSpacedText(n *ast.Node, entering bool) (string, ast.WalkStatus) {
	if !entering {
		return "", ast.WalkContinue
	}
	return string(luteHtml.EscapeHTML([]byte(autoSpace(string(n.Tokens))))), ast.WalkContinue
}

// autoSpace puts a space between CJK and Latin text, exactly as
// render.Space0 of Lute v1.7.8 does, including its quirks: a Han character
// followed by "ing" is kept as is, and a variation selector after a text
// that starts with a digit gets no space.
func autoSpace(text string) string {
	runes := []rune(text)
	length := len(runes)
	var out strings.Builder
	out.Grow(len(text) + len(text)/8)
	for i := 0; i < length; {
		r := runes[i]
		if i < length-3 && 'i' == runes[i+1] && 'n' == runes[i+2] && 'g' == runes[i+3] && unicode.Is(unicode.Han, r) {
			out.WriteRune(r)
			out.WriteString("ing")
			i += 4
			continue
		}
		// String does not copy: the comparisons below cost no more than
		// Lute's on its accumulated string.
		if prefix := out.String(); prefix != "" && !("1" <= prefix && "9" >= prefix && 65039 == r) {
			last, _ := utf8.DecodeLastRuneInString(prefix)
			if autoSpaceBetween(last, r) {
				out.WriteByte(' ')
			}
		}
		out.WriteRune(r)
		i++
	}
	return out.String()
}

// autoSpaceBetween is render.allowSpace of Lute v1.7.8.
func autoSpaceBetween(current, next rune) bool {
	if unicode.IsSpace(current) || unicode.IsSpace(next) || editor.CaretRune == current || editor.CaretRune == next ||
		!unicode.IsPrint(current) || !unicode.IsPrint(next) {
		return false
	}
	currentIsCJK := autoSpaceCJK(current)
	nextIsPunct := ('%' != next && '@' != next && (unicode.IsPunct(next) || '~' == next || '=' == next || '#' == next)) || autoSpaceFullWidth(next)
	if currentIsCJK && nextIsPunct {
		return false
	}
	currentIsPunct := ('%' != current && '@' != current && (unicode.IsPunct(current) || '~' == current || '=' == current || '#' == current)) || autoSpaceFullWidth(current)
	nextIsCJK := autoSpaceCJK(next)
	if nextIsCJK && currentIsPunct {
		return false
	}
	return currentIsCJK != nextIsCJK
}

func autoSpaceCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Lm, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

func autoSpaceFullWidth(r rune) bool {
	kind := width.LookupRune(r).Kind()
	return kind == width.EastAsianWide || kind == width.EastAsianFullwidth
}
