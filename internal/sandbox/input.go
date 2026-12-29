package sandbox

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

// address is the least the adapter needs to answer: whose execution it is and where the
// result goes.
type address struct {
	runID     string
	execution int
	resultURL string
}

// input is what the per-run Secret holds.
type input struct {
	address
	task        contract.Task
	taskErr     error // the task is not valid, but it can be answered
	tokenErr    error // there is a GitHub token, but it cannot be read
	resultToken string
	githubToken string // empty for a public repo
}

// readInput fails only when nothing can be sent: no token, or a task without a readable
// address or of another version.
func readInput(dir string) (input, error) {
	var in input
	var err error
	if in.resultToken, err = readToken(dir, contract.ResultTokenFile); err != nil {
		return in, err
	}
	if in.resultToken == "" {
		return in, fmt.Errorf("%s is empty", contract.ResultTokenFile)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return in, err
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(contract.TaskFile)
	if err != nil {
		return in, err
	}
	in.task, in.taskErr = contract.ReadTask(strings.NewReader(string(data)))
	if in.taskErr != nil {
		in.address, err = readAddress(data)
		return in, err
	}
	in.address = address{in.task.RunID, in.task.Execution, in.task.ResultURL}
	if in.githubToken, err = readToken(dir, contract.GitHubTokenFile); !errors.Is(err, fs.ErrNotExist) {
		in.tokenErr = err
	}
	return in, nil
}

func readToken(dir, name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- fixed names in the Secret's folder
	return strings.TrimSpace(string(data)), err
}

// readAddress gets the address out of a task that is not valid.
func readAddress(data []byte) (address, error) {
	var head struct {
		Version   int    `json:"contractVersion"`
		RunID     string `json:"runId"`
		Execution int    `json:"execution"`
		ResultURL string `json:"resultUrl"`
	}
	if err := json.Unmarshal(data, &head, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)); err != nil {
		return address{}, fmt.Errorf("reading who to answer: %w", err)
	}
	// Everything else is valid here, so the contract's own rules judge only these fields.
	probe := contract.Task{
		ContractVersion: head.Version, RunID: head.RunID, Execution: head.Execution, ResultURL: head.ResultURL,
		Agent: "a", Output: contract.OutputPatch, Repo: "a/a", BaseCommit: strings.Repeat("0", 40), Prompt: "a",
		Untrusted: []contract.Untrusted{}, Model: "a",
		AllowedTools:  contract.AllowedTools{Harness: []string{}, MCP: []string{}},
		Limits:        contract.Limits{MaxTurns: 1, TimeoutSeconds: 1},
		TranscriptURL: "http://a",
	}
	if err := probe.Validate(); err != nil {
		return address{}, fmt.Errorf("reading who to answer: %w", err)
	}
	return address{head.RunID, head.Execution, head.ResultURL}, nil
}
