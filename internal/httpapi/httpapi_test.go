package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

const (
	testID = "6f1c2a34-5b6d-4e7f-8a90-b1c2d3e4f506"
	body   = `{"agent":"demo","repo":"kruzer-platform/demo","request":"Say hello"}`
)

// Built here so that no scanner takes it for a real one.
var testToken = strings.Repeat("t0", MinTokenChars/2)

type fakeRecord struct {
	created []runs.Request
	err     error
}

func (f *fakeRecord) Create(_ context.Context, r runs.Request) (runs.Run, error) {
	if f.err != nil {
		return runs.Run{}, f.err
	}
	f.created = append(f.created, r)
	return runs.Run{ID: testID, Agent: r.Agent, Status: runs.Queued}, nil
}

func (f *fakeRecord) Get(_ context.Context, id string) (runs.Run, error) {
	if f.err == nil && id != testID {
		return runs.Run{}, runs.ErrNotFound
	}
	return runs.Run{ID: id, Status: runs.Running}, f.err
}

func (f *fakeRecord) List(context.Context, int) ([]runs.Run, error) {
	return []runs.Run{{ID: testID}}, f.err
}

type fixture struct {
	record *fakeRecord
	woken  int
	ready  error
	server *Server

	sent        *fakeResults
	transcripts *Transcripts
	results     *Results
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{record: &fakeRecord{}, sent: newFakeResults(), transcripts: &Transcripts{}}
	log := slog.New(slog.DiscardHandler)
	f.results = NewResults(f.sent, map[string]agent.Definition{"publisher": {Name: "publisher", Publish: true}}, f.transcripts, func() { f.woken++ }, log)
	f.results.delay = 0
	api, err := NewAPI(testToken, f.record, map[string]agent.Definition{
		"demo":  {Name: "demo", Triggers: []agent.Trigger{agent.TriggerAPI}},
		"slack": {Name: "slack", Triggers: []agent.Trigger{agent.TriggerSlack}},
	}, func() { f.woken++ }, log)
	if err != nil {
		t.Fatal(err)
	}
	f.server = New(api, f.results, func(context.Context) error { return f.ready }, nil, log)
	return f
}

func do(h http.Handler, method, path, authorization, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAPINeedsTheToken(t *testing.T) {
	f := newFixture(t)
	h := f.server.Handler()
	for _, authorization := range []string{
		"", "Bearer", "Bearer ", testToken, "Basic " + testToken, "bearer " + testToken,
		"Bearer " + testToken + "x", "Bearer " + testToken[1:], "Bearer  " + testToken,
	} {
		for _, req := range []struct{ method, path string }{
			{"POST", "/v1/runs"}, {"GET", "/v1/runs"}, {"GET", "/v1/runs/" + testID}, {"DELETE", "/v1/runs"}, {"GET", "/v1/other"},
		} {
			if rec := do(h, req.method, req.path, authorization, body); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with %d characters of authorization: %d", req.method, req.path, len(authorization), rec.Code)
			}
		}
	}
	if len(f.record.created) != 0 || f.woken != 0 {
		t.Fatal("a refused call created a run")
	}
	if rec := do(h, "POST", "/v1/runs", "Bearer "+testToken, body); rec.Code != http.StatusCreated {
		t.Fatalf("with the token: %d %s", rec.Code, rec.Body)
	}
}

func TestAPIRefusesAWeakToken(t *testing.T) {
	for _, token := range []string{"", testToken[1:], testToken + "\n", testToken + " x"} {
		if _, err := NewAPI(token, nil, nil, nil, nil); err == nil {
			t.Errorf("accepted a token of %d characters", len(token))
		} else if token != "" && strings.Contains(err.Error(), token) {
			t.Error("the error shows the token")
		}
	}
}

