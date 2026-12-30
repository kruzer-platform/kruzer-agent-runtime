package publish

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github/githubtest"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/patch"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/patch/gittest"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets/secretstest"
)

const (
	repo  = "kruzer-platform/demo"
	runID = "6f1c2a34-5b6d-4e7f-8a90-b1c2d3e4f506"
)

var branch = patch.Branch(runID)

// record has one publication, as the real one would (internal/runs has its own tests).
type record struct {
	x     *runs.Publication // nil when there is nothing to do
	ended string            // status/reason
	logs  []runs.Log        // of the fix round that was asked for
	waits []time.Duration
	fail  error // of Published
}

func (r *record) NextPublication(context.Context) (runs.Publication, bool, error) {
	if r.x == nil {
		return runs.Publication{}, false, nil
	}
	r.x.Attempts++
	return *r.x, true, nil
}

func (r *record) Published(_ context.Context, _ runs.Publication, branch, url, commit string) (bool, error) {
	if r.fail != nil {
		return false, r.fail
	}
	r.x.Delivery, r.x.Since = nil, time.Now()
	r.x.Run.Branch, r.x.Run.PullURL, r.x.Run.HeadCommit = branch, url, commit
	return true, nil
}

func (r *record) Later(ctx context.Context, _ runs.Publication, wait time.Duration, failed bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !failed {
		r.x.Attempts = 0
	}
	r.waits = append(r.waits, wait)
	return nil
}

func (r *record) Fix(_ context.Context, _ runs.Publication, logs []runs.Log) (bool, error) {
	r.logs = logs
	r.x.Run.FixRounds++
	return true, nil
}

func (r *record) EndPublication(_ context.Context, _ runs.Publication, status runs.Status, reason string) (bool, error) {
	r.ended, r.x = string(status)+"/"+reason, nil
	return true, nil
}

type fixture struct {
	*Publisher
	record *record
	hub    *githubtest.Server
	git    *gittest.Server
	base   string
	queued int
	log    bytes.Buffer
	key    string // that the sandbox received
}

func start(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{record: &record{}, git: gittest.New(t), key: "sk-" + rand.Text()}
	f.hub = githubtest.New(t, githubtest.Repo{FullName: repo, Topics: []string{"kruzer-service"}})
	f.git.Allow(f.hub.May)
	f.base = f.git.Create(t, repo, map[string]string{"main.go": "package main\n", ".github/workflows/ci.yml": "on: pull_request\n"})
	f.hub.Sha = func(repo, branch string) string { return f.git.Git(t, repo, "rev-parse", "refs/heads/"+branch) }
	f.Publisher = &Publisher{
		Record: f.record, GitHub: f.hub.App(t), Filter: secretstest.Filter(t), GitURL: f.git.URL, Dir: t.TempDir(),
		Agents:   map[string]agent.Definition{"create": {Name: "create", Publish: true}, "noop": {Name: "noop"}},
		Leading:  func() bool { return true },
		Queued:   func() { f.queued++ },
		Received: func(context.Context, string) ([]string, error) { return []string{f.key}, nil },
		Author:   patch.Person{Name: "kruzer-agents[bot]", Email: "1+kruzer-agents[bot]@users.noreply.github.com"},
		Log:      slog.New(slog.NewJSONHandler(&f.log, nil)),
	}
	t.Cleanup(func() {
		if left, _ := os.ReadDir(f.Dir); len(left) != 0 {
			t.Errorf("it left %d folders", len(left))
		}
		if out := f.log.String(); strings.Contains(out, "ghs_") || strings.Contains(out, f.key) {
			t.Error("a secret is in the log")
		}
	})
	return f
}

// deliver is a run whose execution made a change to a file, on top of base.
func (f *fixture) deliver(t *testing.T, base, file, content string) {
	t.Helper()
	dir := t.TempDir()
	gittest.Git(t, dir, nil, "init", "--quiet")
	gittest.Git(t, dir, nil, "fetch", "--quiet", f.git.Remote(repo), base)
	gittest.Git(t, dir, nil, "checkout", "--quiet", base)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Git(t, dir, nil, "add", "--all", "--force")
	gittest.Git(t, dir, nil, "commit", "--quiet", "-m", "a change")
	series := gittest.Git(t, dir, nil, "format-patch", "--stdout", "--binary", base) + "\n"
	if f.record.x == nil {
		f.record.x = &runs.Publication{Run: runs.Run{ID: runID, Agent: "create", Repo: repo, Request: "Add a greeting"}}
	}
	x := f.record.x
	x.Execution++
	x.Base, x.At = base, time.Unix(1_800_000_000, 0)
	x.Delivery = &runs.Delivery{Patch: []byte(series), Summary: "Add a greeting [skip ci]\nIt says hello to @somebody."}
}

