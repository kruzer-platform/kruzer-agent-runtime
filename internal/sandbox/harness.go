package sandbox

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

const (
	// mcpServer is the name of the platform's MCP server for Claude Code, which calls its
	// tools mcp__<server>__<tool>.
	mcpServer = "kruzer"
	// maxLine is for one line of the harness: a longer one does not fit in a transcript.
	maxLine = contract.MaxTranscriptBytes
	// The agents' commits, as GitHub shows that App's. The number is the bot's public user id.
	botName  = "kruzer-agents[bot]"
	botEmail = "367149633+kruzer-agents[bot]@users.noreply.github.com"
)

// stopGrace is what the harness has to end after SIGTERM, or after its last line. A variable
// only for the tests.
var stopGrace = 10 * time.Second

// families says which of Claude Code's model names stands for each alias of the gateway: it
// needs the family to know what the model can do (platform/litellm/values.yaml, in
// kruzer-platform, has the aliases).
var families = map[string]string{
	"kruzer-default": "sonnet",
	"kruzer-review":  "sonnet",
	"kruzer-fast":    "haiku",
}

// platform is where the harness reaches the model and the tools.
type platform struct {
	llmURL, llmKey, mcpURL, mcpToken string
}

func readPlatform(t contract.Task, getenv func(string) string) (platform, error) {
	p := platform{getenv(contract.EnvLLMURL), getenv(contract.EnvLLMKey), getenv(contract.EnvMCPURL), getenv(contract.EnvMCPToken)}
	if p.llmURL == "" || p.llmKey == "" {
		return p, fmt.Errorf("%s and %s are required", contract.EnvLLMURL, contract.EnvLLMKey)
	}
	if len(t.AllowedTools.MCP) > 0 && (p.mcpURL == "" || p.mcpToken == "") {
		return p, fmt.Errorf("the task allows MCP tools: %s and %s are required", contract.EnvMCPURL, contract.EnvMCPToken)
	}
	return p, nil
}

// harnessArgs is Claude Code's command line. No secret goes here: other processes can read it.
func harnessArgs(t contract.Task, p platform, system string) ([]string, error) {
	schema, err := answerSchema(t.Output)
	if err != nil {
		return nil, err
	}
	args := []string{
		"-p", "--bare", "--output-format", "stream-json", "--verbose",
		"--model", families[t.Model],
		"--session-id", t.RunID,
		"--max-turns", strconv.Itoa(t.Limits.MaxTurns),
		"--append-system-prompt", system,
		"--json-schema", schema,
		// Nothing that is not listed: no question to a person, no settings, skills or MCP
		// servers from the repo.
		"--permission-mode", "dontAsk",
		"--setting-sources", "",
		"--disable-slash-commands",
		"--strict-mcp-config",
	}
	args = append(args, "--tools", strings.Join(toolNames(t), ","))
	allowed := slices.Clone(t.AllowedTools.Harness)
	for _, tool := range t.AllowedTools.MCP {
		allowed = append(allowed, "mcp__"+mcpServer+"__"+tool)
	}
	if len(allowed) > 0 {
		args = append(append(args, "--allowedTools"), allowed...)
	}
	if len(t.AllowedTools.MCP) > 0 {
		config, err := json.Marshal(map[string]any{"mcpServers": map[string]any{mcpServer: map[string]any{
			"type": "http", "url": p.mcpURL,
			// Claude Code replaces the variable.
			"headers": map[string]string{"Authorization": "Bearer ${" + contract.EnvMCPToken + "}"},
		}}})
		if err != nil {
			return nil, err
		}
		args = append(args, "--mcp-config", string(config))
	}
	return args, nil
}

// toolNames are the harness's tools without their rules: Bash for Bash(git *).
func toolNames(t contract.Task) []string {
	var names []string
	for _, tool := range t.AllowedTools.Harness {
		name, _, _ := strings.Cut(tool, "(")
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// harnessEnv is the adapter's environment without what the harness should not get by
// accident (another provider's key, for example), plus its configuration.
func harnessEnv(t contract.Task, p platform, environ []string) []string {
	env := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		return strings.HasPrefix(kv, "KRUZER_") || strings.HasPrefix(kv, "ANTHROPIC_") || strings.HasPrefix(kv, "CLAUDE")
	})
	env = append(env,
		"ANTHROPIC_BASE_URL="+p.llmURL,
		"ANTHROPIC_AUTH_TOKEN="+p.llmKey,
		// Every model Claude Code may choose is the task's: the agent's key opens no other.
		"ANTHROPIC_DEFAULT_HAIKU_MODEL="+t.Model,
		"ANTHROPIC_DEFAULT_SONNET_MODEL="+t.Model,
		"ANTHROPIC_DEFAULT_OPUS_MODEL="+t.Model,
		"CLAUDE_CODE_SUBAGENT_MODEL="+t.Model,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
		"DISABLE_TELEMETRY=1",
		// A cold build takes longer than Claude Code's 2 minutes per command.
		"BASH_DEFAULT_TIMEOUT_MS=600000",
		"BASH_MAX_TIMEOUT_MS=900000",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME="+botName, "GIT_AUTHOR_EMAIL="+botEmail,
		"GIT_COMMITTER_NAME="+botName, "GIT_COMMITTER_EMAIL="+botEmail,
	)
	if len(t.AllowedTools.MCP) > 0 {
		env = append(env, contract.EnvMCPToken+"="+p.mcpToken)
	}
	return env
}

