package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

const otherID = "7f1c2a34-5b6d-4e7f-8a90-b1c2d3e4f507"

var (
	mine   = runs.ExecutionID{RunID: testID, Number: 1}
	theirs = runs.ExecutionID{RunID: otherID, Number: 1}
)

// fakeResults is the record: each execution's token is "token-<run>-<number>".
type fakeResults struct {
	mu      sync.Mutex
	known   map[string]*runs.Sent
	answers []string
	kept    []*runs.Delivery
	err     error
}

func tokenOf(id runs.ExecutionID) string { return fmt.Sprintf("token-%s-%d", id.RunID, id.Number) }

func newFakeResults() *fakeResults {
	f := &fakeResults{known: map[string]*runs.Sent{}}
	for _, id := range []runs.ExecutionID{mine, theirs} {
		f.known[tokenOf(id)] = &runs.Sent{ID: id, Status: runs.Running, Output: contract.OutputPatch}
	}
	return f
}

func (f *fakeResults) ByToken(_ context.Context, token string) (runs.Sent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return runs.Sent{}, f.err
	}
	if x := f.known[token]; x != nil {
		return *x, nil
	}
	return runs.Sent{}, runs.ErrNotFound
}

func (f *fakeResults) MarkTranscript(_ context.Context, id runs.ExecutionID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.known[tokenOf(id)]
	first := x.Status == runs.Running && !x.Transcript
	x.Transcript = x.Transcript || first
	return first, f.err
}

func (f *fakeResults) Answer(_ context.Context, id runs.ExecutionID, status runs.Status, reason string, d *runs.Delivery) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.known[tokenOf(id)]
	if f.err != nil || x.Status != runs.Running {
		return false, f.err
	}
	x.Status, x.Answered = status, true
	f.kept = append(f.kept, d)
	f.answers = append(f.answers, fmt.Sprintf("%s/%s/%s", id.RunID, status, reason))
	return true, nil
}

func failedResult(id runs.ExecutionID) string {
	return fmt.Sprintf(`{"contractVersion":1,"runId":%q,"execution":%d,"status":"failed","summary":"no","reason":{"code":"clone","message":"no"}}`, id.RunID, id.Number)
}

func send(h http.Handler, path, token, contentType string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, body)
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAnExecutionSendsItsTranscriptAndItsResult(t *testing.T) {
	f := newFixture(t)
	h := f.server.ResultsHandler()
	transcript := func(want int) {
		t.Helper()
		if rec := send(h, TranscriptPath(mine), tokenOf(mine), contract.TranscriptContentType, strings.NewReader("{}\n")); rec.Code != want {
			t.Fatalf("transcript: %d %s, want %d", rec.Code, rec.Body, want)
		}
	}
	result := func(want int) {
		t.Helper()
		if rec := send(h, ResultPath(mine), tokenOf(mine), contract.ResultContentType, strings.NewReader(failedResult(mine))); rec.Code != want {
			t.Fatalf("result: %d %s, want %d", rec.Code, rec.Body, want)
		}
	}
	transcript(204)
	transcript(409)
	result(204)
	result(409)
	transcript(409)
	if got := string(f.transcripts.Get(mine)); got != "{}\n" {
		t.Errorf("kept %q", got)
	}
	if want := testID + "/failed/clone"; len(f.sent.answers) != 1 || f.sent.answers[0] != want || f.woken != 1 {
		t.Errorf("answers %v, woken %d", f.sent.answers, f.woken)
	}
}