func (f *fixture) step(t *testing.T) {
	t.Helper()
	if _, err := f.next(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) branches(t *testing.T) string {
	t.Helper()
	return f.git.Git(t, repo, "for-each-ref", "--format=%(refname:short)", "refs/heads")
}

func (f *fixture) ci(id int64, conclusion, log string) {
	f.hub.Do(func() {
		f.hub.Runs = append(f.hub.Runs, githubtest.Run{ID: id, WorkflowID: 1, SHA: f.record.x.Run.HeadCommit, Branch: branch,
			Status: "completed", Conclusion: conclusion, Log: log})
	})
}

func TestFromAPatchToAGreenPullRequest(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.step(t)
	first := f.record.x.Run
	if first.PullURL != "https://github.com/"+repo+"/pull/1" || first.Branch != branch || f.branches(t) != branch+"\nmain" {
		t.Fatalf("%+v, branches %q", first, f.branches(t))
	}
	if got := f.git.Git(t, repo, "log", "-1", "--format=%P|%an|%B", branch); got != f.base+"|kruzer-agents[bot]|Add a greeting (skip ci)\n\nRun: "+runID {
		t.Errorf("the commit: %q", got)
	}
	pull := f.hub.Pulls[0]
	if pull.Title != "Add a greeting (skip ci)" || pull.Base != "main" || !strings.Contains(pull.Body, runID) || !strings.Contains(pull.Body, "```text\nAdd a greeting\n```") {
		t.Errorf("%+v", pull)
	}

	// Nothing has started, then it fails, twice: two fix rounds, each one on top of the last commit.
	f.step(t)
	if f.record.ended != "" || len(f.record.waits) != 1 {
		t.Fatalf("it did not wait: %q", f.record.ended)
	}
	for round := range 2 {
		f.ci(int64(round+1), "failure", "--- FAIL: TestHello\n##[error]exit code 2\n")
		f.step(t)
		if f.queued != round+1 || len(f.record.logs) != 1 || !strings.Contains(f.record.logs[0].Text, "TestHello") {
			t.Fatalf("round %d: queued %d, logs %+v", round, f.queued, f.record.logs)
		}
		before := f.record.x.Run.HeadCommit
		f.deliver(t, before, "hello.go", strings.Repeat("// again\n", round+1)+"package main\n")
		f.step(t)
		if head := f.record.x.Run.HeadCommit; head == before || f.git.Git(t, repo, "rev-parse", branch+"^") != before || f.hub.Sha(repo, branch) != head {
			t.Fatalf("round %d is not on top of the last one", round)
		}
	}
	if len(f.hub.Pulls) != 1 {
		t.Errorf("%d pull requests", len(f.hub.Pulls))
	}
	f.ci(9, "success", "")
	f.step(t)
	if f.record.ended != "completed/" {
		t.Errorf("ended %q", f.record.ended)
	}
	ended := 0
	for _, call := range f.hub.Calls {
		if call == "DELETE /installation/token" {
			ended++
		}
		if strings.Contains(call, "merge") || strings.Contains(call, "labels") || strings.Contains(call, "reviews") || strings.HasPrefix(call, "PUT") || strings.HasPrefix(call, "PATCH") {
			t.Error(call)
		}
	}
	if ended != len(f.hub.Minted) {
		t.Errorf("%d of %d tokens were revoked", ended, len(f.hub.Minted))
	}
}

func TestHowTheCIEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*fixture)
		want   string
	}{
		"red after two rounds": {func(f *fixture) { f.record.x.Run.FixRounds = 2; f.ci(1, "failure", "x") }, "completed/ci_red"},
		"red without a log":    {func(f *fixture) { f.ci(1, "failure", "") }, "completed/ci_red"},
		"cancelled":            {func(f *fixture) { f.ci(1, "cancelled", "") }, "completed/ci_stopped"},
		"nothing started":      {func(f *fixture) { f.record.x.Since = time.Now().Add(-time.Hour / 2) }, "completed/ci_none"},
		"too slow":             {func(f *fixture) { f.record.x.Expired = true }, "completed/ci_timeout"},
		"green, seen late":     {func(f *fixture) { f.record.x.Expired = true; f.ci(1, "success", "") }, "completed/"},
		"no answer, too late": {func(f *fixture) {
			f.record.x.Expired = true
			f.hub.Do(func() {
				f.hub.Answer = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusBadGateway); return true }
			})
		}, "completed/ci_timeout"},
		"it ends the process":          {func(f *fixture) { f.record.x.Unfinished = 3 }, "completed/publish_crashed"},
		"it does not publish any more": {func(f *fixture) { f.Agents = nil; f.ci(1, "failure", "x") }, "completed/ci_red"},
		"red, and closed":              {func(f *fixture) { f.ci(1, "failure", "x"); f.hub.Pulls[0].State = "closed" }, "completed/pr_closed"},
		"a platform component": {func(f *fixture) {
			f.hub.Repos["demo"].Topics = append(f.hub.Repos["demo"].Topics, "kruzer-platform-component")
		}, "failed/repo_not_allowed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := start(t)
			f.deliver(t, f.base, "hello.go", "package main\n")
			f.step(t)
			tc.change(f)
			f.step(t)
			if f.record.ended != tc.want || f.queued != 0 {
				t.Errorf("%q, queued %d; want %q", f.record.ended, f.queued, tc.want)
			}
		})
	}
}

