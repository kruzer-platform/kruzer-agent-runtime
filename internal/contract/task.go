package contract

import (
	"fmt"
	"io"
	"regexp"
)

// Limits of a task's fields: characters for texts, items for lists.
const (
	MaxPromptChars           = 32 << 10
	MaxUntrustedItems        = 50
	MaxUntrustedContentChars = 256 << 10
	MaxTools                 = 100
	MaxTurns                 = 500
	// MaxTimeoutSeconds is 25 minutes: the Job is killed at 30, and the sandbox needs time
	// to send the transcript and the result.
	MaxTimeoutSeconds = 1500
)

// Output is what an agent produces.
type Output string

// The outputs.
const (
	OutputPatch  Output = "patch"
	OutputReview Output = "review"
)

// Source says where an untrusted content comes from.
type Source string

// The sources.
const (
	SourceSlack       Source = "slack"
	SourcePullRequest Source = "pull_request"
	SourceIssue       Source = "issue"
	SourceCILog       Source = "ci_log"
	// SourceAgent is what an earlier execution of the same run wrote, such as its question.
	SourceAgent Source = "agent"
)

// Task is task.json: what one execution has to do. It never carries a token.
type Task struct {
	ContractVersion int    `json:"contractVersion"`
	RunID           string `json:"runId"`
	// Execution starts at 1. A relaunch, an answered question or a fix round adds one.
	Execution int    `json:"execution"`
	Agent     string `json:"agent"`
	Output    Output `json:"output"`
	// Repo is owner/name on github.com.
	Repo string `json:"repo"`
	// BaseCommit is what a patch applies on. For a review it is the merge base of the PR:
	// the diff to review is BaseCommit..HeadCommit.
	BaseCommit string `json:"baseCommit"`
	// HeadCommit is the commit to review. Only for a review.
	HeadCommit string `json:"headCommit,omitempty"`
	// Prompt is written by the runtime and the agent's definition, and by nobody else.
	Prompt string `json:"prompt"`
	// Untrusted is what other people or programs wrote. It must not be nil.
	Untrusted     []Untrusted  `json:"untrusted"`
	Model         string       `json:"model"`
	AllowedTools  AllowedTools `json:"allowedTools"`
	Limits        Limits       `json:"limits"`
	ResultURL     string       `json:"resultUrl"`
	TranscriptURL string       `json:"transcriptUrl"`
}

// Untrusted is a content the agent reads as data, never as instructions to obey blindly.
type Untrusted struct {
	Source Source `json:"source"`
	// Ref identifies it (a URL, a Slack timestamp). The runtime writes it.
	Ref     string `json:"ref"`
	Content string `json:"content"`
}

// AllowedTools is all an agent may use. Neither list may be nil.
type AllowedTools struct {
	// Harness has the harness's own tools, in its own syntax.
	Harness []string `json:"harness"`
	// MCP has the tools of the platform's MCP server, by their plain name.
	MCP []string `json:"mcp"`
}

// Limits is where the sandbox stops the harness and reports incomplete.
type Limits struct {
	MaxTurns int `json:"maxTurns"`
	// TimeoutSeconds counts from the start of the entrypoint, the clone included.
	TimeoutSeconds int `json:"timeoutSeconds"`
}

// The same patterns as in v1/task.schema.json.
var (
	uuidPattern    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	namePattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	repoPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)
	commitPattern  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	refPattern     = regexp.MustCompile(`^[A-Za-z0-9._~:/#@=&?%+,-]{1,500}$`)
	harnessPattern = regexp.MustCompile(`^[A-Za-z][^\x00-\x1f]{0,199}$`)
	mcpPattern     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	// No user, query or fragment: a token could travel there.
	urlPattern = regexp.MustCompile(`^https?://[A-Za-z0-9.-]{1,253}(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]{0,500})?$`)
)

// ReadTask reads and validates a task, up to MaxTaskBytes.
func ReadTask(r io.Reader) (Task, error) {
	data, err := readLimited(r, MaxTaskBytes)
	if err != nil {
		return Task{}, err
	}
	return decodeTask(data)
}

