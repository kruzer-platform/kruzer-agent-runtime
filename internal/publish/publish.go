// Package publish turns the result of a run into a pull request, and follows its CI until it ends
// (phase 2 plan, D4 and D22). It works apart from the queue, one publication at a time, and each
// step can be done again: a restart in the middle changes nothing.
//
// It never merges, approves nor labels.
package publish

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/patch"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets"
)

const (
	// lookEvery is how often the CI of a commit is asked for.
	lookEvery = 30 * time.Second
	// startsWithin is how long the CI of a commit has to start.
	startsWithin = 10 * time.Minute
	// maxUnfinished attempts in a row that ended the process: no more of that one.
	maxUnfinished = 3
	// stepTimeout is for the whole of one publication: more than what internal/patch may take.
	stepTimeout   = 8 * time.Minute
	recordTimeout = 8 * time.Second
	revokeTimeout = 5 * time.Second
)

// Record is what this package needs from the record of runs.
type Record interface {
	NextPublication(context.Context) (runs.Publication, bool, error)
	Published(ctx context.Context, p runs.Publication, branch, pullURL, commit string) (bool, error)
	Later(ctx context.Context, p runs.Publication, wait time.Duration, failed bool) error
	Fix(ctx context.Context, p runs.Publication, logs []runs.Log) (bool, error)
	EndPublication(ctx context.Context, p runs.Publication, status runs.Status, reason string) (bool, error)
}

// Publisher works while Leading says so.
type Publisher struct {
	Record  Record
	Agents  map[string]agent.Definition
	GitHub  *github.App
	Filter  *secrets.Filter
	Leading func() bool
	// Queued is called when a run goes back to the queue.
	Queued func()
	// Received returns the secrets that the sandboxes of an agent receive.
	Received func(ctx context.Context, agent string) ([]string, error)
	// GitURL is https://github.com, but for the tests.
	GitURL string
	// Dir is where the repos go while they are needed.
	Dir string
	// Author signs the commits.
	Author patch.Person
	Log    *slog.Logger
	// Every is how often it looks for work without being woken up.
	Every time.Duration
}

// Run works until ctx is done, or wake says that there may be something to do.
func (p *Publisher) Run(ctx context.Context, wake <-chan struct{}) {
	for ctx.Err() == nil {
		more := false
		if p.Leading() {
			var err error
			if more, err = p.next(ctx); err != nil && ctx.Err() == nil {
				p.Log.Error("the publications wait", "error", err)
			}
		}
		if more {
			continue
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-time.After(p.Every):
		}
	}
}

// ending is how a run ends here. It is an error so that any step can say it.
type ending struct {
	status runs.Status
	reason string
	detail string // the runtime's own text, for the log
}

func (e *ending) Error() string { return e.reason }

func end(status runs.Status, reason, detail string) error { return &ending{status, reason, detail} }

// next does one step of the first publication that is due. more is true if there was one. The
// error is of the record.
func (p *Publisher) next(ctx context.Context) (more bool, err error) {
	var x runs.Publication
	err = p.record(ctx, func(ctx context.Context) (err error) {
		x, more, err = p.Record.NextPublication(ctx)
		return err
	})
	if err != nil || !more {
		return false, err
	}
	log := p.Log.With("run", x.Run.ID, "repo", x.Run.Repo)
	step, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	err = p.step(step, x, log)
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil { // the process ends well, which is not a crash: the next one does it again
		return false, p.later(context.WithoutCancel(ctx), x, 0, true)
	}
	if e := (*ending)(nil); errors.As(err, &e) {
		done := false
		if err := p.record(ctx, func(ctx context.Context) (err error) {
			done, err = p.Record.EndPublication(ctx, x, e.status, e.reason)
			return err
		}); err != nil {
			return false, err
		}
		if done {
			log.Info("run ended", "status", e.status, "reason", e.reason, "detail", e.detail)
		}
		return true, nil
	}
	wait := runs.RetryAfter(x.Attempts)
	log.Error("the publication failed, trying again later", "attempts", x.Attempts, "wait", wait.String(), "error", err)
	return true, p.later(ctx, x, wait, true)
}

