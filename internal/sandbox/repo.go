package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

const (
	fetchTries   = 3
	patchTimeout = time.Minute
)

// repo is the clone the agent works in.
type repo struct {
	bin   string // git, found before the agent could put another one in the PATH
	dir   string
	url   string
	token string // reads a private repo; empty for a public one
}

func newRepo(work, gitHub string, in input) (repo, error) {
	bin, err := exec.LookPath("git")
	return repo{bin: bin, dir: filepath.Join(work, "repo"), url: gitHub + "/" + in.task.Repo + ".git", token: in.githubToken}, err
}

// basicAuth is how GitHub takes the token over HTTPS.
func basicAuth(token string) string {
	if token == "" {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
}

// clone leaves the task's commit checked out, with its history.
func (r repo) clone(ctx context.Context, t contract.Task, wait func(context.Context, time.Duration) error) error {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return err
	}
	if _, err := r.git(ctx, "init", "--quiet"); err != nil {
		return err
	}
	if _, err := r.git(ctx, "remote", "add", "origin", r.url); err != nil {
		return err
	}
	// Whole commits by their SHA: a branch could have moved. A stuck connection fails.
	fetch := []string{"-c", "http.lowSpeedLimit=1000", "-c", "http.lowSpeedTime=60",
		"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "origin", t.BaseCommit}
	checkout := []string{"checkout", "--quiet", "-B", "agent", t.BaseCommit}
	if t.Output == contract.OutputReview {
		fetch = append(fetch, t.HeadCommit)
		checkout = []string{"checkout", "--quiet", "--detach", t.HeadCommit}
	}
	for try := 1; ; try++ {
		_, err := r.git(ctx, fetch...)
		if err == nil {
			break
		}
		if try == fetchTries || wait(ctx, time.Duration(try)*firstWait) != nil {
			return err
		}
	}
	_, err := r.git(ctx, checkout...)
	return err
}

// Why there is no patch to send, when that is the agent's doing.
var (
	errNoCommits   = errors.New("the agent left no commit that changes something")
	errBadHistory  = errors.New("the agent's commits do not follow from the base commit in a line, so they are not a patch series")
	errPatchTooBig = fmt.Errorf("the patch is over %d bytes", contract.MaxPatchBytes)
)

// patch is what the agent committed on top of base.
func (r repo) patch(ctx context.Context, base string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, patchTimeout)
	defer cancel()
	// format-patch says nothing about these: it leaves merges out, and the series of a
	// rewritten history does not apply on base.
	if _, err := r.git(ctx, "merge-base", "--is-ancestor", base, "HEAD"); err != nil {
		if exitCode(err) == 1 {
			return nil, errBadHistory
		}
		return nil, err
	}
	merges, err := r.git(ctx, "rev-list", "--merges", "--max-count=1", base+"..HEAD")
	if err != nil {
		return nil, err
	}
	if len(merges) > 0 {
		return nil, errBadHistory
	}
	switch _, err := r.git(ctx, "diff", "--quiet", "--no-ext-diff", base, "HEAD"); {
	case err == nil:
		return nil, errNoCommits
	case exitCode(err) != 1:
		return nil, err
	}
	// The options after --binary undo what the clone's configuration, which the agent can
	// write, most easily changes in the output; the runtime checks that the patch applies.
	// "-- ." leaves out empty commits, which git am refuses: only some versions of git do it.
	out, err := r.git(ctx, "format-patch", "--stdout", "--binary",
		"--src-prefix=a/", "--dst-prefix=b/", "--no-attach", "--no-cover-letter", "-U3",
		"--no-signature", "--no-signoff", "--no-notes", "--no-thread",
		base+"..HEAD", "--", ".")
	switch {
	case err != nil:
		return nil, err
	case len(out) > contract.MaxPatchBytes:
		return nil, errPatchTooBig
	}
	return out, nil
}

func exitCode(err error) int {
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

// git runs one command in the clone. The error has git's own message.
func (r repo) git(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, r.bin, append([]string{"-C", r.dir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)...) // #nosec G204 -- fixed commands; the SHAs and the URL are validated by the contract
	// Only what git needs: the adapter's environment has the platform's credentials.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null", "LC_ALL=C"}
	if r.token != "" && verb(args) == "fetch" {
		// In git's environment: not in its arguments, nor in the clone's configuration.
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http."+r.url+".extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basicAuth(r.token))
	}
	// The whole group: a fetch has children that would hold the output open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out := capped{max: contract.MaxPatchBytes + 1}
	stderr := capped{max: 4 << 10}
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("git %s: %w: %s", verb(args), err, strings.TrimSpace(stderr.buf.String()))
	}
	return out.buf.Bytes(), nil
}

// verb is the subcommand, after git's own -c options.
func verb(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] != "-c" {
			return args[i]
		}
		i++
	}
	return ""
}

// capped keeps the first max bytes and drops the rest. The buffer is not embedded: io.Copy
// would use its ReadFrom, which knows no limit.
type capped struct {
	buf bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	c.buf.Write(p[:min(len(p), c.max-c.buf.Len())])
	return len(p), nil
}
