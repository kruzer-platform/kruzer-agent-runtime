package sandbox

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

func TestTranscript(t *testing.T) {
	line := func(i int) []byte {
		return []byte(`{"n":` + strconv.Itoa(i) + `,"x":"` + strings.Repeat("x", 80) + `"}`)
	}
	tr := &transcript{limit: noteRoom + 2000}
	for i := range 100 {
		tr.add(line(i))
	}
	got := strings.Split(strings.TrimSuffix(string(tr.body()), "\n"), "\n")
	if len(tr.body()) > tr.limit {
		t.Errorf("%d bytes", len(tr.body()))
	}
	if got[0] != string(line(0)) || got[len(got)-1] != string(line(99)) {
		t.Errorf("the start or the end is missing:\n%s\n%s", got[0], got[len(got)-1])
	}
	note := `{"droppedLines":` + strconv.Itoa(100-(len(got)-1)) + `,"type":"kruzer_cut"}`
	if strings.Count(string(tr.body()), note) != 1 {
		t.Errorf("no %s in:\n%s", note, tr.body())
	}

	short := newTranscript()
	short.add([]byte("{\"a\":1}\r\n"))
	short.add([]byte("plain \"text\" \xff"))
	short.add([]byte(" "))
	if want := "{\"a\":1}\n{\"text\":\"plain \\\"text\\\" \uFFFD\",\"type\":\"kruzer_text\"}\n"; string(short.body()) != want {
		t.Errorf("got %s", short.body())
	}
	if len(newTranscript().body()) != 0 {
		t.Error("nothing is something")
	}
	// A line that is larger than its half is dropped, and does not take the others with it.
	big := &transcript{limit: noteRoom + 200}
	big.add([]byte(`{"a":1}`))
	big.add([]byte(`{"y":"` + strings.Repeat("y", 60) + `"}`))
	big.add([]byte(`{"z":"` + strings.Repeat("z", 60) + `"}`)) // the first one in the tail
	big.add([]byte(`{"b":"` + strings.Repeat("x", 500) + `"}`))
	big.add([]byte(`{"c":1}`))
	if got := string(big.body()); !strings.Contains(got, `{"a":1}`) || !strings.Contains(got, `{"c":1}`) || !strings.Contains(got, "zzz") || strings.Contains(got, `"b"`) {
		t.Errorf("got %s", got)
	}
}

func TestLines(t *testing.T) {
	var got []string
	skipped := 0
	l := &lines{max: 5, use: func(b []byte) { got = append(got, string(b)) }, overlong: func() { skipped++ }}
	for _, part := range []string{"ab", "c\nde", "f\n\n123", "456", "789\nxy"} {
		if n, err := l.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatal(n, err)
		}
	}
	l.end()
	if strings.Join(got, "|") != "abc|def|xy" || skipped != 1 {
		t.Errorf("got %q, %d skipped", got, skipped)
	}
}

func TestClean(t *testing.T) {
	for _, tc := range []struct {
		in    string
		limit int
		want  string
	}{
		{" a\x00b \n", 10, "ab"}, {"a\xffb", 10, "a\uFFFDb"}, {"🙂🙂🙂", 3, "🙂🙂🙂"}, {"🙂🙂🙂🙂", 3, "🙂🙂…"}, {"abcd", -1, "abcd"},
	} {
		if got := clean(tc.in, tc.limit); got != tc.want {
			t.Errorf("clean(%q, %d) = %q", tc.in, tc.limit, got)
		}
	}
}