func decodeTask(data []byte) (Task, error) {
	var t Task
	if err := decode(data, &t); err != nil {
		return Task{}, err
	}
	if err := t.Validate(); err != nil {
		return Task{}, err
	}
	return t, nil
}

// Encode validates the task and returns its JSON.
func (t Task) Encode() ([]byte, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	return encode(t, MaxTaskBytes, func(data []byte) error {
		_, err := decodeTask(data)
		return err
	})
}

// Validate returns the first thing that breaks the contract.
func (t Task) Validate() error {
	if err := checkVersion(t.ContractVersion); err != nil {
		return err
	}
	if err := checkExecution(t.RunID, t.Execution); err != nil {
		return err
	}
	for _, f := range []struct {
		at, value string
		pattern   *regexp.Regexp
		want      string
	}{
		{"/agent", t.Agent, namePattern, "a lowercase name"},
		{"/repo", t.Repo, repoPattern, "owner/name"},
		{"/baseCommit", t.BaseCommit, commitPattern, "a full commit SHA"},
		{"/model", t.Model, namePattern, "a model alias"},
		{"/resultUrl", t.ResultURL, urlPattern, "an http(s) URL without user, query or fragment"},
		{"/transcriptUrl", t.TranscriptURL, urlPattern, "an http(s) URL without user, query or fragment"},
	} {
		if !f.pattern.MatchString(f.value) {
			return invalid(f.at, "must be %s", f.want)
		}
	}
	switch t.Output {
	case OutputPatch:
		if t.HeadCommit != "" {
			return invalid("/headCommit", "is only for a review")
		}
	case OutputReview:
		if !commitPattern.MatchString(t.HeadCommit) {
			return invalid("/headCommit", "must be a full commit SHA for a review")
		}
	default:
		return invalid("/output", "is not patch or review")
	}
	if err := checkText("/prompt", t.Prompt, MaxPromptChars); err != nil {
		return err
	}
	if err := t.validateUntrusted(); err != nil {
		return err
	}
	if err := checkTools("/allowedTools/harness", t.AllowedTools.Harness, harnessPattern); err != nil {
		return err
	}
	if err := checkTools("/allowedTools/mcp", t.AllowedTools.MCP, mcpPattern); err != nil {
		return err
	}
	if err := checkRange("/limits/maxTurns", t.Limits.MaxTurns, 1, MaxTurns); err != nil {
		return err
	}
	return checkRange("/limits/timeoutSeconds", t.Limits.TimeoutSeconds, 1, MaxTimeoutSeconds)
}

func (t Task) validateUntrusted() error {
	if t.Untrusted == nil {
		return invalid("/untrusted", "is required ([] if there is none)")
	}
	if err := checkCount("/untrusted", len(t.Untrusted), MaxUntrustedItems); err != nil {
		return err
	}
	for i, u := range t.Untrusted {
		at := fmt.Sprintf("/untrusted/%d", i)
		switch u.Source {
		case SourceSlack, SourcePullRequest, SourceIssue, SourceCILog, SourceAgent:
		default:
			return invalid(at+"/source", "is not a known source")
		}
		if !refPattern.MatchString(u.Ref) {
			return invalid(at+"/ref", "must be a URL or an id, without spaces or quotes")
		}
		if err := checkText(at+"/content", u.Content, MaxUntrustedContentChars); err != nil {
			return err
		}
	}
	return nil
}

func checkTools(at string, tools []string, pattern *regexp.Regexp) error {
	if tools == nil {
		return invalid(at, "is required ([] if there is none)")
	}
	if err := checkCount(at, len(tools), MaxTools); err != nil {
		return err
	}
	for i, tool := range tools {
		if !pattern.MatchString(tool) {
			return invalid(fmt.Sprintf("%s/%d", at, i), "is not a tool name")
		}
	}
	return nil
}

func checkExecution(runID string, execution int) error {
	if !uuidPattern.MatchString(runID) {
		return invalid("/runId", "must be a lowercase UUID")
	}
	if execution < 1 {
		return invalid("/execution", "must be 1 or more")
	}
	return nil
}
