package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

const (
	// maxBodies are read at once: one for each execution that can run.
	maxBodies = 2
	// maxLookups ask the database at once, so that a sandbox cannot take the connections that
	// the queue and the API need.
	maxLookups = 2
	// refusalDelay goes before every answer that is not a 204. With the limit of connections, it
	// is what keeps a sandbox from asking thousands of times per second.
	refusalDelay = time.Second
)

// ResultRecord is what the results' port needs from the record of runs.
type ResultRecord interface {
	// ByToken returns runs.ErrNotFound for a token nobody has.
	ByToken(ctx context.Context, token string) (runs.Sent, error)
	MarkTranscript(context.Context, runs.ExecutionID) (bool, error)
	Answer(ctx context.Context, id runs.ExecutionID, status runs.Status, reason string, d *runs.Delivery) (bool, error)
}

// Results takes what the sandboxes send, as docs/sandbox-contract.md says. Everything in it is
// untrusted: no answer and no log line repeats any of it.
type Results struct {
	record      ResultRecord
	agents      map[string]agent.Definition
	transcripts *Transcripts
	wake        func()
	log         *slog.Logger
	delay       time.Duration
	lookups     chan struct{}

	mu   sync.Mutex
	busy map[runs.ExecutionID]bool // executions whose body is being read
}

// NewResults returns the results' side. wake is called after each result.
func NewResults(record ResultRecord, agents map[string]agent.Definition, transcripts *Transcripts, wake func(), log *slog.Logger) *Results {
	return &Results{
		record: record, agents: agents, transcripts: transcripts, wake: wake, log: log, delay: refusalDelay,
		lookups: make(chan struct{}, maxLookups), busy: map[runs.ExecutionID]bool{},
	}
}

// ResultPath is where an execution sends its result.
func ResultPath(id runs.ExecutionID) string { return executionPath(id) + "/result" }

// TranscriptPath is where it sends its transcript.
func TranscriptPath(id runs.ExecutionID) string { return executionPath(id) + "/transcript" }

func executionPath(id runs.ExecutionID) string {
	return "/v1/executions/" + id.RunID + "/" + strconv.Itoa(id.Number)
}

// refusal is an answer that is not a 204.
type refusal struct {
	code    int
	message string
}

func (r *refusal) Error() string { return r.message }

var (
	errToken   = &refusal{http.StatusUnauthorized, "the token is not valid for this execution"}
	errSent    = &refusal{http.StatusConflict, "this execution already sent it"}
	errRecord  = &refusal{http.StatusServiceUnavailable, "the record of runs does not answer, try again"}
	errCut     = &refusal{http.StatusServiceUnavailable, "the body did not arrive whole, try again"}
	errBusy    = &refusal{http.StatusTooManyRequests, "another body is being read, try again"}
	errType    = &refusal{http.StatusUnsupportedMediaType, "this is not the content type of the contract"}
	errTooLong = &refusal{http.StatusRequestEntityTooLarge, "the body is over the limit"}
	errInvalid = &refusal{http.StatusBadRequest, "the body breaks the contract"}
)

// errLate means that the execution could send it when the body started, and not any more.
var errLate = errors.New("too late")

// receive answers 204 if take accepts the body, and otherwise what went wrong.
func (s *Results) receive(contentType string, limit int64, transcript bool, take func(context.Context, runs.Sent, io.Reader) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := s.check(r, contentType, limit, transcript, take)
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		no := errRecord
		if !errors.As(err, &no) {
			s.log.Error("the record of runs did not answer", "error", err)
		}
		writeError(w, no.code, no.message)
	})
}

// check does everything that needs no body before it reads the body.
func (s *Results) check(r *http.Request, contentType string, limit int64, transcript bool, take func(context.Context, runs.Sent, io.Reader) error) error {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return errToken
	}
	x, err := s.standing(r.Context(), token, transcript)
	if err != nil {
		return err
	}
	if r.PathValue("run") != x.ID.RunID || r.PathValue("number") != strconv.Itoa(x.ID.Number) {
		return errToken
	}
	if got, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || got != contentType {
		return errType
	}
	if r.ContentLength > limit {
		return errTooLong
	}
	if !s.reserve(x.ID) {
		return errBusy
	}
	defer s.free(x.ID)
	body := &watchedReader{Reader: r.Body}
	err = take(r.Context(), x, body)
	if body.err != nil {
		return errCut // whatever the reader of the contract made of the part that arrived
	}
	if errors.Is(err, errLate) { // closed while the body arrived: by an earlier try, or by the runtime
		if _, err = s.standing(r.Context(), token, transcript); err == nil {
			err = errRecord
		}
	}
	return err
}

