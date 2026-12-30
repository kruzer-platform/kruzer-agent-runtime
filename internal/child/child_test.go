package child_test

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/child"
)

func run(ctx context.Context, l child.Limits, bin string, args ...string) (string, error) {
	out, err := child.Output(ctx, child.Command(ctx, l, bin, args...), 100)
	return string(out), err
}

func TestOutput(t *testing.T) {
	t.Parallel()
	l := child.Limits{Memory: 100, Seconds: 10}
	if out, err := run(t.Context(), l, "echo", "a b", "$HOME", "; exit 3"); out != "a b $HOME ; exit 3\n" || err != nil {
		t.Errorf("%q %v", out, err)
	}
	if _, err := run(t.Context(), l, "echo", strings.Repeat("x", 200)); !errors.Is(err, child.ErrOutput) {
		t.Error(err)
	}
	_, err := run(t.Context(), l, "sh", "-c", "exit 3")
	if code, ok := child.Failed(err); code != 3 || !ok {
		t.Errorf("%d %v", code, err)
	}
	if _, ok := child.Failed(exec.ErrNotFound); ok {
		t.Error("a program that is not there did not fail by itself")
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	busy := "while :; do :; done"
	_, err := run(t.Context(), child.Limits{Memory: 100, Seconds: 1}, "sh", "-c", busy)
	if code, ok := child.Failed(err); !ok || code == 0 {
		t.Errorf("the CPU has no limit: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := run(ctx, child.Limits{Memory: 100, Seconds: 10}, "sh", "-c", "sleep 20 & wait"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 4*time.Second {
		t.Errorf("after %s: %v", time.Since(start), err)
	}
	if runtime.GOOS != "linux" {
		t.Skip("only Linux limits the memory; CI runs it")
	}
	// The shell keeps the variable in memory.
	hungry := `x=x; while :; do x="$x$x"; done`
	_, err = run(t.Context(), child.Limits{Memory: 50, Seconds: 10}, "sh", "-c", hungry)
	if code, ok := child.Failed(err); !ok || code == 0 {
		t.Errorf("the memory has no limit: %v", err)
	}
}
