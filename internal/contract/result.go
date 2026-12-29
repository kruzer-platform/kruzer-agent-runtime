package contract

import (
	"fmt"
	"io"
	"regexp"
	"slices"
)

// Limits of a result's fields: characters for texts, items for lists.
const (
	// MaxSummaryChars and MaxQuestionChars fit one Slack section block.
	MaxSummaryChars       = 3000
	MaxQuestionChars      = 3000
	MaxReasonMessageChars = 1000
	// MaxPatchBytes is for the decoded patch: exactly 2 MiB of base64.
	MaxPatchBytes         = 3 << 19
	MaxReviewSummaryChars = 16000
	MaxComments           = 50
	MaxCommentPathChars   = 1000
	MaxCommentBodyChars   = 4000
	MaxCommentLine        = 10_000_000
)

// Status is how an execution ended.
type Status string

// The statuses. Only completed publishes something.
const (
	StatusCompleted  Status = "completed"
	StatusQuestion   Status = "question"
	StatusIncomplete Status = "incomplete"
	StatusFailed     Status = "failed"
)

// ReasonCode says why an execution did not finish.
type ReasonCode string

// The reasons: the first two for incomplete, the others for failed.
const (
	ReasonTurnLimit ReasonCode = "turn_limit"
	ReasonTimeLimit ReasonCode = "time_limit"

	ReasonInvalidTask   ReasonCode = "invalid_task"
	ReasonClone         ReasonCode = "clone"
	ReasonHarness       ReasonCode = "harness"
	ReasonBudget        ReasonCode = "budget"
	ReasonNetwork       ReasonCode = "network"
	ReasonInvalidOutput ReasonCode = "invalid_output"
)

var (
	incompleteReasons = []ReasonCode{ReasonTurnLimit, ReasonTimeLimit}
	failedReasons     = []ReasonCode{ReasonInvalidTask, ReasonClone, ReasonHarness, ReasonBudget, ReasonNetwork, ReasonInvalidOutput}
)

// Severity of a review comment.
type Severity string

// The severities, from worst to mildest.
const (
	SeverityBlocker   Severity = "blocker"
	SeverityShouldFix Severity = "should-fix"
	SeverityNit       Severity = "nit"
)

// Result is what one execution sends when it ends.
type Result struct {
	ContractVersion int `json:"contractVersion"`
	// RunID and Execution repeat the task's.
	RunID     string `json:"runId"`
	Execution int    `json:"execution"`
	Status    Status `json:"status"`
	// Summary is for whoever asked: what was done, or how far it got.
	Summary string `json:"summary"`
	// Question is only for the status question.
	Question string `json:"question,omitempty"`
	// Reason is only for incomplete and failed.
	Reason *Reason `json:"reason,omitempty"`
	// Patch is a git format-patch series on the task's base commit; base64 in the JSON,
	// because a patch may not be valid UTF-8.
	Patch  []byte  `json:"patch,omitempty"`
	Review *Review `json:"review,omitempty"`
}

// Reason says why an execution did not finish.
type Reason struct {
	Code    ReasonCode `json:"code"`
	Message string     `json:"message"`
}

// Review is what review-pr produces. Summary is the text of the review on the PR.
type Review struct {
	Summary string `json:"summary"`
	// Comments must not be nil: a clean review has [].
	Comments []Comment `json:"comments"`
}

// Comment is about one line of the PR's new version.
type Comment struct {
	Path     string   `json:"path"`
	Line     int      `json:"line"`
	Severity Severity `json:"severity"`
	Body     string   `json:"body"`
}

// patchPattern is the first line of git format-patch, which plain git diff does not have.
var patchPattern = regexp.MustCompile(`^From [0-9a-f]{40} `)

// ReadResult reads and validates a result, up to MaxResultBytes. The caller still has to
// compare it with its task (MatchesTask).
func ReadResult(r io.Reader) (Result, error) {
	data, err := readLimited(r, MaxResultBytes)
	if err != nil {
		return Result{}, err
	}
	return decodeResult(data)
}

func decodeResult(data []byte) (Result, error) {
	var res Result
	if err := decode(data, &res); err != nil {
		return Result{}, err
	}
	if err := res.Validate(); err != nil {
		return Result{}, err
	}
	return res, nil
}

// Encode validates the result and returns its JSON.
func (r Result) Encode() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return encode(r, MaxResultBytes, func(data []byte) error {
		_, err := decodeResult(data)
		return err
	})
}