// step does what a publication needs now.
func (p *Publisher) step(ctx context.Context, x runs.Publication, log *slog.Logger) error {
	switch {
	case x.Unfinished >= maxUnfinished && x.Delivery != nil:
		return end(runs.Failed, runs.ReasonCrashed, "the runtime ended each time it tried")
	case x.Unfinished >= maxUnfinished:
		return end(runs.Completed, runs.ReasonCrashed, "the runtime ended each time it looked at the CI")
	case x.Delivery != nil:
		return guarded(func() error { return p.publish(ctx, x, log) })
	}
	err := guarded(func() error { return p.follow(ctx, x, log) })
	if e := (*ending)(nil); err != nil && x.Expired && !errors.As(err, &e) {
		log.Error("the CI cannot be read, and its time is over", "error", err)
		return end(runs.Completed, runs.ReasonCITimeout, "the CI could not be read in time")
	}
	return err
}

// guarded turns a panic into an error. The patch and the logs are untrusted: if one of them finds a
// bug here, it must not end the process, which has the queue.
func guarded(f func() error) (err error) {
	defer func() {
		if v := recover(); v != nil { // without its value, which could quote them
			err = fmt.Errorf("a panic (%T)", v)
		}
	}()
	return f()
}

func (p *Publisher) record(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	return f(ctx)
}

func (p *Publisher) later(ctx context.Context, x runs.Publication, wait time.Duration, failed bool) error {
	return p.record(ctx, func(ctx context.Context) error { return p.Record.Later(ctx, x, wait, failed) })
}

// mint returns a token for a step, and what ends it.
func (p *Publisher) mint(ctx context.Context, repo string, step github.Step) (github.Token, func(), error) {
	token, err := p.GitHub.Mint(ctx, repo, step)
	if err != nil {
		return token, nil, notAllowed(err)
	}
	return token, func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
		defer cancel()
		if err := p.GitHub.Revoke(ctx, token); err != nil {
			p.Log.Warn("a token could not be revoked: it ends within the hour", "repo", repo, "error", err)
		}
	}, nil
}

func notAllowed(err error) error {
	if errors.Is(err, github.ErrNotAllowed) {
		return end(runs.Failed, runs.ReasonRepo, "agents do not work on this repo")
	}
	return err
}

func (p *Publisher) publish(ctx context.Context, x runs.Publication, log *slog.Logger) error {
	switch {
	case !p.Agents[x.Run.Agent].Publish: // the results' port keeps nothing of such an agent: this is the second lock
		return end(runs.Failed, runs.ReasonNotPublisher, "this agent does not publish")
	case x.Expired && x.Attempts > 1: // the runtime can have been away: each patch is tried once
		return end(runs.Failed, runs.ReasonExpired, "it could not be published in time")
	}
	values, err := p.Received(ctx, x.Run.Agent)
	if err != nil {
		return fmt.Errorf("reading what the sandbox received: %w", err)
	}
	known := secrets.Known{Values: values, TokenHashes: x.TokenHashes}
	title, body := title(x.Delivery.Summary), body(x.Run, x.Delivery.Summary)
	found, err := p.Filter.Find(ctx, known, []byte(title), []byte(body)) // as they are published
	switch {
	case err != nil:
		return p.filterFailed(ctx, err)
	case len(found) > 0:
		return end(runs.Failed, string(patch.HasSecret), "in the texts: "+found[0].Rule)
	}

	repo, reader, err := p.GitHub.Reader(ctx, x.Run.Repo)
	if err != nil {
		return notAllowed(err)
	}
	dir, err := os.MkdirTemp(p.Dir, "publish-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	w, err := patch.Open(ctx, dir, p.GitURL+"/"+repo.Name+".git", reader, x.Base, p.Filter)
	if err != nil {
		return fmt.Errorf("fetching the repo: %w", err)
	}
	commit, err := w.Commit(ctx, x.Delivery.Patch, title+"\n\nRun: "+x.Run.ID+"\n", p.Author, x.At, known)
	if err != nil {
		if refused := (*patch.Refused)(nil); errors.As(err, &refused) {
			return end(runs.Failed, string(refused.Reason), refused.Detail)
		}
		return p.filterFailed(ctx, err)
	}

	// Only now, with everything checked, is there a token that writes.
	token, revoke, err := p.mint(ctx, x.Run.Repo, github.StepPublish)
	if err != nil {
		return err
	}
	defer revoke()
	branch := patch.Branch(x.Run.ID)
	if x.Run.PullURL != "" { // a fix round
		if err := p.stillOpen(ctx, token, branch); err != nil {
			return err
		}
	}
	if err := w.Push(ctx, token.Value(), x.Run.ID, x.Run.HeadCommit); err != nil {
		if errors.Is(err, patch.ErrBranchMoved) {
			return end(runs.Failed, runs.ReasonBranchMoved, "the branch has another commit")
		}
		if errors.Is(err, patch.ErrPushRefused) {
			return end(runs.Failed, runs.ReasonPushRefused, "GitHub refused the push")
		}
		return err
	}
	pull, err := p.GitHub.OpenPull(ctx, token, branch, title, body)
	if err != nil {
		return fmt.Errorf("opening the pull request: %w", err)
	}
	if err := p.record(ctx, func(ctx context.Context) error {
		_, err := p.Record.Published(ctx, x, branch, pull.URL, commit)
		return err
	}); err != nil {
		return err
	}
	log.Info("published", "pull", pull.URL, "commit", commit, "fixRounds", x.Run.FixRounds)
	return nil
}

// filterFailed ends the run if the filter for secrets did not work (D22): it says nothing of the
// patch, but nothing goes out without it.
func (p *Publisher) filterFailed(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return err
	case errors.Is(err, secrets.ErrTooMany):
		return end(runs.Failed, string(patch.HasSecret), "too many secrets")
	case errors.Is(err, secrets.ErrFailed):
		return end(runs.Failed, runs.ReasonFilter, err.Error())
	}
	return err
}