func TestTheResultsPortRefuses(t *testing.T) {
	big := func(n int) string { return strings.Repeat("a", n+1) }
	path, token := ResultPath(mine), tokenOf(mine)
	const js, nd = contract.ResultContentType, contract.TranscriptContentType
	for name, tc := range map[string]struct {
		path, token, contentType, body string
		code                           int
	}{
		"no token":                        {path, "", js, failedResult(mine), 401},
		"an unknown token":                {path, "x", js, failedResult(mine), 401},
		"the API's token":                 {path, testToken, js, failedResult(mine), 401},
		"another run's token":             {path, tokenOf(theirs), js, failedResult(mine), 401},
		"another run's token and result":  {path, tokenOf(theirs), js, failedResult(theirs), 401},
		"another run's result":            {path, token, js, failedResult(theirs), 400},
		"another execution's result":      {path, token, js, failedResult(runs.ExecutionID{RunID: testID, Number: 2}), 400},
		"another run's token, transcript": {TranscriptPath(mine), tokenOf(theirs), nd, "{}", 401},
		"another output": {path, token, js, `{"contractVersion":1,"runId":"` + testID + `","execution":1,"status":"completed","summary":"ok",
			"review":{"summary":"ok","comments":[]}}`, 400},
		"not JSON":                  {path, token, js, "{", 400},
		"an empty transcript":       {TranscriptPath(mine), token, nd, "", 400},
		"another content type":      {path, token, nd, failedResult(mine), 415},
		"a result over the limit":   {path, token, js, big(contract.MaxResultBytes), 413},
		"a transcript over it":      {TranscriptPath(mine), token, nd, big(contract.MaxTranscriptBytes), 413},
		"another path with a token": {"/v1/runs", token, js, body, 404},
		"a path that is not clean":  {"/x/.." + path, token, js, failedResult(mine), 404},
	} {
		// With its length, and without it as a chunked body.
		for _, r := range []io.Reader{strings.NewReader(tc.body), io.MultiReader(strings.NewReader(tc.body))} {
			f := newFixture(t)
			rec := send(f.server.ResultsHandler(), tc.path, tc.token, tc.contentType, r)
			if rec.Code != tc.code {
				t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, tc.code)
			}
			if len(f.sent.answers) != 0 || f.transcripts.Get(mine) != nil || f.woken != 0 {
				t.Errorf("%s: it left something", name)
			}
		}
	}
}

// Closed by the runtime (replaced after a lost node, for example): its token is worth nothing.
func TestAReplacedExecutionIsRefused(t *testing.T) {
	f := newFixture(t)
	f.sent.known[tokenOf(mine)].Status = runs.Failed
	h := f.server.ResultsHandler()
	if rec := send(h, ResultPath(mine), tokenOf(mine), contract.ResultContentType, strings.NewReader(failedResult(mine))); rec.Code != 401 {
		t.Errorf("result: %d", rec.Code)
	}
	if rec := send(h, TranscriptPath(mine), tokenOf(mine), contract.TranscriptContentType, strings.NewReader("{}")); rec.Code != 401 {
		t.Errorf("transcript: %d", rec.Code)
	}
}

type brokenReader struct{ io.Reader }

func (b brokenReader) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// A 400 would make the sandbox give up: only a body that arrived whole can break the contract.
func TestTheSandboxMustTryAgain(t *testing.T) {
	f := newFixture(t)
	h := f.server.ResultsHandler()
	post := func(r io.Reader) int {
		return send(h, ResultPath(mine), tokenOf(mine), contract.ResultContentType, r).Code
	}
	if code := post(brokenReader{strings.NewReader(failedResult(mine)[:30])}); code != 503 {
		t.Errorf("a body that was cut: %d", code)
	}
	f.sent.err = errors.New("connection refused to 10.0.0.1")
	rec := send(h, ResultPath(mine), tokenOf(mine), contract.ResultContentType, strings.NewReader(failedResult(mine)))
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "10.0.0.1") {
		t.Errorf("database down: %d %s", rec.Code, rec.Body)
	}
	f.sent.err = nil
	if code := post(strings.NewReader(failedResult(mine))); code != 204 {
		t.Errorf("then: %d", code)
	}
}

