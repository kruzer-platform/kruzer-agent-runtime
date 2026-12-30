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
	"strconv"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/kruzer-platform/kruzer-agent-runtime/agents"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/httpapi"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/launcher"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

const (
	name = "kruzer-agent-runtime"
	// maxRunning executions at once: a third sandbox does not fit in the cluster (phase 2 plan, §9).
	maxRunning = 2
	// sandboxImage is built by the same CI, with the same tag as this one.
	sandboxImage = "ghcr.io/kruzer-platform/kruzer-agent-runtime-sandbox"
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
	jobs, err := newLauncher(defs, log)
	if err != nil {
		return fmt.Errorf("configuring the launcher: %w", err)
	}
	engine := runs.NewEngine(store, jobs, maxRunning, log)
	if err := jobs.Watch(ctx, engine.Wake); err != nil {
		return fmt.Errorf("watching the sandboxes: %w", err)
	}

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
	<-engineDone // a Job being created ends first: at most three steps of the engine
	return err
}

// newLauncher needs a cluster: the one it runs in, or the one of LAUNCHER_KUBECONFIG. Never the
// machine's own kubeconfig: a runtime started by hand would launch on whatever it points to.
func newLauncher(defs map[string]agent.Definition, log *slog.Logger) (*launcher.Kubernetes, error) {
	image := os.Getenv("SANDBOX_IMAGE")
	if image == "" {
		if version == "dev" {
			return nil, errors.New("a build without a version needs SANDBOX_IMAGE")
		}
		image = sandboxImage + ":" + version // CI publishes both with the same tag
	}
	app, err := newGitHub()
	if err != nil {
		return nil, fmt.Errorf("the GitHub App: %w", err)
	}
	klog.SetSlogLogger(log) // client-go's own messages
	var cfg *rest.Config
	if path := os.Getenv("LAUNCHER_KUBECONFIG"); path != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", path)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, err
	}
	cfg.UserAgent = name + "/" + version
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return launcher.New(client, launcher.Config{
		Namespace:  env("SANDBOX_NAMESPACE", "agent-runs"),
		Image:      image,
		Agents:     defs,
		LLMURL:     env("SANDBOX_LLM_URL", "http://litellm.litellm.svc.cluster.local:4000"),
		MCPURL:     env("SANDBOX_MCP_URL", "http://backstage.backstage.svc.cluster.local:7007/api/mcp-actions/v1/agents"),
		ResultsURL: env("SANDBOX_RESULTS_URL", "http://kruzer-agent-runtime.kruzer-agent-runtime.svc.cluster.local:8081"),
		GitURL:     env("GIT_URL", "https://github.com"),
		GitHub:     app,
	}, log), nil
}

// newGitHub returns the App kruzer-agents. Its key is a file, mounted from a Secret of this
// namespace: only the runtime has it (kruzer-platform ADR 0019).
func newGitHub() (*github.App, error) {
	key, err := os.ReadFile(env("GITHUB_APP_KEY_FILE", "/run/github-app/private-key"))
	if err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(os.Getenv("GITHUB_APP_ID"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("GITHUB_APP_ID: %w", err)
	}
	installation, err := strconv.ParseInt(os.Getenv("GITHUB_INSTALLATION_ID"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("GITHUB_INSTALLATION_ID: %w", err)
	}
	return github.New(github.Config{
		ID: id, Installation: installation, Org: "kruzer-platform",
		APIURL: env("GITHUB_API_URL", "https://api.github.com"),
	}, key)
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
