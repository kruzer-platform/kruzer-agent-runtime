// Package sandbox is the adapter between the contract with the runtime
// (docs/sandbox-contract.md) and the harness, Claude Code: the entrypoint of the sandbox image.
//
// It is not a security boundary. The agent runs as the same user and can read everything it
// has; the runtime trusts nothing that comes out of here.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

const (
	// transcriptTime is the contract's: the result always has time.
	transcriptTime = time.Minute
	// stopTranscriptTime and stopGrace fit in the 30 seconds a pod has when it is told to stop.
	stopTranscriptTime = 15 * time.Second
)

// Exit codes.
const (
	ExitOK           = 0 // the runtime has the result, whatever its status
	ExitNotDelivered = 1
	ExitNoTask       = 2 // nobody to answer to
)

// Config is where things are in the image. Only tests change it.
type Config struct {
	SecretDir string // the per-run Secret
	Work      string // the clone goes here
	Home      string
	Caches    string // the image's read-only caches
	Primer    string // what every Kruzer agent knows
	GitHub    string
	Harness   string // the command
	Getenv    func(string) string
	Log       *slog.Logger

	wait func(context.Context, time.Duration) error
}

// DefaultConfig matches sandbox/Dockerfile.
func DefaultConfig(log *slog.Logger) Config {
	return Config{
		SecretDir: contract.Dir, Work: "/work", Home: "/home/agent",
		Caches: "/opt/kruzer/caches", Primer: "/opt/kruzer/primer.md",
		GitHub: "https://github.com", Harness: "claude", Getenv: os.Getenv, Log: log,
	}
}

// Run does one execution and returns the exit code. stop ends when the pod is told to stop.
func Run(stop context.Context, c Config) int {
	start := time.Now()
	in, err := readInput(c.SecretDir)
	if err != nil {
		c.Log.Error("there is no task to answer", "error", err)
		return ExitNoTask
	}
	log := c.Log.With("runId", in.runID, "execution", in.execution)
	send := newSender(in.resultToken, log)
	if c.wait != nil {
		send.wait = c.wait
	}
	// Once the work is over, a stop does not interrupt the sending: whoever stops the pod
	// kills it soon after.
	keep := context.WithoutCancel(stop)

	t := newTranscript()
	result, ok := c.execute(stop, log, in, start, t, send.wait)
	if !ok {
		// The node may be going away. A result would close the execution as failed, and the
		// runtime could not launch it again: only what the agent did until now is sent.
		log.Warn("told to stop: no result is sent")
		c.sendTranscript(keep, send, in, t, stopTranscriptTime)
		return ExitNotDelivered
	}
	c.sendTranscript(keep, send, in, t, transcriptTime)
	if err := sendResult(keep, send, in.address, result); err != nil {
		log.Error("the result was not delivered", "status", result.Status, "error", err)
		return ExitNotDelivered
	}
	log.Info("done", "status", result.Status, "seconds", int(time.Since(start).Seconds()))
	return ExitOK
}

func (c Config) sendTranscript(ctx context.Context, send *sender, in input, t *transcript, limit time.Duration) {
	body := t.body()
	if len(body) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// Whatever happens to it, the result goes next. That includes a 401, which the result
	// would get too.
	if err := send.post(ctx, "transcript", in.task.TranscriptURL, contract.TranscriptContentType, body); err != nil {
		send.log.Warn("the transcript was not sent", "error", err)
	}
}

// sendResult tries until the runtime decides. If it refuses the result, it sends once a
// failed one that says so.
func sendResult(ctx context.Context, send *sender, to address, r contract.Result) error {
	body, err := r.Encode()
	if err != nil {
		send.log.Error("the result breaks the contract", "error", err)
		return sendRefused(ctx, send, to, "the result breaks the contract: "+err.Error())
	}
	err = send.post(ctx, "result", to.resultURL, contract.ResultContentType, body)
	if errors.Is(err, errRefused) {
		return sendRefused(ctx, send, to, err.Error())
	}
	return err
}

func sendRefused(ctx context.Context, send *sender, to address, why string) error {
	body, err := to.failed(contract.ReasonInvalidOutput, why).Encode()
	if err != nil {
		return err
	}
	return send.post(ctx, "result", to.resultURL, contract.ResultContentType, body)
}

