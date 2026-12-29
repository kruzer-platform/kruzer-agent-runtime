package contract

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// side is one of the two documents: its schema and its Go reader, which must agree.
type side struct {
	schema *jsonschema.Schema
	read   func([]byte) error
}

func sides(t *testing.T) map[string]side {
	t.Helper()
	compile := func(name string) *jsonschema.Schema {
		s, err := jsonschema.NewCompiler().Compile(filepath.Join("v1", name))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return map[string]side{
		"task": {compile("task.schema.json"), func(b []byte) error {
			_, err := ReadTask(bytes.NewReader(b))
			return err
		}},
		"result": {compile("result.schema.json"), func(b []byte) error {
			_, err := ReadResult(bytes.NewReader(b))
			return err
		}},
	}
}

func (s side) checkSchema(t *testing.T, data []byte) error {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return s.schema.Validate(doc)
}

func read(t *testing.T, elem ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{"v1", "examples"}, elem...)...))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func files(t *testing.T, name, group string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("v1", "examples", name, group, "*"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no %s examples of %s (%v)", group, name, err)
	}
	for i, p := range paths {
		paths[i] = filepath.Base(p)
	}
	return paths
}

func TestValidExamples(t *testing.T) {
	for name, s := range sides(t) {
		for _, file := range files(t, name, "valid") {
			t.Run(name+"/"+file, func(t *testing.T) {
				data := read(t, name, "valid", file)
				if err := s.checkSchema(t, data); err != nil {
					t.Errorf("schema: %v", err)
				}
				if err := s.read(data); err != nil {
					t.Errorf("Go: %v", err)
				}
			})
		}
	}
}

type failure struct {
	At      string `json:"at"`
	Keyword string `json:"keyword"`
}

// failures lists where and why the schema refused a document.
func failures(err error) []failure {
	var v *jsonschema.ValidationError
	if !errors.As(err, &v) {
		return nil
	}
	var out []failure
	for _, c := range v.Causes {
		out = append(out, failures(c)...)
	}
	if len(v.Causes) > 0 {
		return out
	}
	at := ""
	if len(v.InstanceLocation) > 0 {
		at = "/" + strings.Join(v.InstanceLocation, "/")
	}
	var keyword string
	switch k := v.ErrorKind.(type) {
	case *kind.FalseSchema: // a field the schema forbids: its subschema is just false
		keyword = "false"
	case *kind.Not:
		keyword = "not"
	default:
		path := k.KeywordPath()
		keyword = path[len(path)-1]
	}
	return []failure{{at, keyword}}
}

