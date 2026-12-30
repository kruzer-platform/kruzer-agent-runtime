package agents_test

import (
	"testing"

	"github.com/kruzer-platform/kruzer-agent-runtime/agents"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
)

// noop runs on real services to try the runtime: it must never open a pull request.
func TestNoopDoesNotPublish(t *testing.T) {
	defs, err := agent.Load(agents.Files, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if noop, ok := defs["noop"]; !ok || noop.Publish {
		t.Errorf("%+v", noop)
	}
}