// Validate returns the first thing that breaks the contract.
func (r Result) Validate() error {
	if err := checkVersion(r.ContractVersion); err != nil {
		return err
	}
	if err := checkExecution(r.RunID, r.Execution); err != nil {
		return err
	}
	if err := r.validateStatus(); err != nil {
		return err
	}
	if err := checkText("/summary", r.Summary, MaxSummaryChars); err != nil {
		return err
	}
	if r.Question != "" {
		if err := checkText("/question", r.Question, MaxQuestionChars); err != nil {
			return err
		}
	}
	if r.Reason != nil {
		if err := checkText("/reason/message", r.Reason.Message, MaxReasonMessageChars); err != nil {
			return err
		}
	}
	if len(r.Patch) > 0 {
		if len(r.Patch) > MaxPatchBytes {
			return invalid("/patch", "has %d bytes (at most %d)", len(r.Patch), MaxPatchBytes)
		}
		if !patchPattern.Match(r.Patch) {
			return invalid("/patch", "is not a git format-patch series")
		}
	}
	if r.Review != nil {
		return r.Review.validate()
	}
	return nil
}

// validateStatus checks which fields go with each status.
func (r Result) validateStatus() error {
	hasPatch, hasReview := len(r.Patch) > 0, r.Review != nil
	if hasPatch && hasReview {
		return invalid("", "has both a patch and a review")
	}
	var reasons []ReasonCode
	switch r.Status {
	case StatusCompleted:
		if !hasPatch && !hasReview {
			return invalid("", "completed needs a patch or a review")
		}
	case StatusQuestion:
		if r.Question == "" {
			return invalid("/question", "is required when the status is question")
		}
	case StatusIncomplete:
		reasons = incompleteReasons
	case StatusFailed:
		reasons = failedReasons
	case "":
		return invalid("/status", "is required")
	default:
		return invalid("/status", "is not a known status")
	}
	if r.Status == StatusQuestion || r.Status == StatusFailed {
		if hasPatch {
			return invalid("/patch", "does not go with the status %s", r.Status)
		}
		if hasReview {
			return invalid("/review", "does not go with the status %s", r.Status)
		}
	}
	if r.Question != "" && r.Status != StatusQuestion {
		return invalid("/question", "does not go with the status %s", r.Status)
	}
	if reasons == nil {
		if r.Reason != nil {
			return invalid("/reason", "does not go with the status %s", r.Status)
		}
		return nil
	}
	if r.Reason == nil {
		return invalid("/reason", "is required when the status is %s", r.Status)
	}
	if !slices.Contains(reasons, r.Reason.Code) {
		return invalid("/reason/code", "is not a reason for %s", r.Status)
	}
	return nil
}

func (r Review) validate() error {
	if err := checkText("/review/summary", r.Summary, MaxReviewSummaryChars); err != nil {
		return err
	}
	if r.Comments == nil {
		return invalid("/review/comments", "is required ([] if there is none)")
	}
	if err := checkCount("/review/comments", len(r.Comments), MaxComments); err != nil {
		return err
	}
	for i, c := range r.Comments {
		at := fmt.Sprintf("/review/comments/%d", i)
		if err := checkText(at+"/path", c.Path, MaxCommentPathChars); err != nil {
			return err
		}
		if err := checkRange(at+"/line", c.Line, 1, MaxCommentLine); err != nil {
			return err
		}
		switch c.Severity {
		case SeverityBlocker, SeverityShouldFix, SeverityNit:
		default:
			return invalid(at+"/severity", "is not a known severity")
		}
		if err := checkText(at+"/body", c.Body, MaxCommentBodyChars); err != nil {
			return err
		}
	}
	return nil
}

// MatchesTask checks that a valid result answers this task: same run and execution, and the
// kind of output it asked for.
func (r Result) MatchesTask(t Task) error {
	switch {
	case r.RunID != t.RunID:
		return invalid("/runId", "is not the task's")
	case r.Execution != t.Execution:
		return invalid("/execution", "is not the task's")
	case len(r.Patch) > 0 && t.Output != OutputPatch:
		return invalid("/patch", "the task asked for a %s", t.Output)
	case r.Review != nil && t.Output != OutputReview:
		return invalid("/review", "the task asked for a %s", t.Output)
	}
	return nil
}
