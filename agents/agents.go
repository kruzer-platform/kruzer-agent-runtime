// Package agents holds the agents' definitions: how each one behaves. What it may reach and
// spend is in kruzer-platform (platform/agents and platform/litellm; phase 2 plan, Q3).
package agents

import "embed"

// Files has one <name>.yaml per agent. internal/agent reads and checks them.
//
//go:embed *.yaml
var Files embed.FS
