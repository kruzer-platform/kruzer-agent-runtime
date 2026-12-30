package visible

import "testing"

func TestText(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"Año 漢字 → ok\n\tx": "Año 漢字 → ok\n\tx",
		"e\u0301":          "e\u0301", // an accent of its own, as a Mac writes it
		"a\u202eb\u200bc\ufeff\x00\x1b\U000e0041": "abc",
		"a\u00a0b\u3000c\u202fd":                  "a b c d",
		"a\ufe01\U000e0101\u034f\u3164\u2800b":    "ab",
	} {
		if got := string(Text([]byte(text))); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}