// Every invalid example is refused by both sides, and only for the reason in invalid.json.
func TestInvalidExamples(t *testing.T) {
	var want map[string]struct {
		Why     string  `json:"why"`
		Schema  failure `json:"schema"`
		GoError string  `json:"goError"`
	}
	if err := json.Unmarshal(read(t, "invalid.json"), &want, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for name, s := range sides(t) {
		for _, file := range files(t, name, "invalid") {
			id := name + "/invalid/" + file
			t.Run(id, func(t *testing.T) {
				w, ok := want[id]
				if !ok {
					t.Fatal("not in invalid.json")
				}
				seen[id] = true
				data := read(t, name, "invalid", file)
				got := failures(s.checkSchema(t, data))
				if len(got) == 0 {
					t.Error("the schema accepts it")
				}
				for _, f := range got {
					if f != w.Schema {
						t.Errorf("schema: refused by %+v, want %+v", f, w.Schema)
					}
				}
				if err := s.read(data); err == nil {
					t.Error("Go accepts it")
				} else if !strings.Contains(err.Error(), w.GoError) {
					t.Errorf("Go: %q, want %q", err, w.GoError)
				}
			})
		}
	}
	for id := range want {
		if !seen[id] {
			t.Errorf("%s is in invalid.json, but there is no such file", id)
		}
	}
}

func example[T any](t *testing.T, elem ...string) T {
	t.Helper()
	var doc T
	if err := json.Unmarshal(read(t, elem...), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// At each limit both sides accept, and one over it both refuse. The texts use a character
// of two bytes: the limits count characters.
func TestLimits(t *testing.T) {
	s := sides(t)
	text := func(n int) string { return strings.Repeat("ñ", n) }
	task := func(edit func(*Task, int)) func(int) (string, any) {
		return func(n int) (string, any) {
			doc := example[Task](t, "task", "valid", "create-pr.json")
			edit(&doc, n)
			return "task", doc
		}
	}
	result := func(file string, edit func(*Result, int)) func(int) (string, any) {
		return func(n int) (string, any) {
			doc := example[Result](t, "result", "valid", file)
			edit(&doc, n)
			return "result", doc
		}
	}
	const patch, review, question, failed = "completed-patch.json", "completed-review.json", "question.json", "failed-clone.json"
	for name, c := range map[string]struct {
		limit int
		build func(int) (string, any)
	}{
		"prompt":    {MaxPromptChars, task(func(d *Task, n int) { d.Prompt = text(n) })},
		"content":   {MaxUntrustedContentChars, task(func(d *Task, n int) { d.Untrusted[0].Content = text(n) })},
		"untrusted": {MaxUntrustedItems, task(func(d *Task, n int) { d.Untrusted = slices.Repeat(d.Untrusted[:1], n) })},
		"harness":   {MaxTools, task(func(d *Task, n int) { d.AllowedTools.Harness = slices.Repeat([]string{"Read"}, n) })},
		"mcp":       {MaxTools, task(func(d *Task, n int) { d.AllowedTools.MCP = slices.Repeat([]string{"find_service"}, n) })},
		"maxTurns":  {MaxTurns, task(func(d *Task, n int) { d.Limits.MaxTurns = n })},
		"timeout":   {MaxTimeoutSeconds, task(func(d *Task, n int) { d.Limits.TimeoutSeconds = n })},
		"summary":   {MaxSummaryChars, result(patch, func(d *Result, n int) { d.Summary = text(n) })},
		"question":  {MaxQuestionChars, result(question, func(d *Result, n int) { d.Question = text(n) })},
		"reason":    {MaxReasonMessageChars, result(failed, func(d *Result, n int) { d.Reason.Message = text(n) })},
		"patch":     {MaxPatchBytes, result(patch, func(d *Result, n int) { d.Patch = append(d.Patch, make([]byte, n-len(d.Patch))...) })},
		"review":    {MaxReviewSummaryChars, result(review, func(d *Result, n int) { d.Review.Summary = text(n) })},
		"comments":  {MaxComments, result(review, func(d *Result, n int) { d.Review.Comments = slices.Repeat(d.Review.Comments, n) })},
		"path":      {MaxCommentPathChars, result(review, func(d *Result, n int) { d.Review.Comments[0].Path = text(n) })},
		"body":      {MaxCommentBodyChars, result(review, func(d *Result, n int) { d.Review.Comments[0].Body = text(n) })},
		"line":      {MaxCommentLine, result(review, func(d *Result, n int) { d.Review.Comments[0].Line = n })},
	} {
		t.Run(name, func(t *testing.T) {
			for n, ok := range map[int]bool{c.limit: true, c.limit + 1: false} {
				kind, doc := c.build(n)
				data, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				schemaErr, goErr := s[kind].checkSchema(t, data), s[kind].read(data)
				if (schemaErr == nil) != ok || (goErr == nil) != ok {
					t.Errorf("%d (accept: %v): schema %v, Go %v", n, ok, schemaErr, goErr)
				}
				if errors.Is(goErr, ErrTooLarge) {
					t.Errorf("%d: refused for the whole size, not for the field", n)
				}
			}
		})
	}
}

// The schemas and Go agree on every field, not only on the examples: each value of each
// valid example is removed or replaced, and both must accept it or both refuse it.
func TestAgree(t *testing.T) {
	replacements := []any{nil, "", "?", "Some Text", "a\x01b", "name", "a/b", "http://host/x y", -1, 0, 1, 1 << 40, true, []any{}, map[string]any{}, []any{"?"}}
	for name, s := range sides(t) {
		for _, file := range files(t, name, "valid") {
			doc := example[map[string]any](t, name, "valid", file)
			check := func(what string) {
				data, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				schemaErr, goErr := s.checkSchema(t, data), s.read(data)
				if (schemaErr == nil) != (goErr == nil) {
					t.Errorf("%s/%s, %s: schema %v, Go %v", name, file, what, schemaErr, goErr)
				}
			}
			var walk func(at string, node any)
			walk = func(at string, node any) {
				switch node := node.(type) {
				case map[string]any:
					for _, key := range slices.Collect(maps.Keys(node)) {
						old := node[key]
						delete(node, key)
						check(at + "/" + key + " removed")
						for _, v := range replacements {
							node[key] = v
							check(fmt.Sprintf("%s/%s = %#v", at, key, v))
						}
						node[key] = old
						walk(at+"/"+key, old)
					}
				case []any:
					for i, old := range node {
						for _, v := range replacements {
							node[i] = v
							check(fmt.Sprintf("%s/%d = %#v", at, i, v))
						}
						node[i] = old
						walk(fmt.Sprintf("%s/%d", at, i), old)
					}
				}
			}
			walk("", doc)
		}
	}
}

// The patterns are written twice, in Go and in the schemas: they are the same.
func TestPatterns(t *testing.T) {
	for at, want := range map[string]*regexp.Regexp{
		"task /runId":                      uuidPattern,
		"task /agent":                      namePattern,
		"task /repo":                       repoPattern,
		"task /baseCommit":                 commitPattern,
		"task /headCommit":                 commitPattern,
		"task /untrusted/items/ref":        refPattern,
		"task /model":                      namePattern,
		"task /allowedTools/harness/items": harnessPattern,
		"task /allowedTools/mcp/items":     mcpPattern,
		"task /resultUrl":                  urlPattern,
		"task /transcriptUrl":              urlPattern,
		"result /runId":                    uuidPattern,
	} {
		name, path, _ := strings.Cut(at, " /")
		s := sides(t)[name].schema
		for _, step := range strings.Split(path, "/") {
			if step == "items" {
				s = s.Items2020
			} else {
				s = s.Properties[step]
			}
			if s == nil {
				t.Fatalf("%s is not in the schema", at)
			}
		}
		if s.Pattern == nil || s.Pattern.String() != want.String() {
			t.Errorf("%s: the schema has %v, Go has %v", at, s.Pattern, want)
		}
	}
}

// A limit in bytes holds while reading: the rest of a larger body is never read.
func TestBodyLimits(t *testing.T) {
	for name, c := range map[string]struct {
		limit int
		read  func(r *countingReader) error
	}{
		"task":       {MaxTaskBytes, func(r *countingReader) error { _, err := ReadTask(r); return err }},
		"result":     {MaxResultBytes, func(r *countingReader) error { _, err := ReadResult(r); return err }},
		"transcript": {MaxTranscriptBytes, func(r *countingReader) error { _, err := ReadTranscript(r); return err }},
	} {
		t.Run(name, func(t *testing.T) {
			large := &countingReader{left: c.limit + 1<<20}
			if err := c.read(large); !errors.Is(err, ErrTooLarge) {
				t.Errorf("a large body: %v", err)
			}
			if large.read > c.limit+1 {
				t.Errorf("read %d bytes, the limit is %d", large.read, c.limit)
			}
			if err := c.read(&countingReader{left: c.limit}); errors.Is(err, ErrTooLarge) {
				t.Errorf("a body of exactly %d bytes is too large", c.limit)
			}
		})
	}
}

// countingReader gives as many spaces as left says, and counts what was read.
type countingReader struct{ left, read int }

func (r *countingReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.left)
	r.left -= n
	for i := range p[:n] {
		p[i] = ' '
	}
	r.read += n
	return n, nil
}

// What a JSON Schema cannot see, or most JSON libraries hide.
func TestStrictJSON(t *testing.T) {
	valid := string(read(t, "result", "valid", "completed-patch.json"))
	for name, c := range map[string]struct{ data, want string }{
		"repeated field": {strings.Replace(valid, `"status"`, `"status": "failed", "status"`, 1), "duplicate object member name"},
		"other case":     {strings.Replace(valid, `"status"`, `"Status"`, 1), `unknown object member name "Status"`},
		"second value":   {valid + "{}", "after top-level value"},
		"empty":          {"", "EOF"},
		"cut":            {valid[:len(valid)/2], "EOF"},
		"empty text":     {strings.Replace(valid, `"status"`, `"question": "", "status"`, 1), "/question: is empty"},
		"not UTF-8":      {strings.Replace(valid, "greets", "\xff", 1), "invalid UTF-8"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadResult(strings.NewReader(c.data)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestMatchesTask(t *testing.T) {
	createPR := example[Task](t, "task", "valid", "create-pr.json")
	reviewPR := example[Task](t, "task", "valid", "review-pr.json")
	patch := example[Result](t, "result", "valid", "completed-patch.json")
	review := example[Result](t, "result", "valid", "completed-review.json")
	other, late := patch, patch
	other.RunID = "00000000-0000-4000-8000-000000000000"
	late.Execution = 2
	for name, c := range map[string]struct {
		result Result
		task   Task
		want   string
	}{
		"patch":            {patch, createPR, ""},
		"review":           {review, reviewPR, ""},
		"another run":      {other, createPR, "/runId: is not the task's"},
		"another try":      {late, createPR, "/execution: is not the task's"},
		"patch for review": {patch, reviewPR, "/patch: the task asked for a review"},
		"review for patch": {review, createPR, "/review: the task asked for a patch"},
	} {
		t.Run(name, func(t *testing.T) {
			got := ""
			if err := c.result.MatchesTask(c.task); err != nil {
				got = err.Error()
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// What Encode writes, the other side reads the same.
func TestEncode(t *testing.T) {
	s := sides(t)
	for name, encode := range map[string]func([]byte) ([]byte, error){
		"task": func(b []byte) ([]byte, error) {
			d, err := ReadTask(bytes.NewReader(b))
			if err != nil {
				return nil, err
			}
			return d.Encode()
		},
		"result": func(b []byte) ([]byte, error) {
			d, err := ReadResult(bytes.NewReader(b))
			if err != nil {
				return nil, err
			}
			return d.Encode()
		},
	} {
		for _, file := range files(t, name, "valid") {
			data := read(t, name, "valid", file)
			out, err := encode(data)
			if err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			if err := s[name].checkSchema(t, out); err != nil {
				t.Errorf("%s: %v", file, err)
			}
			var before, after map[string]any
			if err := errors.Join(json.Unmarshal(data, &before), json.Unmarshal(out, &after)); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Errorf("%s: not the same after encoding: %s", file, out)
			}
		}
	}
	if _, err := (Task{}).Encode(); err == nil {
		t.Error("an empty task is encoded")
	}
	if _, err := (Result{}).Encode(); err == nil {
		t.Error("an empty result is encoded")
	}
	big := example[Task](t, "task", "valid", "create-pr.json")
	big.Untrusted[0].Content = strings.Repeat("a", MaxUntrustedContentChars)
	big.Untrusted = slices.Repeat(big.Untrusted, 4)
	if _, err := big.Encode(); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a task over the limit: %v", err)
	}
}

// The patch of the examples is a real series, not only its first line.
func TestExamplePatch(t *testing.T) {
	patch := example[Result](t, "result", "valid", "completed-patch.json").Patch
	if !bytes.Contains(patch, []byte("\n+hello, world\n")) {
		t.Errorf("unexpected patch: %s", base64.StdEncoding.EncodeToString(patch))
	}
}
