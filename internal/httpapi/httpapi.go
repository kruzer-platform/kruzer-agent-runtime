// Package httpapi is the runtime's HTTP side, on two ports (phase 2 plan, D22): Handler has the
// API that starts runs, the probes and the metrics; ResultsHandler is the only one a sandbox
// reaches.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// readyTimeout is below the readiness probe's own (deploy/base/deployment.yaml).
const readyTimeout = 2 * time.Second

// Server holds the service's HTTP state.
type Server struct {
	api *API
	// ready returns what keeps the database from being usable, or nil.
	ready    func(context.Context) error
	log      *slog.Logger
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// New returns a Server. runMetrics can be nil.
func New(api *API, ready func(context.Context) error, runMetrics prometheus.Collector, log *slog.Logger) *Server {
	s := &Server{api: api, ready: ready, log: log, registry: prometheus.NewRegistry()}
	s.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "HTTP requests, by route and status code.",
	}, []string{"route", "code"})
	s.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request duration, by route.",
		Buckets: prometheus.DefBuckets,
	}, []string{"route"})
	s.registry.MustRegister(
		s.requests, s.duration,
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
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.registry, promhttp.HandlerOpts{}))
	return mux
}

// ResultsHandler returns the routes of the results' port. T10c adds the two POSTs of the
// contract; until then every path is 404. Never add anything else here: this port is open to
// code that an agent wrote.
func (s *Server) ResultsHandler() http.Handler {
	return s.instrument("results", http.NotFoundHandler())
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

// Unwrap lets http.ResponseController and http.MaxBytesReader reach the real writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) instrument(route string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.requests.WithLabelValues(route, strconv.Itoa(rec.code)).Inc()
		s.duration.WithLabelValues(route).Observe(time.Since(start).Seconds())
	})
}
