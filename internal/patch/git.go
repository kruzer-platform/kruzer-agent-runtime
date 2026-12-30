package patch

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// maxOutput is of one git command: the content of what a patch changes, at most.
const maxOutput = maxContentBytes + 1<<20

// errOutput means that git said more than maxOutput.
var errOutput = errors.New("too much output")

// command is one call to git.
type command struct {
	args  []string
	env   []string
	stdin io.Reader
}

// git runs one command in the workspace's repo. Nothing the repo or the patch brings can make it
// run something else: there is no working tree, no hook, and no configuration but this one. The
// error has the subcommand and how it ended, and never git's own message, which quotes both.
func (w *Workspace) git(ctx context.Context, c command) ([]byte, error) {
	args := append([]string{
		"--git-dir=" + w.gitDir, "--no-replace-objects", "--literal-pathspecs",
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.attributesFile=/dev/null",
		"-c", "core.protectHFS=true", "-c", "core.protectNTFS=true",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "credential.helper=",
		"-c", "protocol.allow=never", "-c", "protocol." + w.scheme + ".allow=always", "-c", "http.followRedirects=false",
		"-c", "http.lowSpeedLimit=1000", "-c", "http.lowSpeedTime=20",
	}, c.args...)
	cmd := exec.CommandContext(ctx, w.bin, args...) // #nosec G204 -- fixed commands; what varies is validated in New, Open and Push
	cmd.Dir = w.dir
	// Only what git needs: the runtime's environment has its credentials.
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + w.dir, "TMPDIR=" + w.dir, "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
	}, c.env...)
	cmd.Stdin = c.stdin
	// The whole group: a fetch has children that would hold the output open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out := capped{max: maxOutput}
	cmd.Stdout = &out
	err := cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && out.over {
		err = errOutput
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", c.args[0], err)
	}
	return out.buf.Bytes(), nil
}

// withToken gives the token to git in its environment: not in its arguments, which any process can
// see, nor in the repo's configuration.
func withToken(remote, token string) []string {
	if token == "" {
		return nil
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + remote + ".extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic " + basic}
}

// exited says whether git itself refused, and not the time or the system.
func exited(err error) bool {
	exit := (*exec.ExitError)(nil)
	return errors.As(err, &exit) && exit.Exited() && !errors.Is(err, context.DeadlineExceeded)
}

func schemeOf(remote string) (string, error) {
	u, err := url.Parse(remote)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || strings.HasSuffix(u.Path, "/") {
		return "", errors.New("the repo's URL is not a plain https one")
	}
	return u.Scheme, nil
}

// capped keeps the first max bytes, and says if there were more.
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