// stillOpen ends the run if a person closed its pull request, or merged it.
func (p *Publisher) stillOpen(ctx context.Context, token github.Token, branch string) error {
	pull, ok, err := p.GitHub.Pull(ctx, token, branch)
	if err != nil {
		return fmt.Errorf("reading the pull request: %w", err)
	}
	if !ok || pull.State != "open" {
		return end(runs.Completed, runs.ReasonPullClosed, "somebody closed the pull request")
	}
	return nil
}

// follow looks at the CI of what was published, and asks for a fix if it failed.
func (p *Publisher) follow(ctx context.Context, x runs.Publication, log *slog.Logger) error {
	token, revoke, err := p.mint(ctx, x.Run.Repo, github.StepWatch)
	if err != nil {
		return err
	}
	defer revoke()
	ci, err := p.GitHub.CI(ctx, token, x.Run.Branch, x.Run.HeadCommit)
	if err != nil {
		return err
	}
	switch ci {
	case github.CIGreen:
		return end(runs.Completed, "", "the CI is green")
	case github.CIStopped:
		return end(runs.Completed, runs.ReasonCIStopped, "the CI was stopped")
	case github.CIRed:
		return p.fix(ctx, x, token, log)
	case github.CINone:
		if time.Since(x.Since) > startsWithin {
			return end(runs.Completed, runs.ReasonCINone, "no workflow started")
		}
	}
	if x.Expired { // only now: the runtime can have been away while it ended
		return end(runs.Completed, runs.ReasonCITimeout, "the CI did not end in time")
	}
	return p.later(ctx, x, lookEvery, false)
}

func (p *Publisher) fix(ctx context.Context, x runs.Publication, token github.Token, log *slog.Logger) error {
	switch {
	case x.Run.FixRounds >= runs.MaxFixRounds:
		return end(runs.Completed, runs.ReasonCIRed, "the CI still fails after the fix rounds")
	case !p.Agents[x.Run.Agent].Publish:
		return end(runs.Completed, runs.ReasonCIRed, "the CI failed, and this agent does not publish any more")
	}
	if err := p.stillOpen(ctx, token, x.Run.Branch); err != nil {
		return err
	}
	found, err := p.GitHub.FailedLogs(ctx, token, x.Run.Branch, x.Run.HeadCommit)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return end(runs.Completed, runs.ReasonCIRed, "the CI failed, and there is no log to learn from")
	}
	logs := make([]runs.Log, 0, len(found))
	for _, l := range found {
		logs = append(logs, runs.Log{URL: l.URL, Text: l.Text})
	}
	again := false
	if err := p.record(ctx, func(ctx context.Context) (err error) {
		again, err = p.Record.Fix(ctx, x, logs)
		return err
	}); err != nil {
		return err
	}
	if again {
		log.Info("the CI failed: a fix round", "round", x.Run.FixRounds+1, "logs", len(logs))
		p.Queued()
	}
	return nil
}