// Each of these ends without a branch, without a pull request, and without a token that writes.
func TestWhatIsNotPublished(t *testing.T) {
	t.Parallel()
	planted := "ghs_" + (rand.Text() + rand.Text())[:36]
	resultToken := rand.Text()
	hash := sha256.Sum256([]byte(resultToken))
	for name, tc := range map[string]struct {
		file, content string
		change        func(*fixture)
		want          string
	}{
		"a workflow":         {".github/workflows/ci.yml", "on: push\n", nil, "failed/patch_forbidden"},
		"a key":              {"x.txt", planted, nil, "failed/patch_secret"},
		"a key in the texts": {"x.txt", "x", func(f *fixture) { f.record.x.Delivery.Summary = "Done\n" + planted }, "failed/patch_secret"},
		"a key in a request": {"x.txt", "x", func(f *fixture) { f.record.x.Run.Request = planted }, "failed/patch_secret"},
		"its result token":   {"x.txt", resultToken, func(f *fixture) { f.record.x.TokenHashes = [][]byte{hash[:]} }, "failed/patch_secret"},
		"another commit's": {"x.txt", "x", func(f *fixture) {
			f.record.x.Delivery.Patch = bytes.Replace(f.record.x.Delivery.Patch, []byte("new file mode 100644"), []byte("old mode 100644"), 1)
		}, "failed/patch_does_not_apply"},
		"noop's":              {"x.txt", "x", func(f *fixture) { f.record.x.Run.Agent = "noop" }, "failed/not_a_publisher"},
		"it ends the process": {"x.txt", "x", func(f *fixture) { f.record.x.Unfinished = 3 }, "failed/publish_crashed"},
		"a key with a hidden character": {"x.txt", "x", func(f *fixture) {
			f.record.x.Delivery.Summary = "Done\n" + strings.Repeat("x\n", 5000) + planted[:20] + "\u200b" + planted[20:]
		}, "failed/patch_secret"},
		"a key that the text's changes split": {"x.txt", "x", func(f *fixture) {
			f.key = "hello#1" + rand.Text()
			f.record.x.Delivery.Summary = "Done\n" + f.key[:7] + "\u200b" + f.key[7:]
		}, "failed/patch_secret"},
		"after a day":        {"x.txt", "x", func(f *fixture) { f.record.x.Expired, f.record.x.Attempts = true, 1 }, "failed/publish_expired"},
		"a component's":      {"x.txt", "x", func(f *fixture) { f.hub.Repos["demo"].Topics = nil }, "failed/repo_not_allowed"},
		"without the filter": {"x.txt", "x", func(f *fixture) { f.Filter = broken(t) }, "failed/filter_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := start(t)
			f.deliver(t, f.base, tc.file, tc.content)
			if tc.change != nil {
				tc.change(f)
			}
			f.step(t)
			if f.record.ended != tc.want {
				t.Errorf("ended %q, want %q\n%s", f.record.ended, tc.want, f.log.String())
			}
			if f.branches(t) != "main" || len(f.hub.Pulls) != 0 || len(f.hub.Minted) != 0 {
				t.Errorf("branches %q, %d pull requests, tokens %v", f.branches(t), len(f.hub.Pulls), f.hub.Minted)
			}
			if strings.Contains(f.log.String(), planted) || strings.Contains(f.log.String(), resultToken) {
				t.Error("the log has it")
			}
		})
	}
}

