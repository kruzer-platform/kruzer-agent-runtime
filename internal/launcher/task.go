package launcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/httpapi"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// ErrNoModel means that the agent has no model, and the contract's task needs one.
var ErrNoModel = errors.New("the agent has no model: it cannot run in a sandbox")

// Prepare implements runs.Launcher.
func (k *Kubernetes) Prepare(ctx context.Context, run runs.Run) (contract.Task, error) {
	def, ok := k.Agents[run.Agent]
	switch {
	case !ok:
		return contract.Task{}, fmt.Errorf("there is no agent %q any more", run.Agent)
	case def.Model == "":
		return contract.Task{}, ErrNoModel
	case def.Output != contract.OutputPatch:
		return contract.Task{}, errors.New("a review needs the commits of its pull request, which a run does not have yet (T14)")
	}
	repo, reader, err := k.GitHub.Reader(ctx, run.Repo)
	switch {
	case errors.Is(err, github.ErrNotAllowed):
		return contract.Task{}, runs.ErrRepoNotAllowed
	case errors.Is(err, github.ErrUnavailable):
		return contract.Task{}, fmt.Errorf("%w: %w", runs.ErrTryLater, err)
	case err != nil:
		return contract.Task{}, fmt.Errorf("asking GitHub about %s: %w", run.Repo, err)
	}
	base, prompt := run.HeadCommit, def.Prompt // what it published, in a fix round
	if base == "" {
		if base, err = headCommit(ctx, k.git, k.GitURL, repo.Name, reader); err != nil {
			return contract.Task{}, fmt.Errorf("finding the last commit of %s: %w", run.Repo, err)
		}
	}
	untrusted := []contract.Untrusted{{Source: source(run.Trigger), Ref: "run/" + run.ID, Content: run.Request}}
	if len(run.Logs) > 0 {
		prompt += agent.FixPrompt
	}
	for _, log := range run.Logs {
		untrusted = append(untrusted, contract.Untrusted{Source: contract.SourceCILog, Ref: log.URL, Content: log.Text})
	}
	id := runs.ExecutionID{RunID: run.ID, Number: run.Execution}
	if reader != "" {
		k.remember(id.JobName(), func(m *memory) { m.reader = reader })
	}
	return contract.Task{
		ContractVersion: contract.Version,
		RunID:           run.ID,
		Execution:       run.Execution,
		Agent:           def.Name,
		Output:          def.Output,
		Repo:            repo.Name,
		BaseCommit:      base,
		Prompt:          prompt,
		Untrusted:       untrusted,
		Model:           def.Model,
		AllowedTools:    contract.AllowedTools{Harness: def.Tools.Harness, MCP: def.Tools.MCP},
		Limits:          contract.Limits{MaxTurns: def.Limits.MaxTurns, TimeoutSeconds: def.Limits.TimeoutSeconds},
		ResultURL:       k.ResultsURL + httpapi.ResultPath(id),
		TranscriptURL:   k.ResultsURL + httpapi.TranscriptPath(id),
	}, nil
}

// source says where the request came from. The contract has no source for the internal API,
// which stands in for Slack (phase 2 plan, §8).
func source(trigger string) contract.Source {
	if agent.Trigger(trigger) == agent.TriggerWebhook {
		return contract.SourcePullRequest
	}
	return contract.SourceSlack
}

// What git's smart HTTP protocol answers first: two packets of a fixed size, and then the first
// ref, which is HEAD.
const preamble = "001e# service=git-upload-pack\n0000"

var headPattern = regexp.MustCompile(`^` + preamble + `[0-9a-f]{4}([0-9a-f]{40}) HEAD\x00$`)

// headCommit asks, as git does, for the last commit of the default branch. A private repo needs the
// token.
func headCommit(ctx context.Context, client *http.Client, base, repo, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+repo+".git/info/refs?service=git-upload-pack", nil)
	if err != nil {
		return "", err
	}
	if token != "" {
		req.SetBasicAuth("x-access-token", token)
	}
	res, err := client.Do(req)
	if errors.Is(err, errRedirected) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("%w: %w", runs.ErrTryLater, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		return "", fmt.Errorf("%w: HTTP %d", runs.ErrTryLater, res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: it does not exist, or it is private", res.StatusCode)
	}
	// Only as much as HEAD needs: after it come all the other branches.
	start := make([]byte, len(preamble)+4+40+len(" HEAD\x00"))
	if _, err := io.ReadFull(res.Body, start); errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "", fmt.Errorf("reading its refs: %w", err)
	} else if err != nil {
		return "", fmt.Errorf("%w: reading its refs: %w", runs.ErrTryLater, err)
	}
	found := headPattern.FindSubmatch(start)
	if found == nil {
		return "", errors.New("it has no commits, or this is not a git repo")
	}
	return string(found[1]), nil
}

var errRedirected = errors.New("redirected to another host")

// sameHost follows the redirect of a repo that changed its name, and no other.
func sameHost(req *http.Request, via []*http.Request) error {
	if len(via) > 3 || req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
		return errRedirected
	}
	return nil
}