// execute does the work. It is false if the pod was told to stop before the agent ended.
func (c Config) execute(stop context.Context, log *slog.Logger, in input, start time.Time, t *transcript, wait func(context.Context, time.Duration) error) (contract.Result, bool) {
	p := platform{}
	// What the adapter copies from an error, to the result or to its log, could have one of these.
	safe := func(text string) string {
		return redact(text, in.resultToken, basicAuth(in.githubToken), in.githubToken, p.llmKey, p.mcpToken)
	}
	fail := func(code contract.ReasonCode, text string) (contract.Result, bool) {
		return in.failed(code, safe(text)), true
	}
	if in.taskErr == nil {
		in.taskErr = checkModel(in.task)
	}
	if in.taskErr != nil {
		return fail(contract.ReasonInvalidTask, in.taskErr.Error())
	}
	p, err := readPlatform(in.task, c.Getenv)
	if err != nil {
		return fail(contract.ReasonHarness, err.Error())
	}
	primer, err := os.ReadFile(c.Primer)
	if err != nil {
		return fail(contract.ReasonHarness, err.Error())
	}
	args, err := harnessArgs(in.task, p, string(primer)+howToAnswer(in.task.Output))
	if err != nil {
		return fail(contract.ReasonHarness, err.Error())
	}

	ctx, cancel := context.WithDeadline(stop, start.Add(time.Duration(in.task.Limits.TimeoutSeconds)*time.Second))
	defer cancel()
	if err := linkCaches(c.Caches, c.Home, start); err != nil {
		log.Warn("without the image's caches: builds are slower", "error", err)
	}
	if in.tokenErr != nil {
		return fail(contract.ReasonClone, in.tokenErr.Error())
	}
	r, err := newRepo(c.Work, c.GitHub, in)
	if err != nil {
		return fail(contract.ReasonHarness, err.Error())
	}
	if err := r.clone(ctx, in.task, wait); err != nil {
		switch {
		case stop.Err() != nil:
			return contract.Result{}, false
		case ctx.Err() != nil:
			return in.incomplete(contract.ReasonTimeLimit, "The time limit was reached while cloning the repo.", nil), true
		}
		return fail(contract.ReasonClone, err.Error())
	}
	log.Info("cloned", "seconds", int(time.Since(start).Seconds()))

	run := runHarness(ctx, c.Harness, args, harnessEnv(in.task, p, os.Environ()), r.dir, userPrompt(in.task), t)
	// With --bare, Claude Code only has Bash, Edit and Read, whatever --tools says.
	if missing := slices.DeleteFunc(toolNames(in.task), func(name string) bool { return slices.Contains(run.tools, name) }); run.tools != nil && len(missing) > 0 {
		log.Warn("the task allows tools that Claude Code does not have", "tools", missing)
	}
	// An agent that ended just before the limit, or the stop, did end. An error at that moment
	// is not an end: it can be how the harness says that it was stopped.
	cut := !run.finished() && !run.turnLimit()
	if cut && stop.Err() != nil {
		return contract.Result{}, false
	}
	after := context.WithoutCancel(stop)
	partial := func(code contract.ReasonCode, text string) (contract.Result, bool) {
		var patch []byte
		if in.task.Output == contract.OutputPatch {
			// What it did commit helps whoever reads it. Without it, the result is still valid.
			if patch, err = r.patch(after, in.task.BaseCommit); err != nil {
				log.Info("no partial patch", "error", safe(err.Error()))
			}
		}
		return in.incomplete(code, text, patch), true
	}
	switch {
	case run.turnLimit():
		return partial(contract.ReasonTurnLimit, fmt.Sprintf("The agent used its %d turns.", in.task.Limits.MaxTurns))
	case cut && ctx.Err() != nil:
		return partial(contract.ReasonTimeLimit, fmt.Sprintf("The agent used its %d seconds.", in.task.Limits.TimeoutSeconds))
	case !run.finished():
		return fail(run.failure())
	}

	a, err := readAnswer(run.last.Answer, in.task.Output)
	if err != nil {
		return fail(contract.ReasonInvalidOutput, err.Error())
	}
	res := in.result(a.Status, a.Summary)
	res.Question, res.Review = a.Question, a.Review
	if a.Status == contract.StatusCompleted && in.task.Output == contract.OutputPatch {
		if res.Patch, err = r.patch(after, in.task.BaseCommit); err != nil {
			if errors.Is(err, errNoCommits) || errors.Is(err, errBadHistory) || errors.Is(err, errPatchTooBig) {
				return fail(contract.ReasonInvalidOutput, err.Error())
			}
			return fail(contract.ReasonHarness, err.Error())
		}
	}
	return res, true
}

func (a address) result(s contract.Status, summary string) contract.Result {
	return contract.Result{ContractVersion: contract.Version, RunID: a.runID, Execution: a.execution, Status: s, Summary: summary}
}

func (a address) incomplete(code contract.ReasonCode, text string, patch []byte) contract.Result {
	r := a.result(contract.StatusIncomplete, "The agent stopped before finishing. "+text)
	r.Reason, r.Patch = &contract.Reason{Code: code, Message: text}, patch
	return r
}

// summaries is what whoever asked reads. The details are in the reason's message.
var summaries = map[contract.ReasonCode]string{
	contract.ReasonInvalidTask:   "The sandbox could not start: the task is not valid.",
	contract.ReasonClone:         "The sandbox could not clone the repo.",
	contract.ReasonBudget:        "The agent stopped: its budget is used up.",
	contract.ReasonNetwork:       "The agent stopped: it could not reach the model gateway.",
	contract.ReasonInvalidOutput: "The agent finished, but there is nothing valid to publish.",
	contract.ReasonHarness:       "The agent stopped because of an error.",
}

func (a address) failed(code contract.ReasonCode, text string) contract.Result {
	r := a.result(contract.StatusFailed, summaries[code])
	if text = clean(text, contract.MaxReasonMessageChars); text == "" {
		text = "no details"
	}
	r.Reason = &contract.Reason{Code: code, Message: text}
	return r
}

func redact(text string, secrets ...string) string {
	for _, s := range secrets {
		if s != "" {
			text = strings.ReplaceAll(text, s, "[redacted]")
		}
	}
	return text
}
