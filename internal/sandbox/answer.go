package sandbox

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

// answer is what the model fills in, with the schema of answerSchema.
type answer struct {
	Status   contract.Status  `json:"status"`
	Summary  string           `json:"summary"`
	Question string           `json:"question"`
	Review   *contract.Review `json:"review"`
}

// answerSchema is for the harness, which makes the model try again if it does not follow it.
// The limits are the contract's.
func answerSchema(o contract.Output) (string, error) {
	type object = map[string]any
	text := func(limit int) object {
		return object{"type": "string", "minLength": 1, "maxLength": limit}
	}
	shape := func(required []string, properties object) object {
		return object{"type": "object", "additionalProperties": false, "required": required, "properties": properties}
	}
	properties := object{
		"status":   object{"type": "string", "enum": []contract.Status{contract.StatusCompleted, contract.StatusQuestion}},
		"summary":  text(contract.MaxSummaryChars),
		"question": text(contract.MaxQuestionChars),
	}
	if o == contract.OutputReview {
		properties["review"] = shape([]string{"summary", "comments"}, object{
			"summary": text(contract.MaxReviewSummaryChars),
			"comments": object{"type": "array", "maxItems": contract.MaxComments,
				"items": shape([]string{"path", "line", "severity", "body"}, object{
					"path":     text(contract.MaxCommentPathChars),
					"line":     object{"type": "integer", "minimum": 1, "maximum": contract.MaxCommentLine},
					"severity": object{"type": "string", "enum": []contract.Severity{contract.SeverityBlocker, contract.SeverityShouldFix, contract.SeverityNit}},
					"body":     text(contract.MaxCommentBodyChars),
				})},
		})
	}
	data, err := json.Marshal(shape([]string{"status", "summary"}, properties), json.Deterministic(true))
	return string(data), err
}

// readAnswer checks what the schema cannot say: which fields go with each status.
func readAnswer(data jsontext.Value, o contract.Output) (answer, error) {
	var a answer
	if len(data) == 0 {
		return a, errors.New("the agent ended without an answer")
	}
	if err := json.Unmarshal(data, &a, jsontext.AllowInvalidUTF8(true)); err != nil {
		return a, fmt.Errorf("the agent's answer cannot be read: %w", err)
	}
	a.Summary = clean(a.Summary, contract.MaxSummaryChars)
	a.Question = clean(a.Question, contract.MaxQuestionChars)
	if a.Summary == "" {
		return a, errors.New("the agent's answer has no summary")
	}
	switch a.Status {
	case contract.StatusQuestion:
		if a.Question == "" {
			return a, errors.New("the agent asks, but its answer has no question")
		}
		a.Review = nil
	case contract.StatusCompleted:
		a.Question = ""
		if o == contract.OutputPatch {
			a.Review = nil
			break
		}
		if a.Review == nil {
			return a, errors.New("the agent's answer has no review")
		}
		// Only what the contract cannot carry is cleaned. A review over its limits is refused.
		a.Review.Summary = clean(a.Review.Summary, -1)
		if a.Review.Comments == nil {
			a.Review.Comments = []contract.Comment{}
		}
		for i := range a.Review.Comments {
			a.Review.Comments[i].Body = clean(a.Review.Comments[i].Body, -1)
		}
	default:
		return a, fmt.Errorf("the agent's answer has an unknown status %q", clean(string(a.Status), 50))
	}
	return a, nil
}

// clean leaves a text the contract accepts: valid Unicode, without NUL, and at most limit
// characters (no limit if it is negative).
func clean(s string, limit int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", ""))
	if limit < 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}
