package publish

import (
	"strings"
	"testing"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

func TestTitle(t *testing.T) {
	t.Parallel()
	for summary, want := range map[string]string{
		"feat: say hello\n\nMore":                "feat: say hello",
		"\n \u202e\u200b\nSecond":                "Second",
		"":                                       "Changes of an agent",
		"x [skip ci] [ci skip] [skip actions]":   "x (skip ci) (ci skip) (skip actions)",
		"Fixes #12, thanks @juank":               "Fixes 12, thanks juank",
		"closes https://github.com/o/r/issues/3": "closes https github.com/o/r/issues/3",
		"fixes https:@//github.com/o/r/issues/3": "fixes https: //github.com/o/r/issues/3",
		"corrige\u00a0el error":                  "corrige el error",
		"Fixes GH-12 and gh-3":                   "Fixes GH 12 and gh 3",
		"\u3164\u2800\nx\U000e0101y":             "xy",
		"tab\tand \x1b[31mred":                   "tab and (31mred",
		strings.Repeat("é", 100):                 strings.Repeat("é", 71) + "…",
	} {
		if got := title(summary); got != want {
			t.Errorf("%q: %q, want %q", summary, got, want)
		}
	}
}

// Nothing in the texts gets out of its block.
func TestBody(t *testing.T) {
	t.Parallel()
	got := body(runs.Run{ID: "id", Agent: "create", Request: "a\n```\n@somebody"}, "x ````` y\n~~~\n")
	if !strings.Contains(got, "\n````text\na\n```\n@somebody\n````\n") || !strings.Contains(got, "\n``````text\nx ````` y\n~~~\n``````\n") {
		t.Error(got)
	}
	// Nor counts in main, if the repo makes it the message of the commit.
	got = body(runs.Run{}, "a[0] [Skip CI]\nskip-checks: true\nCloses #5, o/r#6, GH-7 and https://github.com/o/r/issues/8")
	if !strings.Contains(got, "\na[0] (Skip CI)\nskip-checks true\nCloses # 5, o/r# 6, GH 7 and https://github.com/o/r/issues/ 8\n") {
		t.Error(got)
	}
}
