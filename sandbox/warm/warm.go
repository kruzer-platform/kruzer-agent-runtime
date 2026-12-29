// Command warm does nothing: it has the imports of a service created from the Kruzer "Go
// service" template, so that building, linting and testing it while the sandbox image is
// built leaves in the caches what an agent's first `make verify` needs.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type input struct {
	Name string `json:"name,omitempty" jsonschema:"a name"`
}

type output struct {
	Message string `json:"message"`
}

func handler() http.Handler {
	registry := prometheus.NewRegistry()
	requests := prometheus.NewCounter(prometheus.CounterOpts{Name: "requests_total", Help: "Requests."})
	registry.MustRegister(requests, collectors.NewGoCollector())
	server := mcp.NewServer(&mcp.Implementation{Name: "warm", Version: strconv.Itoa(1)}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "hello", Description: "Says hello."},
		func(_ context.Context, _ *mcp.CallToolRequest, in input) (*mcp.CallToolResult, output, error) {
			return nil, output{Message: in.Name}, nil
		})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hello", func(w http.ResponseWriter, _ *http.Request) {
		requests.Inc()
		_ = json.NewEncoder(w).Encode(output{Message: "hello"})
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	return mux
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	var ready atomic.Bool
	srv := &http.Server{Addr: ":8080", Handler: handler(), ReadHeaderTimeout: time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	ready.Store(true)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("stopped", "error", err, "ready", ready.Load())
	}
}
