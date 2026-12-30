package runs_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// cluster is a launcher that starts nothing. It outlives the runtime's process, as Jobs do.
type cluster struct {
	mu       sync.Mutex
	jobs     []runs.Job
	tokens   map[runs.ExecutionID]string
	released map[string]int
	later    bool          // Prepare cannot now
	refused  bool          // no agent works on the repo
	slow     time.Duration // what Prepare and Launch take, each
}

func newCluster() *cluster {
	return &cluster{tokens: map[runs.ExecutionID]string{}, released: map[string]int{}}
}

func (c *cluster) Prepare(ctx context.Context, run runs.Run) (contract.Task, error) {
	if err := c.wait(ctx); err != nil {
		return contract.Task{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.later {
		return contract.Task{}, runs.ErrTryLater
	}
	if c.refused {
		return contract.Task{}, runs.ErrRepoNotAllowed
	}
	return contract.Task{RunID: run.ID, Execution: run.Execution, BaseCommit: "0000000000000000000000000000000000000000", Output: contract.OutputPatch}, nil
}

func (c *cluster) Launch(ctx context.Context, task contract.Task, token string) error {
	if err := c.wait(ctx); err != nil {
		return err
	}
	id := runs.ExecutionID{RunID: task.RunID, Number: task.Execution}
	c.plant(runs.Job{Name: id.JobName(), Execution: id})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[id] = token
	return nil
}

func (c *cluster) wait(ctx context.Context) error {
	c.mu.Lock()
	slow := c.slow
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(slow):
		return nil
	}
}

func (c *cluster) Jobs(context.Context) ([]runs.Job, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.jobs), nil
}

func (c *cluster) Delete(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jobs = slices.DeleteFunc(c.jobs, func(j runs.Job) bool { return j.Name == name })
	return nil
}

func (c *cluster) Release(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.released[name]++
	return nil
}

func (c *cluster) plant(j runs.Job) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jobs = append(c.jobs, j)
}

// end finishes the Job of a run's execution, for that reason.
func (c *cluster) end(t *testing.T, runID string, number int, reason string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.jobs, func(j runs.Job) bool { return j.Execution == runs.ExecutionID{RunID: runID, Number: number} })
	if i < 0 {
		t.Fatalf("execution %d has no Job", number)
	}
	c.jobs[i].Finished, c.jobs[i].End = true, reason
}

func (c *cluster) has(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.jobs, func(j runs.Job) bool { return j.Name == name })
}

func (c *cluster) token(runID string, number int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokens[runs.ExecutionID{RunID: runID, Number: number}]
}

func (c *cluster) wasReleased(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.released[name] > 0
}