// line is what the adapter reads of a line of stream-json. Claude Code starts with one of type
// system and subtype init, which has the tools, and ends with one of type result.
type line struct {
	Type    string         `json:"type"`
	Subtype string         `json:"subtype"`
	Tools   []string       `json:"tools"`
	IsError bool           `json:"is_error"`
	Result  string         `json:"result"`
	Errors  []string       `json:"errors"`
	Answer  jsontext.Value `json:"structured_output"`
}

// harnessRun is how the harness ended.
type harnessRun struct {
	last   *line // nil if it did not get to say
	tools  []string
	err    error
	stderr string
}

// runHarness runs Claude Code until it ends or ctx does, and leaves nothing of it running.
func runHarness(ctx context.Context, name string, args, env []string, dir, prompt string, t *transcript) harnessRun {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- the image's own Claude Code
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(prompt)
	// Its own process group, to stop its children too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace

	var run harnessRun
	var linger *time.Timer
	out := &lines{max: maxLine, overlong: func() { t.note("kruzer_cut", "droppedLines", 1) }}
	out.use = func(data []byte) {
		t.add(data)
		var l line
		if json.Unmarshal(data, &l, jsontext.AllowInvalidUTF8(true)) != nil {
			return
		}
		if l.Type == "system" && l.Subtype == "init" {
			run.tools = l.Tools
		}
		if l.Type == "result" {
			l.Answer = l.Answer.Clone()
			run.last = &l
			// It has nothing more to do: a child that stays must not use up the time limit.
			if linger == nil {
				linger = time.AfterFunc(stopGrace, cancel)
			}
		}
	}
	stderr := capped{max: 8 << 10}
	cmd.Stdout, cmd.Stderr = out, &stderr
	run.err = cmd.Run()
	out.end()
	if linger != nil {
		linger.Stop()
	}
	if cmd.Process != nil {
		killLeftovers(cmd.Process.Pid)
	}
	if run.stderr = strings.TrimSpace(stderr.buf.String()); run.stderr != "" {
		t.note("kruzer_stderr", "text", run.stderr)
	}
	return run
}

// killLeftovers ends what the agent left behind, so that nothing changes the clone while its
// patch is read. In the container the adapter is PID 1 and everything else is the harness's.
func killLeftovers(group int) {
	target := -group
	if os.Getpid() == 1 {
		target = -1
	}
	_ = syscall.Kill(target, syscall.SIGKILL) // an error here means that nothing was left
}

var (
	// LiteLLM's BudgetExceededError.
	budgetPattern = regexp.MustCompile(`(?i)budget has been exceeded|budget_exceeded`)
	// Claude Code's texts when it could not talk to the gateway, and the errors of a proxy
	// with nothing behind.
	networkPattern = regexp.MustCompile(`(?i)unable to connect|connection (error|refused|reset|closed)|ECONN|ENOTFOUND|EAI_AGAIN|ETIMEDOUT|timed out|API Error: 50[234]`)
)

// failure says why the harness did not finish, for every end that is not an answer.
func (r harnessRun) failure() (contract.ReasonCode, string) {
	if r.last == nil {
		text := "Claude Code ended without a result"
		if r.err != nil {
			text += ": " + r.err.Error()
		}
		if r.stderr != "" {
			text += ": " + r.stderr
		}
		return contract.ReasonHarness, text
	}
	text := strings.TrimSpace(strings.Join(append([]string{r.last.Result}, r.last.Errors...), "\n"))
	switch {
	case r.last.Subtype == "error_max_structured_output_retries":
		return contract.ReasonInvalidOutput, "the agent did not give an answer with the right format"
	case budgetPattern.MatchString(text):
		return contract.ReasonBudget, text
	case networkPattern.MatchString(text):
		return contract.ReasonNetwork, text
	}
	return contract.ReasonHarness, "Claude Code ended with " + r.last.Subtype + ": " + text
}

func (r harnessRun) turnLimit() bool { return r.last != nil && r.last.Subtype == "error_max_turns" }

func (r harnessRun) finished() bool {
	return r.last != nil && r.last.Subtype == "success" && !r.last.IsError
}

var errNoFamily = errors.New("the adapter does not know this model alias")

func checkModel(t contract.Task) error {
	if families[t.Model] == "" {
		return fmt.Errorf("/model: %w: %s", errNoFamily, t.Model)
	}
	return nil
}