func TestCreate(t *testing.T) {
	f := newFixture(t)
	rec := do(f.server.Handler(), "POST", "/v1/runs", "Bearer "+testToken, body)
	if rec.Code != http.StatusCreated || rec.Header().Get("Location") != "/v1/runs/"+testID {
		t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	want := runs.Request{Agent: "demo", Trigger: "api", Requester: "api", Repo: "kruzer-platform/demo", Text: "Say hello"}
	if len(f.record.created) != 1 || f.record.created[0] != want || f.woken != 1 {
		t.Fatalf("created %+v, woken %d", f.record.created, f.woken)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got["id"] != testID || got["status"] != "queued" {
		t.Fatalf("%v %v", got, err)
	}
}

// As long as the contract allows, and escaped as JSON may.
func TestCreateTakesTheLongestRequest(t *testing.T) {
	long := strings.Repeat(`\u0061`, contract.MaxUntrustedContentChars)
	f := newFixture(t)
	if rec := do(f.server.Handler(), "POST", "/v1/runs", "Bearer "+testToken, `{"agent":"demo","repo":"a/b","request":"`+long+`"}`); rec.Code != 201 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestCreateRefuses(t *testing.T) {
	long := strings.Repeat("a", contract.MaxUntrustedContentChars+1)
	for name, tc := range map[string]struct {
		body string
		code int
	}{
		"not JSON":        {"{", 400},
		"text after it":   {body + "garbage", 400},
		"two documents":   {body + body, 400},
		"unknown field":   {`{"agent":"demo","repo":"a/b","request":"x","requester":"juank"}`, 400},
		"unknown agent":   {`{"agent":"other","repo":"a/b","request":"x"}`, 400},
		"another trigger": {`{"agent":"slack","repo":"a/b","request":"x"}`, 400},
		"a URL as repo":   {`{"agent":"demo","repo":"https://github.com/a/b","request":"x"}`, 400},
		"no request":      {`{"agent":"demo","repo":"a/b"}`, 400},
		"NUL":             {`{"agent":"demo","repo":"a/b","request":"x\u0000"}`, 400},
		"long request":    {`{"agent":"demo","repo":"a/b","request":"` + long + `"}`, 400},
		"over the task":   {`{"agent":"demo","repo":"a/b","request":"` + strings.Repeat("\u65e5", contract.MaxUntrustedContentChars) + `"}`, 413},
		"huge body":       {`{"agent":"demo","repo":"a/b","request":"` + strings.Repeat(long, 13) + `"}`, 413},
	} {
		f := newFixture(t)
		if rec := do(f.server.Handler(), "POST", "/v1/runs", "Bearer "+testToken, tc.body); rec.Code != tc.code {
			t.Errorf("%s: %d, want %d", name, rec.Code, tc.code)
		}
		if len(f.record.created) != 0 {
			t.Errorf("%s: created a run", name)
		}
	}
}

func TestReadRuns(t *testing.T) {
	f := newFixture(t)
	h := f.server.Handler()
	check := func(path string, want int) {
		t.Helper()
		if rec := do(h, "GET", path, "Bearer "+testToken, ""); rec.Code != want {
			t.Errorf("%s: %d, want %d", path, rec.Code, want)
		}
	}
	check("/v1/runs", 200)
	check("/v1/runs/"+testID, 200)
	check("/v1/runs/00000000-0000-0000-0000-000000000000", 404)
	check("/v1/runs/not-a-uuid", 404)
	f.record.err = errors.New("connection refused to 10.0.0.1")
	check("/v1/runs", 503)
	check("/v1/runs/"+testID, 503)
	if rec := do(h, "POST", "/v1/runs", "Bearer "+testToken, body); rec.Code != 503 || strings.Contains(rec.Body.String(), "10.0.0.1") {
		t.Errorf("database down: %d %s", rec.Code, rec.Body)
	}
}

func TestProbes(t *testing.T) {
	f := newFixture(t)
	h := f.server.Handler()
	if rec := do(h, "GET", "/readyz", "", ""); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"database":"up"}` {
		t.Fatalf("readyz: %d %s", rec.Code, rec.Body)
	}
	f.ready = errors.New("connection refused to 10.0.0.1")
	if rec := do(h, "GET", "/readyz", "", ""); rec.Code != 503 || strings.TrimSpace(rec.Body.String()) != `{"database":"down"}` {
		t.Fatalf("readyz with the database down: %d %s", rec.Code, rec.Body)
	}
	f.ready = runs.ErrStarting
	if rec := do(h, "GET", "/readyz", "", ""); rec.Code != 503 || strings.TrimSpace(rec.Body.String()) != `{"database":"starting"}` {
		t.Fatalf("readyz while starting: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "GET", "/healthz", "", ""); rec.Code != 200 {
		t.Fatalf("healthz must not depend on the database: %d", rec.Code)
	}
}

func TestFullQueue(t *testing.T) {
	f := newFixture(t)
	f.record.err = runs.ErrQueueFull
	if rec := do(f.server.Handler(), "POST", "/v1/runs", "Bearer "+testToken, body); rec.Code != 429 || f.woken != 0 {
		t.Fatal(rec.Code)
	}
}

type slowCollector struct{ entered, release chan struct{} }

func (c slowCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- prometheus.NewDesc("slow", "", nil, nil)
}
func (c slowCollector) Collect(chan<- prometheus.Metric) { c.entered <- struct{}{}; <-c.release }

// Anyone on the tailnet can ask for the metrics: they must not take the database's connections.
func TestMetricsHaveALimit(t *testing.T) {
	c := slowCollector{make(chan struct{}), make(chan struct{})}
	h := New(newFixture(t).server.api, nil, nil, c, slog.New(slog.DiscardHandler)).Handler()
	for range 2 {
		go do(h, "GET", "/metrics", "", "")
		<-c.entered
	}
	if rec := do(h, "GET", "/metrics", "", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a third scrape at once: %d", rec.Code)
	}
	close(c.release)
}

// The port that sandboxes reach has nothing of the other one, not even with the API's token.
func TestResultsPortHasOnlyResults(t *testing.T) {
	h := newFixture(t).server.ResultsHandler()
	for _, req := range []struct{ method, path string }{
		{"POST", "/v1/runs"}, {"GET", "/v1/runs"}, {"GET", "/v1/runs/" + testID},
		{"GET", "/metrics"}, {"GET", "/readyz"}, {"GET", "/healthz"},
	} {
		if rec := do(h, req.method, req.path, "Bearer "+testToken, body); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s on the results' port: %d", req.method, req.path, rec.Code)
		}
	}
}

func TestMetrics(t *testing.T) {
	h := newFixture(t).server.Handler()
	do(h, "GET", "/v1/runs/"+testID, "", "")
	// By route, never by path: a run id in a label would make a series per run.
	if out := do(h, "GET", "/metrics", "", "").Body.String(); !strings.Contains(out, `http_requests_total{code="401",route="/v1/runs/{id}"} 1`) || strings.Contains(out, testID) {
		t.Fatalf("metrics:\n%s", out)
	}
}