// standing returns the execution of a token that can still send a transcript, or a result.
func (s *Results) standing(ctx context.Context, token string, transcript bool) (x runs.Sent, err error) {
	err = s.ask(ctx, func(ctx context.Context) (err error) {
		x, err = s.record.ByToken(ctx, token)
		return err
	})
	switch {
	case errors.Is(err, runs.ErrNotFound):
		return x, errToken
	case err != nil:
		return x, err
	case x.Answered, x.Status == runs.Running && transcript && x.Transcript:
		return x, errSent
	case x.Status != runs.Running: // replaced, or closed by the runtime
		return x, errToken
	}
	return x, nil
}

func (s *Results) ask(ctx context.Context, f func(context.Context) error) error {
	// Not cut when the sandbox closes its connection: each query stopped halfway costs a
	// connection to the database, and a sandbox could cause thousands per second.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	select {
	case s.lookups <- struct{}{}:
		defer func() { <-s.lookups }()
		return f(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Results) reserve(id runs.ExecutionID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] || len(s.busy) >= maxBodies {
		return false
	}
	s.busy[id] = true
	return true
}

func (s *Results) free(id runs.ExecutionID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.busy, id)
}

func (s *Results) transcript(ctx context.Context, x runs.Sent, body io.Reader) error {
	data, err := contract.ReadTranscript(body)
	if err != nil {
		return refused(err)
	}
	var first bool
	if err := s.ask(ctx, func(ctx context.Context) (err error) {
		first, err = s.record.MarkTranscript(ctx, x.ID)
		return err
	}); err != nil {
		return err
	}
	if !first {
		return errLate
	}
	s.transcripts.put(x.ID, data)
	s.log.Info("transcript received", "run", x.ID.RunID, "execution", x.ID.Number, "bytes", len(data))
	return nil
}

func (s *Results) result(ctx context.Context, x runs.Sent, body io.Reader) error {
	res, err := contract.ReadResult(body)
	if err == nil {
		err = res.MatchesTask(contract.Task{RunID: x.ID.RunID, Execution: x.ID.Number, Output: x.Output})
	}
	if err != nil {
		return refused(err)
	}
	reason := ""
	if res.Reason != nil {
		reason = string(res.Reason.Code) // one of the contract's codes: its message is untrusted
	}
	// Only a whole patch of an agent that publishes is kept: nothing else can become a pull request.
	var delivery *runs.Delivery
	if res.Status == contract.StatusCompleted && len(res.Patch) > 0 && s.agents[x.Agent].Publish {
		delivery = &runs.Delivery{Patch: res.Patch, Summary: res.Summary}
	}
	var first bool
	if err := s.ask(ctx, func(ctx context.Context) (err error) {
		first, err = s.record.Answer(ctx, x.ID, runs.Status(res.Status), reason, delivery)
		return err
	}); err != nil {
		return err
	}
	if !first {
		return errLate
	}
	s.log.Info("result received", "run", x.ID.RunID, "execution", x.ID.Number, "status", res.Status, "reason", reason, "patchBytes", len(res.Patch))
	s.wake()
	return nil
}

func refused(err error) error {
	if errors.Is(err, contract.ErrTooLarge) {
		return errTooLong
	}
	return errInvalid
}

// watchedReader remembers that the body did not arrive whole: that is not a broken contract, and
// the sandbox must send it again.
type watchedReader struct {
	io.Reader
	err error
}

func (r *watchedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// slowRefusals delays every answer that is not a 204, and closes its connection.
func slowRefusals(delay time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&slowRefusal{ResponseWriter: w, delay: delay}, r)
	})
}

type slowRefusal struct {
	http.ResponseWriter
	delay time.Duration
}

func (w *slowRefusal) WriteHeader(code int) {
	if code != http.StatusNoContent {
		w.Header().Set("Connection", "close")
		time.Sleep(w.delay) // also if the sandbox is gone, or leaving early would avoid it
	}
	w.ResponseWriter.WriteHeader(code)
}
