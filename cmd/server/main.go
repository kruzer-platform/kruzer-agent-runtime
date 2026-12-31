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
	"path/filepath"
	"slices"
	"strconv"
	"sync"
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
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/patch"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/publish"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets"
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
	app, err := newGitHub()
	if err != nil {
		return fmt.Errorf("the GitHub App: %w", err)
	}
	jobs, err := newLauncher(defs, app, log)
	if err != nil {
		return fmt.Errorf("configuring the launcher: %w", err)
	}
	engine := runs.NewEngine(store, jobs, maxRunning, log)
	publisher, err := newPublisher(ctx, defs, store, jobs, app, log)
	if err != nil {
		return fmt.Errorf("configuring the publisher: %w", err)
	}
	publisher.Leading, publisher.Queued = engine.Started, engine.Wake
	if err := jobs.Watch(ctx, engine.Wake); err != nil {
		return fmt.Errorf("watching the sandboxes: %w", err)
	}

	api, err := httpapi.NewAPI(os.Getenv("API_TOKEN"), store, defs, engine.Wake, log)
	if err != nil {
		return fmt.Errorf("API_TOKEN: %w", err)
	}
	delivered := make(chan struct{}, 1)
	results := httpapi.NewResults(store, defs, &httpapi.Transcripts{}, func() {
		engine.Wake()
		select {
		case delivered <- struct{}{}:
		default: // it is already going to look
		}
	}, log)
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
	var working sync.WaitGroup
	working.Go(func() { engine.Run(ctx) })
	working.Go(func() { publisher.Run(ctx, delivered) })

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
	working.Wait() // a Job being created ends first: at most three steps. A publication is left, to do it again
	return err
}

// newLauncher needs a cluster: the one it runs in, or the one of LAUNCHER_KUBECONFIG. Never the
// machine's own kubeconfig: a runtime started by hand would launch on whatever it points to.
func newLauncher(defs map[string]agent.Definition, app *github.App, log *slog.Logger) (*launcher.Kubernetes, error) {
	image := os.Getenv("SANDBOX_IMAGE")
	if image == "" {
		if version == "dev" {
			return nil, errors.New("a build without a version needs SANDBOX_IMAGE")
		}
		image = sandboxImage + ":" + version // CI publishes both with the same tag
	}
	klog.SetSlogLogger(log) // client-go's own messages
	var cfg *rest.Config
	var err error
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
		GitURL:     gitURL(),
		GitHub:     app,
	}, log), nil
}

func gitURL() string { return env("GIT_URL", "https://github.com") }

// newPublisher needs git and gitleaks, which are in the image, and a folder of its own to write.
func newPublisher(ctx context.Context, defs map[string]agent.Definition, store *runs.Store, jobs *launcher.Kubernetes, app *github.App, log *slog.Logger) (*publish.Publisher, error) {
	// Always the same one, empty: a process that was killed leaves its repos in the pod's volume.
	dir := filepath.Join(os.TempDir(), "kruzer-agent-runtime")
	if err := errors.Join(os.RemoveAll(dir), os.Mkdir(dir, 0o700)); err != nil {
		return nil, err
	}
	filter, err := secrets.New(ctx, env("GITLEAKS", "gitleaks"), dir)
	if err != nil {
		return nil, err
	}
	return &publish.Publisher{
		Record: store, Agents: defs, GitHub: app, Filter: filter, Received: jobs.Received,
		GitURL: gitURL(), Dir: dir, Log: log, Every: 5 * time.Second,
		// GitHub shows the App's commits as its own by this address: the number is its bot's user id.
		Author: patch.Person{Name: "kruzer-agents[bot]", Email: "367149633+kruzer-agents[bot]@users.noreply.github.com"},
	}, nil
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
