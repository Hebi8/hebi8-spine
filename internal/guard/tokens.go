package guard

import (
	"unicode"
	"unicode/utf8"
)

// EstimateTokens computes deterministic 0-LLM token counts per doc 01 §III.1:
// - Han, Hiragana, Katakana, Hangul code points count as 1 token each.
// - All remaining code points accumulate their UTF-8 byte length b and count as (b + 3) / 4.
func EstimateTokens(s string) int {
	cjkTokens := 0
	otherBytes := 0
	for _, r := range s {
		if isCJKTokenRune(r) {
			cjkTokens++
		} else {
			otherBytes += utf8.RuneLen(r)
		}
	}
	return cjkTokens + (otherBytes+3)/4
}

func isCJKTokenRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}
