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
// one at a time, in a single goroutine. Only the engine that leads works; another one waits.
type Engine struct {
	Store    *Store
	Launcher Launcher
	// Max is how many executions run at once.
	Max int
	Log *slog.Logger
	// Every is how often it looks at the queue without being woken up, and how long it waits
	// after an error.
	Every time.Duration
	// StepTimeout is what one call to the database or the launcher may take. With the servers'
	// shutdown, two of them must fit in the pod's terminationGracePeriodSeconds.
	StepTimeout time.Duration

	leader  *Leader
	started atomic.Bool
	wake    chan struct{}
}

// NewEngine returns an engine that does nothing until Run.
func NewEngine(store *Store, launcher Launcher, limit int, log *slog.Logger) *Engine {
	return &Engine{Store: store, Launcher: launcher, Max: limit, Log: log, Every: 5 * time.Second, StepTimeout: 8 * time.Second, wake: make(chan struct{}, 1)}
}

// Started is true while this engine leads a record that agrees with the Jobs.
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
	defer e.stopLeading()
	for ctx.Err() == nil {
		if e.leader == nil {
			e.retry(ctx, "repairing the record", e.repair)
			if ctx.Err() != nil {
				return
			}
			e.started.Store(true)
		}
		if err := e.dispatch(ctx); err != nil {
			// The claim may have been written and only its answer lost: a run marked as running that
			// nobody launched. Nothing else is being launched, so the record can be compared again.
			e.stopLeading()
			e.Log.Error("the queue is stopped, trying again", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-time.After(e.Every):
		}
	}
}

// step gives each piece of work its own time. The deadline is on this side because a connection
// to a node that vanished answers nothing, not even an error. A step does not stop halfway when
// the process is asked to end: what it wrote would look like a failure to the next start.
func (e *Engine) step(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.StepTimeout)
	defer cancel()
	return f(ctx)
}

func (e *Engine) retry(ctx context.Context, what string, f func(context.Context) error) {
	for ctx.Err() == nil {
		err := e.step(ctx, f)
		if err == nil {
			return
		}
		if errors.Is(err, ErrNotLeader) { // normal while a node is drained
			e.Log.Info("waiting", "for", err.Error())
		} else {
			e.Log.Error(what+" failed, trying again", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(e.Every):
		}
	}
}

func (e *Engine) stopLeading() {
	if e.leader != nil {
		e.started.Store(false)
		e.leader.Close()
		e.leader = nil
	}
}

// repair leaves the engine leading a record that agrees with the Jobs, or not leading.
func (e *Engine) repair(ctx context.Context) error {
	leader, err := e.Store.Lead(ctx)
	if err != nil {
		return err
	}
	if err := e.compareAndFix(ctx); err != nil {
		leader.Close()
		return err
	}
	e.leader = leader
	return nil
}

func (e *Engine) compareAndFix(ctx context.Context) error {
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
		var run Run
		var ok bool
		err := e.step(ctx, func(ctx context.Context) (err error) {
			run, ok, err = e.leader.Claim(ctx, e.Max)
			return err
		})
		if err != nil || !ok {
			return err
		}
		e.launch(ctx, run)
	}
	return nil
}

func (e *Engine) launch(ctx context.Context, run Run) {
	id := ExecutionID{run.ID, run.Execution}
	err := e.step(ctx, func(ctx context.Context) error { return e.Launcher.Launch(ctx, run) })
	if err == nil {
		e.Log.Info("run started", "run", run.ID, "execution", run.Execution, "agent", run.Agent, "repo", run.Repo)
		return
	}
	e.Log.Error("the Job could not be created", "run", run.ID, "execution", run.Execution, "error", err)
	// The Job goes first: after a timeout it may exist, and its place must not be free while it
	// runs. If the process ends before this is done, the next start repairs it.
	e.retry(ctx, "closing a run that did not start", func(ctx context.Context) error {
		if err := e.Launcher.Delete(ctx, id.JobName()); err != nil {
			return fmt.Errorf("deleting the Job %s: %w", id.JobName(), err)
		}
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
