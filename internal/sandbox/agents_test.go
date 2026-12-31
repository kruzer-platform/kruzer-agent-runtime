package sandbox

import (
	"testing"

	"github.com/kruzer-platform/kruzer-agent-runtime/agents"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
)

// An agent whose model has no family here would end every run as an invalid task.
func TestShippedAgentsHaveAKnownModel(t *testing.T) {
	defs, err := agent.Load(agents.Files, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	for name, def := range defs {
		if def.Model != "" && families[def.Model] == "" {
			t.Errorf("%s: %s is not in families", name, def.Model)
		}
	}
}
