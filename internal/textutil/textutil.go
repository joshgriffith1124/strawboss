// Package textutil provides small text helpers shared across the harnesses.
package textutil

import "unicode/utf8"

// Trunc returns s unchanged when it fits within maxBytes. Otherwise it cuts s
// to the longest prefix of at most maxBytes bytes that ends on a rune boundary
// and appends "…". maxBytes is a byte budget, not a rune budget, but the cut
// never splits a multi-byte UTF-8 character, so the result stays valid UTF-8
// whenever s is valid.
func Trunc(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