func TestOneBodyAtATimeForEachExecution(t *testing.T) {
	f := newFixture(t)
	h := f.server.ResultsHandler()
	in, out := io.Pipe()
	done := make(chan int)
	go func() {
		done <- send(h, TranscriptPath(mine), tokenOf(mine), contract.TranscriptContentType, in).Code
	}()
	if _, err := out.Write([]byte("{}")); err != nil { // the first one is being read
		t.Fatal(err)
	}
	if rec := send(h, ResultPath(mine), tokenOf(mine), contract.ResultContentType, strings.NewReader(failedResult(mine))); rec.Code != 429 {
		t.Errorf("the same execution: %d", rec.Code)
	}
	if rec := send(h, ResultPath(theirs), tokenOf(theirs), contract.ResultContentType, strings.NewReader(failedResult(theirs))); rec.Code != 204 {
		t.Errorf("another execution: %d", rec.Code)
	}
	_ = out.Close()
	if code := <-done; code != 204 {
		t.Errorf("the first one: %d", code)
	}
}

// Nothing a sandbox sends goes to the log or comes back in an answer.
func TestNothingUntrustedIsRepeated(t *testing.T) {
	var log bytes.Buffer
	f := newFixture(t)
	f.results.log = slog.New(slog.NewJSONHandler(&log, nil))
	h := f.server.ResultsHandler()
	const planted = "PLANTED"
	bad := strings.Replace(failedResult(mine), `"clone"`, `"`+planted+`"`, 1)
	rec := send(h, ResultPath(mine), tokenOf(mine), contract.ResultContentType, strings.NewReader(bad))
	send(h, TranscriptPath(mine), tokenOf(mine), contract.TranscriptContentType, strings.NewReader(planted))
	send(h, ResultPath(mine), tokenOf(mine), contract.ResultContentType, strings.NewReader(strings.ReplaceAll(failedResult(mine), `"no"`, `"`+planted+`"`)))
	if out := log.String() + rec.Body.String(); strings.Contains(out, planted) || strings.Contains(out, tokenOf(mine)) || !strings.Contains(out, "result received") {
		t.Errorf("%s", out)
	}
}

func TestTranscriptsKeepsTheLastOnes(t *testing.T) {
	var kept Transcripts
	id := func(n int) runs.ExecutionID { return runs.ExecutionID{RunID: testID, Number: n} }
	for n := range maxTranscripts + 1 {
		kept.put(id(n), []byte{byte(n)})
	}
	if kept.Get(id(0)) != nil || kept.Get(id(1)) == nil || len(kept.kept) != maxTranscripts {
		t.Errorf("%v", kept.kept)
	}
}

// A real server with small limits: a source that opens too many connections loses them, and
// the ones it had still work.
func TestConnectionsHaveALimit(t *testing.T) {
	f := newFixture(t)
	refusals := make(chan struct{}, 100)
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f.server.ResultsHandler(), ReadHeaderTimeout: time.Minute}
	go func() {
		_ = srv.Serve(&limitListener{Listener: inner, total: 3, perSource: 2, refused: func() { refusals <- struct{}{} }, open: map[string]int{}})
	}()
	t.Cleanup(func() { _ = srv.Close() })
	dial := func() net.Conn {
		conn, err := net.Dial("tcp", inner.Addr().String())
		if errors.Is(err, syscall.ECONNRESET) {
			return nil // refused so soon that it did not even open
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		return conn
	}
	works := func(conn net.Conn) bool {
		if conn == nil {
			return false
		}
		_, _ = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == 404
	}
	first, second := dial(), dial()
	for range 20 {
		if conn := dial(); works(conn) {
			t.Fatal("a connection over the limit works")
		}
	}
	if len(refusals) != 20 {
		t.Errorf("%d refusals", len(refusals))
	}
	if !works(first) || !works(second) { // the 404 closes them: their places are free again
		t.Fatal("the connections that were open do not work")
	}
	for deadline := time.Now().Add(5 * time.Second); !works(dial()); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the places are not given back")
		}
	}
}

