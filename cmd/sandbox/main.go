// Command sandbox is the entrypoint of the sandbox image: it runs one execution of an agent,
// as docs/sandbox-contract.md says, and exits.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/sandbox"
)

// version is set at build time (-ldflags "-X main.version=<commit>").
var version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "sandbox", "version", version)
	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := sandbox.Run(stop, sandbox.DefaultConfig(log))
	cancel()
	os.Exit(code)
}
