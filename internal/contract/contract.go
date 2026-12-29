// Package contract is the versioned contract between the runtime and the sandbox (plan D22
// in kruzer-platform): the task that goes in, and the result and the transcript that come
// out. docs/sandbox-contract.md explains it; v1/ has the JSON Schemas and the examples both
// sides are tested against.
//
// Everything a sandbox sends is untrusted: this package only checks its shape. Applying the
// patch, looking at the tree it leaves and filtering secrets are the caller's job.
package contract

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Version is the only contractVersion this package reads and writes.
const Version = 1

// Limits in bytes of each whole document, applied while reading it.
const (
	// MaxTaskBytes leaves room for the tokens: a Kubernetes Secret holds 1 MiB at most.
	MaxTaskBytes = 768 << 10
	// MaxResultBytes fits the largest patch, in base64, and its texts.
	MaxResultBytes = 3 << 20
	// MaxTranscriptBytes is for the transcript as sent, uncompressed.
	MaxTranscriptBytes = 8 << 20
)

// What the sandbox finds when it starts.
const (
	// Dir is where the per-run Secret is mounted, read-only.
	Dir = "/run/kruzer"
	// TaskFile, in Dir, is the task.
	TaskFile = "task.json"
	// ResultTokenFile, in Dir, is the bearer token of both POSTs, valid for one execution.
	ResultTokenFile = "result-token" // #nosec G101 -- a file name
	// GitHubTokenFile, in Dir, reads the repo. It exists only if the repo is private.
	GitHubTokenFile = "github-token" // #nosec G101 -- a file name

	// EnvLLMURL is the base URL of the model gateway.
	EnvLLMURL = "KRUZER_LLM_URL"
	// EnvLLMKey is the agent's key for the model gateway.
	EnvLLMKey = "KRUZER_LLM_KEY"
	// EnvMCPURL is the platform's MCP server for agents.
	EnvMCPURL = "KRUZER_MCP_URL"
	// EnvMCPToken is the token of the platform's MCP server.
	EnvMCPToken = "KRUZER_MCP_TOKEN" // #nosec G101 -- a variable name
)

// Content types of the two POSTs.
const (
	ResultContentType     = "application/json"
	TranscriptContentType = "application/x-ndjson"
)

// ErrTooLarge means that a document is over its limit in bytes.
var ErrTooLarge = errors.New("over the size limit")

// Error says which part of a document breaks the contract.
type Error struct {
	At      string // JSON Pointer; empty for the whole document
	Problem string
}

func (e *Error) Error() string {
	if e.At == "" {
		return e.Problem
	}
	return e.At + ": " + e.Problem
}

func invalid(at, format string, args ...any) error {
	return &Error{At: at, Problem: fmt.Sprintf(format, args...)}
}

// ReadTranscript reads a transcript, up to MaxTranscriptBytes. It does not parse it: it is
// untrusted text, and one that was cut is still useful.
func ReadTranscript(r io.Reader) ([]byte, error) {
	data, err := readLimited(r, MaxTranscriptBytes)
	if err == nil && len(data) == 0 {
		return nil, invalid("", "the transcript is empty")
	}
	return data, err
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w of %d bytes", ErrTooLarge, limit)
	}
	return data, nil
}

// decode is strict on purpose, so that Go accepts nothing that the schemas refuse: names
// match exactly, and unknown or repeated ones are errors.
func decode(data []byte, out any) error {
	if err := scan(data); err != nil {
		return err
	}
	// The version goes first: another version has other fields, and "unknown field" would
	// hide the real problem.
	var head struct {
		Version *int `json:"contractVersion"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return fmt.Errorf("decoding the document: %w", err)
	}
	if head.Version == nil {
		return invalid("/contractVersion", "is required")
	}
	if err := checkVersion(*head.Version); err != nil {
		return err
	}
	if err := json.Unmarshal(data, out, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("decoding the document: %w", err)
	}
	return nil
}

// scan refuses what a decoded Go value can no longer show: null and "" look like an absent
// field. It also refuses NUL, which Postgres cannot store as text.
func scan(data []byte) error {
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("not valid JSON: %w", err)
		}
		switch tok.Kind() {
		case jsontext.KindNull:
			return invalid(string(dec.StackPointer()), "is null: leave the field out")
		case jsontext.KindString:
			s := tok.String()
			if s == "" {
				return invalid(string(dec.StackPointer()), "is empty: leave the field out")
			}
			if strings.ContainsRune(s, 0) {
				return invalid(string(dec.StackPointer()), "contains a NUL character")
			}
		}
	}
}

// encode writes a document its own reader accepts, or fails.
func encode(doc any, limit int, check func([]byte) error) ([]byte, error) {
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encoding the document: %w", err)
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%w of %d bytes", ErrTooLarge, limit)
	}
	if err := check(data); err != nil {
		return nil, err
	}
	return data, nil
}

func checkVersion(v int) error {
	if v != Version {
		return invalid("/contractVersion", "%d is not supported (expected %d)", v, Version)
	}
	return nil
}

// checkText checks a required text. Limits are in characters, as JSON Schema counts them.
func checkText(at, s string, limit int) error {
	if s == "" {
		return invalid(at, "is required")
	}
	if n := utf8.RuneCountInString(s); n > limit {
		return invalid(at, "has %d characters (at most %d)", n, limit)
	}
	return nil
}

func checkCount(at string, n, limit int) error {
	if n > limit {
		return invalid(at, "has %d items (at most %d)", n, limit)
	}
	return nil
}

func checkRange(at string, n, low, high int) error {
	if n < low || n > high {
		return invalid(at, "must be between %d and %d", low, high)
	}
	return nil
}