func TestTheTotalOfConnectionsHasALimit(t *testing.T) {
	l := &limitListener{total: 3, perSource: 2, open: map[string]int{}}
	got := []bool{l.take("a"), l.take("a"), l.take("a"), l.take("b"), l.take("b"), l.take("c")}
	if want := []bool{true, true, false, true, false, false}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%v, want %v", got, want)
	}
	l.give("a")
	if !l.take("c") || l.sum != 3 || len(l.open) != 3 {
		t.Errorf("%+v", l.open)
	}
}

// The execution is closed while its body arrives: a retry must hear that the first one arrived.
func TestAResultThatComesLate(t *testing.T) {
	for want, answered := range map[int]bool{409: true, 401: false} {
		f := newFixture(t)
		in, out := io.Pipe()
		done := make(chan int)
		go func() {
			done <- send(f.server.ResultsHandler(), ResultPath(mine), tokenOf(mine), contract.ResultContentType, in).Code
		}()
		_, _ = out.Write([]byte(failedResult(mine)))
		f.sent.mu.Lock()
		f.sent.known[tokenOf(mine)].Status, f.sent.known[tokenOf(mine)].Answered = runs.Failed, answered
		f.sent.mu.Unlock()
		_ = out.Close()
		if code := <-done; code != want {
			t.Errorf("%d, want %d", code, want)
		}
	}
}

// Closing the connection early must not avoid the wait, nor cut a query halfway.
func TestLeavingEarlyAvoidsNothing(t *testing.T) {
	f := newFixture(t)
	f.results.delay = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, "POST", ResultPath(mine), strings.NewReader(""))
	req.Header.Set("Authorization", "Bearer x")
	rec := httptest.NewRecorder()
	start := time.Now()
	f.server.ResultsHandler().ServeHTTP(rec, req)
	if took := time.Since(start); took < f.results.delay || rec.Code != 401 {
		t.Errorf("%d after %s", rec.Code, took)
	}
	if err := f.results.ask(ctx, func(ctx context.Context) error { return ctx.Err() }); err != nil {
		t.Error(err)
	}
}

func TestRefusalsAreSlow(t *testing.T) {
	f := newFixture(t)
	f.results.delay = 50 * time.Millisecond
	h := f.server.ResultsHandler()
	start := time.Now()
	rec := send(h, ResultPath(mine), "x", contract.ResultContentType, strings.NewReader(""))
	if rec.Code != 401 || time.Since(start) < f.results.delay || rec.Header().Get("Connection") != "close" {
		t.Errorf("%d after %s", rec.Code, time.Since(start))
	}
}

// Only a whole patch of an agent that publishes is kept. Nothing of the others, noop's included, can
// ever become a pull request.
func TestOnlyWhatCanBePublishedIsKept(t *testing.T) {
	patch := base64.StdEncoding.EncodeToString([]byte("From " + strings.Repeat("0", 40) + " Mon Sep 17 00:00:00 2001\n"))
	for name, tc := range map[string]struct {
		agent, status, more string
		kept                bool
	}{
		"publishes":      {"publisher", "completed", "", true},
		"does not":       {"noop", "completed", "", false},
		"is not there":   {"gone", "completed", "", false},
		"was incomplete": {"publisher", "incomplete", `,"reason":{"code":"turn_limit","message":"x"}`, false},
	} {
		f := newFixture(t)
		f.sent.known[tokenOf(mine)].Agent = tc.agent
		body := fmt.Sprintf(`{"contractVersion":1,"runId":%q,"execution":1,"status":%q,"summary":"Done","patch":%q%s}`, mine.RunID, tc.status, patch, tc.more)
		if res := send(f.server.ResultsHandler(), ResultPath(mine), tokenOf(mine), "application/json", strings.NewReader(body)); res.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", name, res.Code, res.Body)
		}
		if d := f.sent.kept[0]; (d != nil) != tc.kept || d != nil && (d.Summary != "Done" || !strings.HasPrefix(string(d.Patch), "From 0")) {
			t.Errorf("%s: kept %+v", name, d)
		}
	}
}