// broken is a filter whose gitleaks stopped working after the start.
func broken(t *testing.T) *secrets.Filter {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "gitleaks")
	if err := os.Symlink(secretstest.Bin(t), bin); err != nil {
		t.Fatal(err)
	}
	f, err := secrets.New(t.Context(), bin, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	return f
}

// What is not the patch's fault is tried again, and doing a step twice changes nothing.
func TestTriesAgain(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.hub.Do(func() {
		f.hub.Answer = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusBadGateway); return true }
	})
	for range 9 {
		f.step(t)
	}
	if w := f.record.waits; f.record.ended != "" || len(w) != 9 || w[0] != 10*time.Second || w[1] != 20*time.Second || w[8] != 10*time.Minute {
		t.Fatalf("ended %q, waits %v", f.record.ended, w)
	}
	// Published on GitHub, but the record did not hear of it.
	f.hub.Do(func() { f.hub.Answer = nil })
	f.record.fail = errors.New("the database is away")
	f.step(t)
	commit := f.hub.Sha(repo, branch)
	f.record.fail = nil
	f.step(t)
	if f.record.x.Run.HeadCommit != commit || len(f.hub.Pulls) != 1 {
		t.Errorf("the second time: %q, not %q; %d pull requests", f.record.x.Run.HeadCommit, commit, len(f.hub.Pulls))
	}
	if f.hub.May("", repo, true) {
		t.Fatal("the fake lets anybody write")
	}
}

// A bug that a patch finds is one more failure.
func TestAPanicDoesNotEndTheProcess(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.Received = func(context.Context, string) ([]string, error) { panic(f.key) }
	f.step(t)
	if f.record.ended != "" || len(f.record.waits) != 1 {
		t.Errorf("ended %q, waits %v", f.record.ended, f.record.waits)
	}
	// Nor does one of the CI's keep a run for ever.
	f = start(t)
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.step(t)
	f.GitHub, f.record.x.Expired = nil, true
	f.step(t)
	if f.record.ended != "completed/ci_timeout" {
		t.Errorf("ended %q, waits %v", f.record.ended, f.record.waits)
	}
}

// The runtime was away for longer than a patch may wait.
func TestALatePatchIsTriedOnce(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.record.x.Expired = true
	f.step(t)
	if f.record.ended != "" || len(f.hub.Pulls) != 1 {
		t.Errorf("ended %q, %d pull requests", f.record.ended, len(f.hub.Pulls))
	}
}

func TestNothingIsOverwritten(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.git.Git(t, repo, "update-ref", "refs/heads/"+branch, f.base)
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.step(t)
	if f.record.ended != "failed/branch_moved" || f.hub.Sha(repo, branch) != f.base {
		t.Errorf("ended %q", f.record.ended)
	}
	// A rule of the server is another thing.
	f = start(t)
	f.git.Git(t, repo, "config", "receive.hideRefs", "refs/heads/agent")
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.step(t)
	if f.record.ended != "failed/push_refused" || len(f.hub.Pulls) != 0 {
		t.Errorf("ended %q", f.record.ended)
	}
	// In a fix round, a pull request that a person closed stays as it is.
	f = start(t)
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.step(t)
	head := f.record.x.Run.HeadCommit
	f.hub.Pulls[0].State = "closed"
	f.deliver(t, head, "hello.go", "package other\n")
	f.step(t)
	if f.record.ended != "completed/pr_closed" || f.hub.Sha(repo, branch) != head {
		t.Errorf("ended %q", f.record.ended)
	}
}

func TestWorksOnlyWhileItLeads(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.deliver(t, f.base, "hello.go", "package main\n")
	f.Leading, f.Every = func() bool { return false }, time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	f.Run(ctx, nil)
	if len(f.hub.Calls) != 0 {
		t.Errorf("%v", f.hub.Calls)
	}
	// And a process that ends well only says that it is not a crash: the next one does it again.
	f.Leading = func() bool { return true }
	ctx, cancel = context.WithCancel(t.Context())
	f.hub.Do(func() {
		f.hub.Answer = func(http.ResponseWriter, *http.Request) bool { cancel(); return false }
	})
	f.Run(ctx, nil)
	if f.record.ended != "" || len(f.record.waits) != 1 || f.record.waits[0] != 0 || f.record.x.Delivery == nil {
		t.Errorf("ended %q, waits %v", f.record.ended, f.record.waits)
	}
}
