// Command server is the agent runtime: it takes the runs, keeps their record in Postgres and
// starts one Job for each execution. It listens on two ports: $PORT (default 8080) for the
// API, the probes and the metrics, and $RESULTS_PORT (default 8081) for what the sandboxes send.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/agents"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/httpapi"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/launcher"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

const (
	name = "kruzer-agent-runtime"
	// maxRunning executions at once: a third sandbox does not fit in the cluster (phase 2 plan, §9).
	maxRunning = 2
)

// version is set at build time (-ldflags "-X main.version=<commit>").
var version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", name, "version", version)
	if err := run(log); err != nil {
		log.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	defs, err := agent.Load(agents.Files, agent.KeyInDir(env("AGENT_KEYS_DIR", "/run/agent-keys")))
	if err != nil {
		return err
	}
	names := slices.Sorted(maps.Keys(defs))
	log.Info("agents loaded", "agents", names)

	store, err := runs.Open(ctx, os.Getenv("DATABASE_URL")) // empty: the PG* variables
	if err != nil {
		return fmt.Errorf("configuring the database: %w", err)
	}
	// Never closed: the process ends right after, and closing a dead connection takes seconds.
	log.Warn("the launcher is a fake one: it starts no sandbox")
	engine := runs.NewEngine(store, launcher.NewFake(store.Pool()), maxRunning, log)

	api, err := httpapi.NewAPI(os.Getenv("API_TOKEN"), store, defs, engine.Wake, log)
	if err != nil {
		return fmt.Errorf("API_TOKEN: %w", err)
	}
	results := httpapi.NewResults(store, &httpapi.Transcripts{}, engine.Wake, log)
	server := httpapi.New(api, results, engine.Ready, runs.NewMetrics(store, names), log)

	main := newServer(env("PORT", "8080"), server.Handler())
	inbox := newServer(env("RESULTS_PORT", "8081"), server.ResultsHandler())
	inbox.MaxHeaderBytes = 4 << 10 // sandboxes reach this one: nothing they do not need
	inbox.IdleTimeout = 10 * time.Second
	servers := []*http.Server{main, inbox}
	errs := make(chan error, len(servers))
	for _, srv := range servers {
		l, err := new(net.ListenConfig).Listen(ctx, "tcp", srv.Addr)
		if err != nil {
			return err
		}
		if srv == inbox {
			l = server.LimitConnections(l)
		}
		go func() {
			log.Info("listening", "addr", srv.Addr)
			errs <- srv.Serve(l)
		}()
	}
	engineDone := make(chan struct{})
	go func() {
		defer close(engineDone)
		engine.Run(ctx)
	}()

	select {
	case err = <-errs:
	case <-ctx.Done():
	}
	stop() // the engine too, when it was a server that failed

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if e := srv.Shutdown(shutdownCtx); e != nil && !errors.Is(e, http.ErrServerClosed) {
			err = errors.Join(err, e)
		}
	}
	<-engineDone // a Job being created ends first: at most two steps of the engine
	return err
}

func newServer(port string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       time.Minute,
		WriteTimeout:      time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
}