// TestAnswerSchema: the schema for the model accepts what the contract accepts, no more.
func TestAnswerSchema(t *testing.T) {
	long := strings.Repeat("x", contract.MaxSummaryChars+1)
	for _, tc := range []struct {
		output contract.Output
		answer string
		valid  bool
	}{
		{contract.OutputPatch, `{"status":"completed","summary":"x"}`, true},
		{contract.OutputPatch, `{"status":"question","summary":"x","question":"y"}`, true},
		{contract.OutputPatch, `{"status":"completed"}`, false},
		{contract.OutputPatch, `{"status":"failed","summary":"x"}`, false},
		{contract.OutputPatch, `{"status":"completed","summary":"` + long + `"}`, false},
		{contract.OutputPatch, `{"status":"completed","summary":"x","review":{"summary":"x","comments":[]}}`, false},
		{contract.OutputReview, `{"status":"completed","summary":"x","review":{"summary":"x","comments":[]}}`, true},
		{contract.OutputReview, `{"status":"completed","summary":"x","review":{"summary":"x"}}`, false},
		{contract.OutputReview, `{"status":"completed","summary":"x","review":{"summary":"x","comments":[{"path":"a","line":1,"severity":"nit","body":"x"}]}}`, true},
		{contract.OutputReview, `{"status":"completed","summary":"x","review":{"summary":"x","comments":[{"path":"a","line":0,"severity":"nit","body":"x"}]}}`, false},
		{contract.OutputReview, `{"status":"completed","summary":"x","review":{"summary":"x","comments":[{"path":"a","line":1,"severity":"bad","body":"x"}]}}`, false},
	} {
		text, err := answerSchema(tc.output)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		c := jsonschema.NewCompiler()
		if err := c.AddResource("answer.json", doc); err != nil {
			t.Fatal(err)
		}
		schema, err := c.Compile("answer.json")
		if err != nil {
			t.Fatal(err)
		}
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(tc.answer))
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(value); (err == nil) != tc.valid {
			t.Errorf("%s %.80s: %v", tc.output, tc.answer, err)
		}
	}
}

func TestLinkCaches(t *testing.T) {
	from, home := t.TempDir(), t.TempDir()
	files := map[string]string{
		"mod/github.com/!foo/bar@v1.0.0/a.go":           "package bar",
		"mod/github.com/!foo/bar@v1.0.0/sub/b.go":       "package sub",
		"mod/cache/download/github.com/x/@v/v1.0.0.mod": "module x",
		"build/00/00aa-a":                               "index",
		"build/00/00bb-d":                               "output",
		"build/01/01cc-d/tool":                          "binary",
		"build/trim.txt":                                "1",
		"golangci-lint/00/00aa-a":                       "index",
		"golangci-lint/trim.txt":                        "1",
	}
	for name, text := range files {
		path := filepath.Join(from, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, path, text)
	}
	now := time.Unix(1_767_009_600, 0)
	if err := linkCaches(from, home, now); err != nil {
		t.Fatal(err)
	}
	at := map[string]string{"mod": "go/pkg/mod", "build": ".cache/go-build", "golangci-lint": ".cache/golangci-lint"}
	for name, text := range files {
		top, rest, _ := strings.Cut(name, "/")
		got, err := os.ReadFile(filepath.Join(home, at[top], rest)) // #nosec G304 -- the test's folder
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "trim.txt") {
			text = "1767009600"
		}
		if string(got) != text {
			t.Errorf("%s has %q", name, got)
		}
	}
	for path, isLink := range map[string]bool{
		"go/pkg/mod/github.com/!foo/bar@v1.0.0":                true,  // the module, and
		"go/pkg/mod/github.com/!foo/bar@v1.0.0/a.go":           false, // not its files
		"go/pkg/mod/github.com/!foo":                           false, // Go adds modules here
		"go/pkg/mod/cache/download/github.com/x/@v":            false,
		"go/pkg/mod/cache/download/github.com/x/@v/v1.0.0.mod": false,
		".cache/go-build/00/00aa-a":                            false,
		".cache/go-build/00/00bb-d":                            true,
		".cache/go-build/01/01cc-d":                            true,
		".cache/go-build/trim.txt":                             false,
	} {
		info, err := os.Lstat(filepath.Join(home, path))
		if err != nil {
			t.Error(err)
			continue
		}
		if (info.Mode()&os.ModeSymlink != 0) != isLink {
			t.Errorf("%s: %s", path, info.Mode())
		}
	}
	// The image's own files did not change.
	if got, err := os.ReadFile(filepath.Join(from, "build", "trim.txt")); err != nil || !bytes.Equal(got, []byte("1")) { // #nosec G304 -- the test's folder
		t.Errorf("trim.txt: %q %v", got, err)
	}
	if err := linkCaches(filepath.Join(from, "none"), t.TempDir(), now); err == nil {
		t.Error("missing caches are not reported")
	}
}
