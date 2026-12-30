// Package visible tells the text that a person sees from what only a program would read. An agent, or
// whoever writes to one, can hide instructions in the difference.
package visible

import "unicode"

// Rune says whether a person can see r, or the space it takes. A line break and a tab are not here.
func Rune(r rune) bool {
	return unicode.IsPrint(r) && r != '\u2800' && // a blank of braille
		!unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// Text returns a text without what is not seen. All the spaces become the ordinary one.
func Text(text []byte) []byte {
	out := make([]rune, 0, len(text))
	for _, r := range string(text) {
		if unicode.Is(unicode.Zs, r) {
			r = ' '
		}
		if r == '\n' || r == '\t' || Rune(r) {
			out = append(out, r)
		}
	}
	return []byte(string(out))
}
