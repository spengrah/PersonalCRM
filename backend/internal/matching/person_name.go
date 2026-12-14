package matching

import (
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// NormalizePersonName is the one form in which research matching compares a
// submitted name with a stored one (MCP-023): Unicode NFKC, case folded,
// diacritics removed, punctuation replaced by spaces, and whitespace
// collapsed and trimmed. A name that normalizes to empty names no one.
func NormalizePersonName(name string) string {
	s := cases.Fold().String(norm.NFKC.String(name))
	stripMarks := transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	// best-effort: the chain fails only on input it cannot transform, and the name then keeps its marks.
	if folded, _, err := transform.String(stripMarks, s); err == nil {
		s = folded
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsPunct(r) {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}
