// Package child runs a program over untrusted input with limits that do not depend on what the
// input says: it shares the pod with the queue and the runtime's credentials, and a small patch
// can ask git for gigabytes.
package child

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// Limits of one process. The kernel applies them.
type Limits struct {
	// Memory in MiB. Only on Linux: a Mac has no such limit.
	Memory int
	// Seconds of CPU.
	Seconds int
}

// ErrOutput means that a program wrote more than it may.
var ErrOutput = errors.New("too much output")

// Data and not address space (-v): a Go program reserves much more of it than it uses.
const script = `if [ "$1" != 0 ]; then ulimit -d "$1" || exit 125; fi; ulimit -t "$2" || exit 125; shift 2; exec "$@"`

// Command returns a command with those limits. When ctx is done, its children end too.
func Command(ctx context.Context, l Limits, bin string, args ...string) *exec.Cmd {
	memory := 0
	if runtime.GOOS == "linux" {
		memory = l.Memory << 10
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", script, "sh", strconv.Itoa(memory), strconv.Itoa(l.Seconds), bin}, args...)...) // #nosec G204 -- bin and args are arguments, not text of the script
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// Output runs cmd and returns the first bytes it writes. If it writes more than limit, or does not
// end well, there is an error, which never has what it wrote. If ctx is done, it is ctx's.
func Output(ctx context.Context, cmd *exec.Cmd, limit int) ([]byte, error) {
	out := capped{max: limit}
	cmd.Stdout = &out
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil && out.over {
		err = ErrOutput
	}
	return out.buf.Bytes(), err
}

// Failed says whether the program itself ended badly, by its own exit or by a limit, and with
// which code: -1 for a limit.
func Failed(err error) (code int, ok bool) {
	exit := (*exec.ExitError)(nil)
	if !errors.As(err, &exit) {
		return 0, false
	}
	return exit.ExitCode(), true
}

// capped keeps the first max bytes. The buffer is not embedded: io.Copy would use its ReadFrom,
// which knows no limit.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := min(len(p), c.max-c.buf.Len())
	c.buf.Write(p[:n])
	c.over = c.over || n < len(p)
	return len(p), nil
}
