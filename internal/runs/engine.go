package runs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

// Engine moves the queue: it compares the record with the Jobs, closes or launches again what
// ended without a result, and starts the runs that wait, all in a single goroutine. Only the engine that leads works; another one waits.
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
	// shutdown, three of them must fit in the pod's terminationGracePeriodSeconds.
	StepTimeout time.Duration

	leader *Leader
	// agrees is true if the last comparison ended well.
	agrees  bool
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
		} else if err := e.step(ctx, e.compareAndFix); err != nil {
			e.failed(err)
		}
		// Not after an error: without the Jobs' API, every launch would fail its run.
		if e.agrees {
			if err := e.dispatch(ctx); err != nil {
				e.failed(err)
			}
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

// retry repeats a step until it works or ctx is done. It tries once even if it already is.
func (e *Engine) retry(ctx context.Context, what string, f func(context.Context) error) {
	for {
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
			return
		case <-time.After(e.Every):
		}
	}
}

// errJobs is an error of the launcher, not of the database.
var errJobs = errors.New("the Jobs' API failed")

// failed decides what an error of the loop means. After one of the database, a claim may have
// been written and only its answer lost: a run marked as running that nobody launched. The start
// repairs that. After one of the Jobs' API it goes on leading, and so ready: the sandboxes send
// their results to this same pod.
func (e *Engine) failed(err error) {
	e.agrees = false
	if !errors.Is(err, errJobs) {
		e.stopLeading()
	}
	e.Log.Error("the queue is stopped, trying again", "error", err)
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
	e.leader = leader
	err = e.Store.Migrate(ctx)
	if err != nil {
		err = fmt.Errorf("migrating the database: %w", err)
	} else {
		err = e.compareAndFix(ctx)
	}
	if err != nil {
		e.stopLeading()
		return err
	}
	return nil
}

// compareAndFix makes the record and the Jobs agree. It runs at the start and at every look at
// the queue: a Job can appear after its launch was given up.
func (e *Engine) compareAndFix(ctx context.Context) error {
	e.agrees = false
	// The Jobs first: one that is created later belongs to an execution that this does not see.
	jobs, err := e.Launcher.Jobs(ctx)
	if err != nil {
		return fmt.Errorf("listing the Jobs: %w: %w", errJobs, err)
	}
	executions, err := e.leader.executions(ctx, jobs)
	if err != nil {
		return fmt.Errorf("reading the executions: %w", err)
	}
	p := compare(executions, jobs)
	for id, reason := range p.fail {
		if err := e.fail(ctx, id, reason); err != nil {
			return err
		}
	}
	for _, id := range p.relaunch {
		done, queued, err := e.Store.Relaunch(ctx, id)
		if err != nil {
			return fmt.Errorf("closing execution %d of run %s: %w", id.Number, id.RunID, err)
		}
		if done {
			e.Log.Warn("the node of a run was lost", "run", id.RunID, "execution", id.Number, "again", queued)
		}
	}
	for _, name := range p.remove {
		if err := e.Launcher.Delete(ctx, name); err != nil {
			return fmt.Errorf("deleting the Job %s: %w: %w", name, errJobs, err)
		}
		e.Log.Warn("deleted a Job that no running execution owns", "job", name)
	}
	for _, name := range p.release {
		if err := e.Launcher.Release(ctx, name); err != nil {
			return fmt.Errorf("deleting the Secret of %s: %w: %w", name, errJobs, err)
		}
	}
	e.agrees = true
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
		if again, err := e.launch(ctx, run); err != nil || again {
			return err
		}
	}
	return nil
}

// launch starts a claimed run or fails it. again is true if it went back to the queue instead.
func (e *Engine) launch(ctx context.Context, run Run) (again bool, err error) {
	id := ExecutionID{run.ID, run.Execution}
	// In a step of its own: GitHub can take all of it, and that is not the Job's fault.
	var task contract.Task
	err = e.step(ctx, func(ctx context.Context) (err error) {
		task, err = e.Launcher.Prepare(ctx, run)
		return err
	})
	if err == nil && ctx.Err() != nil {
		err = fmt.Errorf("%w: the runtime is stopping", ErrTryLater)
	}
	if err == nil {
		err = e.step(ctx, func(ctx context.Context) error { return e.open(ctx, id, task) })
	}
	if err == nil {
		e.Log.Info("run started", "run", run.ID, "execution", run.Execution, "agent", run.Agent, "repo", run.Repo)
		return false, nil
	}
	if errors.Is(err, ErrTryLater) {
		e.Log.Warn("the run waits", "run", run.ID, "execution", run.Execution, "error", err)
		return true, e.step(ctx, func(ctx context.Context) error { return e.leader.GiveBack(ctx, id) })
	}
	reason := ReasonLaunch
	if errors.Is(err, ErrRepoNotAllowed) {
		reason = ReasonRepo
	}
	e.Log.Error("the Job could not be created", "run", run.ID, "execution", run.Execution, "error", err)
	// The Job goes first: after a timeout it may exist, and its place must not be free while it
	// runs. If the process ends before this is done, the next start repairs it.
	e.retry(ctx, "closing a run that did not start", func(ctx context.Context) error {
		if err := e.Launcher.Delete(ctx, id.JobName()); err != nil {
			return fmt.Errorf("deleting the Job %s: %w", id.JobName(), err)
		}
		return e.fail(ctx, id, reason)
	})
	return false, nil
}

// open gives the execution its token, and creates its Job.
func (e *Engine) open(ctx context.Context, id ExecutionID, task contract.Task) error {
	token := NewToken()
	if err := e.leader.Open(ctx, id, token, task.BaseCommit, task.Output); err != nil {
		return err
	}
	return e.Launcher.Launch(ctx, task, token)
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
