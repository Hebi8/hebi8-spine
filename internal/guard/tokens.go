package guard

import (
	"unicode"
	"unicode/utf8"
)

// TokenUnits stores the additive numerator 4*CJK + other UTF-8 bytes.
// Round only after combining all text, including its separators.
type TokenUnits int

func (u TokenUnits) Tokens() int { return int((u + 3) / 4) }

// MeasureTokens counts unrounded units so fragments can be combined exactly.
func MeasureTokens(s string) TokenUnits {
	var units TokenUnits
	for _, r := range s {
		switch {
		case r < utf8.RuneSelf:
			units++
		case isCJKTokenRune(r):
			units += 4
		default:
			units += TokenUnits(utf8.RuneLen(r))
		}
	}
	return units
}

// EstimateTokens counts each Han, Hiragana, Katakana and Hangul code point
// as one token, plus ceil(other UTF-8 bytes / 4) (doc 01 §III.1).
func EstimateTokens(s string) int { return MeasureTokens(s).Tokens() }

func isCJKTokenRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}
