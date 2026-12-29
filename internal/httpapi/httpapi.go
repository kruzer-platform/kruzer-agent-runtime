// Package httpapi is the runtime's HTTP side, on two ports (phase 2 plan, D22): Handler has the
// API that starts runs, the probes and the metrics; ResultsHandler is the only one a sandbox
// reaches.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// readyTimeout is below the readiness probe's own (deploy/base/deployment.yaml).
const readyTimeout = 2 * time.Second

// Server holds the service's HTTP state.
type Server struct {
	api     *API
	results *Results
	// ready returns what keeps the database from being usable, or nil.
	ready    func(context.Context) error
	log      *slog.Logger
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	refused  prometheus.Counter
}

// New returns a Server. runMetrics can be nil.
func New(api *API, results *Results, ready func(context.Context) error, runMetrics prometheus.Collector, log *slog.Logger) *Server {
	s := &Server{api: api, results: results, ready: ready, log: log, registry: prometheus.NewRegistry()}
	s.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "HTTP requests, by route and status code.",
	}, []string{"route", "code"})
	s.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request duration, by route.",
		Buckets: prometheus.DefBuckets,
	}, []string{"route"})
	s.refused = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "kruzer_results_connections_refused_total",
		Help: "Connections to the results' port closed because of its limits.",
	})
	s.registry.MustRegister(
		s.requests, s.duration, s.refused,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	if runMetrics != nil {
		s.registry.MustRegister(runMetrics)
	}
	return s
}

// Handler returns the routes of the main port. The whole /v1/ asks for the token, unknown
// paths included.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", s.instrument("/v1/", s.api.authenticated(http.NotFoundHandler())))
	mux.Handle("POST /v1/runs", s.instrument("/v1/runs", s.api.authenticated(http.HandlerFunc(s.api.create))))
	mux.Handle("GET /v1/runs", s.instrument("/v1/runs", s.api.authenticated(http.HandlerFunc(s.api.list))))
	mux.Handle("GET /v1/runs/{id}", s.instrument("/v1/runs/{id}", s.api.authenticated(http.HandlerFunc(s.api.get))))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", s.readyz)
	// No token, and each scrape reads the database: more than Prometheus needs gets a 503.
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.registry, promhttp.HandlerOpts{MaxRequestsInFlight: 2}))
	return mux
}

// ResultsHandler returns the routes of the results' port: the two POSTs of the contract. Never
// add anything else here: this port is open to code that an agent wrote.
func (s *Server) ResultsHandler() http.Handler {
	r := s.results
	mux := http.NewServeMux()
	notFound := s.instrument("results", http.NotFoundHandler())
	mux.Handle("/", notFound)
	mux.Handle("POST /v1/executions/{run}/{number}/result", s.instrument("result",
		r.receive(contract.ResultContentType, contract.MaxResultBytes, false, r.result)))
	mux.Handle("POST /v1/executions/{run}/{number}/transcript", s.instrument("transcript",
		r.receive(contract.TranscriptContentType, contract.MaxTranscriptBytes, true, r.transcript)))
	return slowRefusals(r.delay, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if path.Clean(req.URL.Path) != req.URL.Path { // the mux would redirect, repeating the path
			notFound.ServeHTTP(w, req)
			return
		}
		mux.ServeHTTP(w, req)
	}))
}

// LimitConnections puts the limits of the results' port on its listener.
func (s *Server) LimitConnections(l net.Listener) net.Listener {
	return &limitListener{Listener: l, total: maxConns, perSource: maxConnsPerSource, refused: s.refused.Inc, open: map[string]int{}}
}

// readyz says which part is not ready. The reason goes to the log only: a database error has
// addresses and names in it.
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()
	code, database := http.StatusOK, "up"
	if err := s.ready(ctx); err != nil {
		s.log.Warn("not ready", "error", err)
		code, database = http.StatusServiceUnavailable, "down"
		if errors.Is(err, runs.ErrStarting) {
			database = "starting"
		}
	}
	writeJSON(w, code, map[string]string{"database": database})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) instrument(route string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.requests.WithLabelValues(route, strconv.Itoa(rec.code)).Inc()
		s.duration.WithLabelValues(route).Observe(time.Since(start).Seconds())
	})
}
