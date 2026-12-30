package patch

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/child"
)

// maxOutput is of one git command: the content of what a patch changes, at most.
const maxOutput = maxContentBytes + 1<<20

// limits of one git command. A file of maxRepoFileBytes needs less than half of this memory.
var limits = child.Limits{Memory: 192, Seconds: 30}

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
	cmd := child.Command(ctx, limits, w.bin, args...) // what varies in them is validated in Open and Push
	cmd.Dir = w.dir
	// Only what git needs: the runtime's environment has its credentials.
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + w.dir, "TMPDIR=" + w.dir, "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
	}, c.env...)
	cmd.Stdin = c.stdin
	out, err := child.Output(ctx, cmd, maxOutput)
	if err != nil {
		return out, fmt.Errorf("git %s: %w", c.args[0], err)
	}
	return out, nil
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

func schemeOf(remote string) (string, error) {
	u, err := url.Parse(remote)
	// Without https only on this machine, for the tests: a token goes with it.
	if err != nil || u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1") || u.Host == "" || u.User != nil || u.RawQuery != "" || strings.HasSuffix(u.Path, "/") {
		return "", errors.New("the repo's URL is not a plain https one")
	}
	return u.Scheme, nil
}
