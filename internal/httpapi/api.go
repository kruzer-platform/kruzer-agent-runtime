package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

const (
	// MinTokenChars is the shortest token the API accepts as its own: an empty or cut Secret
	// must stop the runtime, not open it.
	MinTokenChars = 32
	// JSON can escape a character in 12 bytes: two \uXXXX, for an emoji.
	// maxRequestBytes is for the request as it travels in the task: with the longest prompt it
	// still fits in contract.MaxTaskBytes.
	maxRequestBytes = 512 << 10
	maxBodyBytes    = 12*contract.MaxUntrustedContentChars + 4<<10
	listLimit       = 50
	// recordTimeout, without the time to read the body, is on this side: a connection to a node that vanished never answers.
	recordTimeout = 10 * time.Second
)

var (
	repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)
	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// Record is what the API needs from the record of runs.
type Record interface {
	Create(context.Context, runs.Request) (runs.Run, error)
	Get(ctx context.Context, id string) (runs.Run, error)
	List(ctx context.Context, limit int) ([]runs.Run, error)
}

// API starts runs and shows them, for whoever has its token.
type API struct {
	tokenHash [sha256.Size]byte
	record    Record
	agents    map[string]agent.Definition
	wake      func()
	log       *slog.Logger
}

// NewAPI returns the API. wake is called after each new run.
func NewAPI(token string, record Record, agents map[string]agent.Definition, wake func(), log *slog.Logger) (*API, error) {
	if len(token) < MinTokenChars || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, fmt.Errorf("the API's token must have at least %d printable characters", MinTokenChars)
	}
	return &API{tokenHash: sha256.Sum256([]byte(token)), record: record, agents: agents, wake: wake, log: log}, nil
}

func (a *API) authenticated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		hash := sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(hash[:], a.tokenHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "a valid token is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}

// runJSON is a run as the API shows it.
type runJSON struct {
	ID         string      `json:"id"`
	Agent      string      `json:"agent"`
	Trigger    string      `json:"trigger"`
	Requester  string      `json:"requester"`
	Repo       string      `json:"repo"`
	Status     runs.Status `json:"status"`
	Reason     string      `json:"reason,omitempty"`
	Execution  int         `json:"execution"`
	CreatedAt  time.Time   `json:"createdAt"`
	StartedAt  *time.Time  `json:"startedAt,omitempty"`
	FinishedAt *time.Time  `json:"finishedAt,omitempty"`
	Branch     string      `json:"branch,omitempty"`
	PullURL    string      `json:"pullRequest,omitempty"`
	FixRounds  int         `json:"fixRounds"`
}

func toJSON(r runs.Run) runJSON {
	return runJSON{r.ID, r.Agent, r.Trigger, r.Requester, r.Repo, r.Status, r.Reason, r.Execution,
		r.CreatedAt, r.StartedAt, r.FinishedAt, r.Branch, r.PullURL, r.FixRounds}
}

func (a *API) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Agent   string `json:"agent"`
		Repo    string `json:"repo"`
		Request string `json:"request"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(&body)
	if err == nil {
		if _, err = dec.Token(); errors.Is(err, io.EOF) {
			err = nil
		} else if err == nil {
			err = errors.New("more than one document")
		}
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "the body is too large")
			return
		}
		writeError(w, http.StatusBadRequest, "the body must be a JSON object with agent, repo and request")
		return
	}
	def, known := a.agents[body.Agent]
	switch {
	case !known:
		writeError(w, http.StatusBadRequest, "there is no such agent")
		return
	case !def.Allows(agent.TriggerAPI):
		writeError(w, http.StatusBadRequest, "this agent is not started through the API")
		return
	case !repoPattern.MatchString(body.Repo):
		writeError(w, http.StatusBadRequest, "repo must be owner/name")
		return
	// The limits of the contract, where the request travels as untrusted content.
	case body.Request == "" || strings.ContainsRune(body.Request, 0) || utf8.RuneCountInString(body.Request) > contract.MaxUntrustedContentChars:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("request must have 1 to %d characters, without NUL", contract.MaxUntrustedContentChars))
		return
	}
	if data, err := json.Marshal(body.Request); err != nil || len(data) > maxRequestBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request must have at most %d bytes", maxRequestBytes))
		return
	}
	// The requester is not a field: nothing would prove it.
	ctx, cancel := context.WithTimeout(r.Context(), recordTimeout)
	defer cancel()
	run, err := a.record.Create(ctx, runs.Request{
		Agent: def.Name, Trigger: string(agent.TriggerAPI), Requester: "api", Repo: body.Repo, Text: body.Request,
	})
	if errors.Is(err, runs.ErrQueueFull) {
		writeError(w, http.StatusTooManyRequests, "the queue is full, try again later")
		return
	}
	if err != nil {
		a.unavailable(w, err)
		return
	}
	a.log.Info("run queued", "run", run.ID, "agent", run.Agent, "repo", run.Repo)
	a.wake()
	w.Header().Set("Location", "/v1/runs/"+run.ID)
	writeJSON(w, http.StatusCreated, toJSON(run))
}

func (a *API) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		writeError(w, http.StatusNotFound, "there is no such run")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), recordTimeout)
	defer cancel()
	run, err := a.record.Get(ctx, id)
	switch {
	case errors.Is(err, runs.ErrNotFound):
		writeError(w, http.StatusNotFound, "there is no such run")
	case err != nil:
		a.unavailable(w, err)
	default:
		writeJSON(w, http.StatusOK, toJSON(run))
	}
}

func (a *API) list(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), recordTimeout)
	defer cancel()
	list, err := a.record.List(ctx, listLimit)
	if err != nil {
		a.unavailable(w, err)
		return
	}
	out := make([]runJSON, 0, len(list))
	for _, run := range list {
		out = append(out, toJSON(run))
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": out})
}

func (a *API) unavailable(w http.ResponseWriter, err error) {
	a.log.Error("the record of runs did not answer", "error", err)
	writeError(w, http.StatusServiceUnavailable, "the record of runs does not answer, try again")
}
