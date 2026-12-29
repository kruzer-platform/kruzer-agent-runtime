package runs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

// Engine moves the queue: it repairs what a restart left open and starts the runs that wait,
// one at a time, in a single goroutine. There must be only one engine: the Deployment has one
// replica and the strategy Recreate.
type Engine struct {
	Store    *Store
	Launcher Launcher
	// Max is how many executions run at once.
	Max int
	Log *slog.Logger
	// Every is how often it looks at the queue without being woken up, and how long it waits
	// after an error.
	Every time.Duration

	started atomic.Bool
	wake    chan struct{}
}

// NewEngine returns an engine that does nothing until Run.
func NewEngine(store *Store, launcher Launcher, limit int, log *slog.Logger) *Engine {
	return &Engine{Store: store, Launcher: launcher, Max: limit, Log: log, Every: 5 * time.Second, wake: make(chan struct{}, 1)}
}

// Started is true once the schema is ready and the table agrees with the Jobs.
func (e *Engine) Started() bool { return e.started.Load() }

// Wake makes it look at the queue now.
func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default: // it is already going to look
	}
}

// Run works until ctx is done. Errors are logged and tried again: without its database the
// runtime waits for it, not ready.
func (e *Engine) Run(ctx context.Context) {
	e.retry(ctx, "start", e.start)
	if ctx.Err() != nil {
		return
	}
	e.started.Store(true)
	for ctx.Err() == nil {
		if err := e.dispatch(ctx); err != nil && ctx.Err() == nil {
			e.Log.Error("the queue is stopped, trying again", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-time.After(e.Every):
		}
	}
}

func (e *Engine) retry(ctx context.Context, what string, f func(context.Context) error) {
	for ctx.Err() == nil {
		err := f(ctx)
		if err == nil {
			return
		}
		e.Log.Error(what+" failed, trying again", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(e.Every):
		}
	}
}

func (e *Engine) start(ctx context.Context) error {
	if err := e.Store.Migrate(ctx); err != nil {
		return fmt.Errorf("migrating the database: %w", err)
	}
	jobs, err := e.Launcher.Jobs(ctx)
	if err != nil {
		return fmt.Errorf("listing the Jobs: %w", err)
	}
	executions, err := e.Store.executions(ctx, jobs)
	if err != nil {
		return fmt.Errorf("reading the executions: %w", err)
	}
	p := compare(executions, jobs)
	for id, reason := range p.fail {
		if err := e.fail(ctx, id, reason); err != nil {
			return err
		}
	}
	for _, name := range p.remove {
		if err := e.Launcher.Delete(ctx, name); err != nil {
			return fmt.Errorf("deleting the Job %s: %w", name, err)
		}
		e.Log.Warn("deleted a Job that no running execution owns", "job", name)
	}
	e.Log.Info("the record agrees with the Jobs", "jobs", len(jobs), "failed", len(p.fail), "deleted", len(p.remove))
	return nil
}

func (e *Engine) fail(ctx context.Context, id ExecutionID, reason string) error {
	done, err := e.Store.Finish(ctx, id, Failed, reason)
	if err != nil {
		return fmt.Errorf("closing execution %d of run %s: %w", id.Number, id.RunID, err)
	}
	if done {
		e.Log.Warn("run failed", "run", id.RunID, "execution", id.Number, "reason", reason)
	}
	return nil
}

// dispatch starts runs until none waits or Max are running.
func (e *Engine) dispatch(ctx context.Context) error {
	for ctx.Err() == nil {
		run, ok, err := e.Store.Claim(ctx, e.Max)
		if err != nil || !ok {
			return err
		}
		e.launch(ctx, run)
	}
	return nil
}

// launch does not stop halfway when the process is asked to end: the run is already marked as
// running, and without its Job the next start would fail it.
func (e *Engine) launch(ctx context.Context, run Run) {
	launchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	id := ExecutionID{run.ID, run.Execution}
	err := e.Launcher.Launch(launchCtx, run)
	if err == nil {
		e.Log.Info("run started", "run", run.ID, "execution", run.Execution, "agent", run.Agent, "repo", run.Repo)
		return
	}
	e.Log.Error("the Job could not be created", "run", run.ID, "execution", run.Execution, "error", err)
	// Until this is written, the run holds a place in the queue. If the process ends first, the
	// next start finds a running run with no Job.
	e.retry(ctx, "closing a run that did not start", func(ctx context.Context) error {
		return e.fail(ctx, id, ReasonLaunch)
	})
}

// ErrStarting means that the database answers, but the record is not repaired yet.
var ErrStarting = errors.New("still starting")

// Ready returns what keeps the runtime from working, or nil.
func (e *Engine) Ready(ctx context.Context) error {
	if err := e.Store.Ping(ctx); err != nil {
		return err
	}
	if !e.Started() {
		return ErrStarting
	}
	return nil
}
