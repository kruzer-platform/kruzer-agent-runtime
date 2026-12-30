// Package runs keeps the record of every run in Postgres, and with it the queue: which runs
// wait, which are running and how each one ended (phase 2 plan, Q1, D19).
package runs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

// Status of a run or of one of its executions. The final ones are the contract's.
type Status string

// The statuses. Queued is only for a run; question waits for an answer.
const (
	Queued     Status = "queued"
	Running    Status = "running"
	Question   Status = "question"
	Completed  Status = "completed"
	Incomplete Status = "incomplete"
	Failed     Status = "failed"
)

// Causes of an execution.
const (
	CauseRequest  = "request"
	CauseRelaunch = "relaunch"
	CauseFix      = "fix" // the CI of what it published failed
)

// Reasons the runtime itself gives for a failure. The sandbox's are in the contract.
const (
	ReasonJobMissing = "job_missing"      // running, but its Job does not exist
	ReasonNoResult   = "no_result"        // its Job ended without sending a result
	ReasonLaunch     = "launch"           // its Job could not be created
	ReasonNodeLost   = "node_lost"        // its node went away in the middle
	ReasonDeadline   = "deadline"         // its Job reached the time limit of a Job
	ReasonEvicted    = "evicted"          // the node threw its pod out, for its disk or its memory
	ReasonRepo       = "repo_not_allowed" // no agent works on that repo (phase 2 plan, D16)

	ReasonNotPublisher = "not_a_publisher" // its agent may not publish
	ReasonFilter       = "filter_failed"   // the filter for secrets did not work: nothing is published
	ReasonCrashed      = "publish_crashed" // the runtime ended three times in the middle of it
	ReasonExpired      = "publish_expired" // GitHub did not take it in a day
	ReasonPushRefused  = "push_refused"    // a rule of GitHub does not take the commit
	ReasonBranchMoved  = "branch_moved"    // somebody else pushed to its branch
)

// Reasons of a completed run whose pull request did not end with a green CI.
const (
	ReasonCIRed      = "ci_red"     // it still fails after the fix rounds, or its logs say nothing
	ReasonCIStopped  = "ci_stopped" // cancelled, or waiting for a person
	ReasonCINone     = "ci_none"    // no workflow started
	ReasonCITimeout  = "ci_timeout" // it did not end in an hour
	ReasonPullClosed = "pr_closed"  // somebody closed or merged it before
)

var (
	// ErrNotFound means that there is no such run.
	ErrNotFound = errors.New("no such run")
	// ErrQueueFull means that MaxQueued runs already wait.
	ErrQueueFull = errors.New("the queue is full")
	// ErrTryLater comes from a launcher and means that nothing is wrong with the run: it goes back to the
	// queue.
	ErrTryLater = errors.New("not possible now")
	// ErrRepoNotAllowed comes from a launcher and means that no agent works on the run's repo.
	ErrRepoNotAllowed = errors.New("agents do not work on this repo")
	// ErrNotLeader means that another runtime works on the record.
	ErrNotLeader = errors.New("another runtime is working on the record")
)

// Request is what someone asks for. Text is untrusted.
type Request struct {
	Agent, Trigger, Requester, Repo, Text string
}

// Run is one row of the record.
type Run struct {
	ID        string
	Agent     string
	Trigger   string
	Requester string
	Repo      string
	// Request is untrusted. Only a claimed run has it.
	Request string
	Status  Status
	Reason  string
	// Execution is the number of the last one; 0 while the run waits for its first.
	Execution  int
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
	// Branch, PullURL and HeadCommit are what it published, if it did.
	Branch, PullURL, HeadCommit string
	FixRounds                   int
	// Logs are what its CI said, in a fix round. Only a claimed run has them.
	Logs []Log
}

// ExecutionID names one execution of a run.
type ExecutionID struct {
	RunID  string
	Number int
}

// JobName is the name of its Job, always the same: launching it twice cannot make two.
func (id ExecutionID) JobName() string { return fmt.Sprintf("run-%s-%d", id.RunID, id.Number) }

// Job is an execution's Job, as the launcher sees it.
type Job struct {
	// Name is the launcher's own name for it.
	Name string
	// Execution it says it belongs to. It may not exist.
	Execution ExecutionID
	// Finished is true when nothing runs in it any more, however it ended.
	Finished bool
	// End is why a finished one ended, if something proves it: ReasonNodeLost, ReasonDeadline or
	// ReasonEvicted.
	End string
	// Unsettled is true while the proof of why it ended may still be on its way.
	Unsettled bool
	// NoSecret is true if its Secret was never created: its pod waits for it and cannot start.
	NoSecret bool
}

// Launcher starts the Jobs. They live outside this process and survive it.
type Launcher interface {
	// Prepare writes the task of the run's current execution. It creates nothing.
	Prepare(ctx context.Context, run Run) (contract.Task, error)
	// Launch creates the Job of a task, with its JobName, and gives it the token.
	Launch(ctx context.Context, task contract.Task, token string) error
	// Jobs returns every Job. An error is never "there are none": that would fail every run.
	Jobs(ctx context.Context) ([]Job, error)
	// Delete stops and deletes a Job. One that does not exist is not an error.
	Delete(ctx context.Context, name string) error
	// Release deletes the Secret of a Job whose execution is over. It is called again and again.
	Release(ctx context.Context, name string) error
}
