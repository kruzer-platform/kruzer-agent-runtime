package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/kruzer-platform/kruzer-agent-runtime/agents"
)

const good = `name: demo
description: A demo.
output: patch
triggers: [api, slack]
model: kruzer-default
prompt: Do it.
tools: {harness: [Read, "Bash(git *)"], mcp: [find_service]}
limits: {maxTurns: 40, timeoutSeconds: 1500}
`

func files(name, content string) fstest.MapFS {
	return fstest.MapFS{name: {Data: []byte(content)}}
}

func keyed(string) error { return nil }

// The definitions that ship: noop has no model, so it must load with no key at all. An agent
// with a model gets its key's line in deploy/ in the same PR.
func TestShippedDefinitions(t *testing.T) {
	defs, err := Load(agents.Files, keyed)
	if err != nil {
		t.Fatal(err)
	}
	if !defs["noop"].Allows(TriggerAPI) || defs["noop"].Allows(TriggerSlack) {
		t.Fatalf("noop: %+v", defs["noop"])
	}
	if defs["noop"].Model != "" {
		t.Fatal("noop must not need a key")
	}
}

func TestLoad(t *testing.T) {
	defs, err := Load(files("demo.yaml", good), keyed)
	if err != nil {
		t.Fatal(err)
	}
	if d := defs["demo"]; d.Model != "kruzer-default" || d.Limits.MaxTurns != 40 || !d.Allows(TriggerSlack) {
		t.Fatalf("%+v", d)
	}
}

func TestLoadRefuses(t *testing.T) {
	replace := func(from, to string) string {
		if !strings.Contains(good, from) {
			t.Fatalf("%q is not in the good definition", from)
		}
		return strings.Replace(good, from, to, 1)
	}
	for name, tc := range map[string]struct{ file, content, want string }{
		"another file name":         {"other.yaml", good, "both must match"},
		"unknown field":             {"demo.yaml", good + "egress: [example.com]\n", "field egress not found"},
		"two documents":             {"demo.yaml", good + "---\nname: x\n", "more than one document"},
		"unknown trigger":           {"demo.yaml", replace("slack", "email"), "is not api, slack or webhook"},
		"no trigger":                {"demo.yaml", replace("[api, slack]", "[]"), "triggers is required"},
		"unknown output":            {"demo.yaml", replace("patch", "essay"), "/output"},
		"no prompt":                 {"demo.yaml", replace("Do it.", `""`), "/prompt"},
		"a provider model":          {"demo.yaml", replace("kruzer-default", "anthropic/claude"), "/model"},
		"no tools list":             {"demo.yaml", replace(", mcp: [find_service]", ""), "/allowedTools/mcp"},
		"too many turns":            {"demo.yaml", replace("maxTurns: 40", "maxTurns: 501"), "/limits/maxTurns"},
		"publishes a review":        {"demo.yaml", replace("output: patch", "output: review\npublish: true"), "publish needs the output patch"},
		"no room for the fix round": {"demo.yaml", replace("Do it.", strings.Repeat("x", 32<<10)) + "publish: true\n", "/prompt"},
		"over the time":             {"demo.yaml", replace("1500", "1501"), "/limits/timeoutSeconds"},
		"no definitions":            {"readme.md", "", "no agent definition"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(files(tc.file, tc.content), keyed)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadNeedsThePlatformSide(t *testing.T) {
	missing := errors.New("missing")
	if _, err := Load(files("demo.yaml", good), func(string) error { return missing }); !errors.Is(err, missing) {
		t.Fatalf("an agent without its key loaded: %v", err)
	}

	dir := t.TempDir()
	hasKey := KeyInDir(dir)
	if hasKey("demo") == nil {
		t.Fatal("a missing file is not a key")
	}
	path := filepath.Join(dir, "demo")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if hasKey("demo") == nil {
		t.Fatal("an empty file is not a key")
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := hasKey("demo"); err != nil {
		t.Fatal(err)
	}
}
