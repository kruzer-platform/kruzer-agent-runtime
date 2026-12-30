package github_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github/githubtest"
)

const (
	public  = "kruzer-platform/demo"
	private = "kruzer-platform/secret-demo"
	branch  = "agent/x"
	sha     = "1234567890123456789012345678901234567890"
)

func start(t *testing.T) (*githubtest.Server, *github.App) {
	t.Helper()
	service := []string{"go", "kruzer-service"}
	s := githubtest.New(t,
		githubtest.Repo{FullName: public, Topics: service},
		githubtest.Repo{FullName: private, Topics: service, Private: true},
		// As the real ones: the runtime's own repo has both topics.
		githubtest.Repo{FullName: "kruzer-platform/kruzer-agent-runtime", Topics: append(slices.Clone(service), "kruzer-platform-component")},
		githubtest.Repo{FullName: "kruzer-platform/kruzer-platform", Topics: []string{"kruzer-platform-component"}},
		githubtest.Repo{FullName: "kruzer-platform/no-topics"},
		githubtest.Repo{FullName: "kruzer-platform/archived", Topics: service, Archived: true},
		githubtest.Repo{FullName: "kruzer-platform/disabled", Topics: service, Disabled: true},
		githubtest.Repo{FullName: "kruzer-platform/not-installed", Topics: service, Hidden: true},
	)
	return s, s.App(t)
}

func TestMint(t *testing.T) {
	t.Parallel()
	for _, repo := range []string{public, private} {
		for step, want := range map[*github.Step]map[string]string{
			&github.StepRead:    {"contents": "read", "metadata": "read"},
			&github.StepPublish: {"contents": "write", "pull_requests": "write", "metadata": "read"},
			&github.StepWatch:   {"actions": "read", "pull_requests": "read", "metadata": "read"},
		} {
			s, app := start(t)
			token, err := app.Mint(t.Context(), repo, *step)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(s.Minted, []map[string]string{want}) {
				t.Errorf("%s: minted %v, want %v", repo, s.Minted, want)
			}
			if token.Repo.Name != repo || token.Repo.DefaultBranch != "main" || token.Repo.Private != (repo == private) {
				t.Errorf("%+v", token.Repo)
			}
			// It is worth something on its repo only.
			if !s.May(token.Value(), repo, false) && want["contents"] != "" || s.May(token.Value(), repo, true) != (want["contents"] == "write") {
				t.Errorf("%s: the token to %v does something else", repo, want)
			}
			if other := map[string]string{public: private, private: public}[repo]; s.May(token.Value(), other, true) {
				t.Error("it writes on another repo")
			}
			if err := app.Revoke(t.Context(), token); err != nil || s.May(token.Value(), repo, false) {
				t.Errorf("revoked, it still works: %v", err)
			}
		}
	}
	_, app := start(t)
	if _, err := app.Mint(t.Context(), public, github.Step{}); err == nil {
		t.Error("a token without a step, which can do everything, was minted")
	}
}

func TestRefusesOtherRepos(t *testing.T) {
	t.Parallel()
	s, app := start(t)
	for _, repo := range []string{
		"kruzer-platform/kruzer-agent-runtime", "kruzer-platform/kruzer-platform", "kruzer-platform/no-topics",
		"kruzer-platform/archived", "kruzer-platform/disabled", "kruzer-platform/not-installed", "kruzer-platform/none",
		"somebody/demo", "demo", "", "kruzer-platform/", "kruzer-platform/..", "kruzer-platform/a/b", "kruzer-platform/demo?x=1",
	} {
		for _, step := range []github.Step{github.StepRead, github.StepPublish, github.StepWatch} {
			if token, err := app.Mint(t.Context(), repo, step); !errors.Is(err, github.ErrNotAllowed) || token.Value() != "" {
				t.Errorf("%s: %v", repo, err)
			}
		}
		if _, token, err := app.Reader(t.Context(), repo); !errors.Is(err, github.ErrNotAllowed) || token != "" {
			t.Errorf("reading %s: %v", repo, err)
		}
	}
	if len(s.Minted) != 0 {
		t.Errorf("tokens were minted: %v", s.Minted)
	}
}

// The topics are read every time, and a repo that takes the name of another is not that one.
func TestTopicsAreNotRemembered(t *testing.T) {
	t.Parallel()
	s, app := start(t)
	if _, err := app.Mint(t.Context(), public, github.StepPublish); err != nil {
		t.Fatal(err)
	}
	s.Do(func() { s.Repos["demo"].Topics = append(s.Repos["demo"].Topics, "kruzer-platform-component") })
	if _, err := app.Mint(t.Context(), public, github.StepPublish); !errors.Is(err, github.ErrNotAllowed) {
		t.Errorf("after it became a platform component: %v", err)
	}
	s.Do(func() {
		s.Repos["demo"].Topics = []string{"kruzer-service"}
		s.Repos["demo"].FullName = "kruzer-platform/renamed"
	})
	if _, err := app.Mint(t.Context(), public, github.StepPublish); err == nil {
		t.Error("a repo with another name was accepted")
	}
	s, app = start(t)
	s.Answer = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"id":100,"full_name":"kruzer-platform/other","private":false,"topics":["kruzer-service"]}`))
		}
		return r.Method == http.MethodGet
	}
	if _, err := app.Look(t.Context(), public); !errors.Is(err, github.ErrNotAllowed) {
		t.Errorf("GitHub spoke of another repo: %v", err)
	}
}

func TestReader(t *testing.T) {
	t.Parallel()
	s, app := start(t)
	repo, token, err := app.Reader(t.Context(), public)
	if err != nil || token != "" || repo.Private || len(s.Minted) != 0 {
		t.Errorf("a public one: %+v, %v, minted %v", repo, err, s.Minted)
	}
	repo, token, err = app.Reader(t.Context(), private)
	if err != nil || !repo.Private || !s.May(token, private, false) || s.May(token, private, true) {
		t.Errorf("a private one: %+v, %v", repo, err)
	}
}

// If GitHub gives more than what was asked for, the token is not used.
func TestRefusesAWiderToken(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]string{
		"more permissions": `{"token":"x","permissions":{"metadata":"read","contents":"write"},"repository_selection":"selected","repositories":[{"id":100}]}`,
		"every repo":       `{"token":"x","permissions":{"metadata":"read"},"repository_selection":"all"}`,
		"two repos":        `{"token":"x","permissions":{"metadata":"read"},"repository_selection":"selected","repositories":[{"id":100},{"id":101}]}`,
		"no token":         `{"permissions":{"metadata":"read"},"repository_selection":"selected","repositories":[{"id":100}]}`,
	} {
		s, app := start(t)
		s.Answer = func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(answer))
			return true
		}
		if _, err := app.Look(t.Context(), public); err == nil || errors.Is(err, github.ErrNotAllowed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUnavailable(t *testing.T) {
	t.Parallel()
	s, app := start(t)
	for name, tc := range map[string]struct {
		code   int
		header string
		later  bool
	}{
		"an error of GitHub": {500, "", true}, "too many requests": {429, "", true},
		"the hourly limit": {403, "X-RateLimit-Remaining", true}, "to wait": {403, "Retry-After", true}, "forbidden": {403, "", false}, "the key is wrong": {401, "", false},
	} {
		s.Do(func() {
			s.Answer = func(w http.ResponseWriter, _ *http.Request) bool {
				if tc.header != "" {
					w.Header().Set(tc.header, "0")
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte("a body that must not be repeated"))
				return true
			}
		})
		_, err := app.Mint(t.Context(), public, github.StepRead)
		if errors.Is(err, github.ErrUnavailable) != tc.later || errors.Is(err, github.ErrNotAllowed) || err == nil || strings.Contains(err.Error(), "repeated") {
			t.Errorf("%s: %v", name, err)
		}
	}
	s.Do(func() {
		s.Answer = func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
			return true
		}
	})
	if _, err := app.Mint(t.Context(), public, github.StepRead); !errors.Is(err, github.ErrUnavailable) {
		t.Errorf("a limit that only its message says: %v", err)
	}
	// The App sees the repo, and lacks the permission: that is not the repo's fault.
	s.Do(func() {
		calls := 0
		s.Answer = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost {
				calls++
			}
			if calls == 2 {
				w.WriteHeader(http.StatusUnprocessableEntity)
			}
			return calls == 2
		}
	})
	if _, err := app.Mint(t.Context(), public, github.StepRead); err == nil || errors.Is(err, github.ErrNotAllowed) || errors.Is(err, github.ErrUnavailable) {
		t.Errorf("without a permission: %v", err)
	}
	s.Do(func() {
		s.Answer = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/repositories/100", http.StatusMovedPermanently)
			}
			return r.Method == http.MethodGet
		}
	})
	if _, err := app.Mint(t.Context(), public, github.StepRead); !errors.Is(err, github.ErrNotAllowed) {
		t.Errorf("a repo with a new name: %v", err)
	}
	s.Close()
	if _, err := app.Mint(t.Context(), public, github.StepRead); !errors.Is(err, github.ErrUnavailable) {
		t.Errorf("without a network: %v", err)
	}
}

func TestNew(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	good := github.Config{ID: 1, Installation: 2, Org: "o", APIURL: "https://api.github.com"}
	encoded := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE" + " KEY", Bytes: pkcs8})
	if _, err := github.New(good, encoded); err != nil {
		t.Error(err)
	}
	for _, bad := range [][]byte{nil, []byte("not a key"), pem.EncodeToMemory(&pem.Block{Type: "X", Bytes: []byte("secret")})} {
		if _, err := github.New(good, bad); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("a bad key: %v", err)
		}
	}
	if _, err := github.New(github.Config{Org: "o", APIURL: "x"}, encoded); err == nil {
		t.Error("an App without an id was accepted")
	}
}

func TestATokenIsNotPrinted(t *testing.T) {
	t.Parallel()
	_, app := start(t)
	token, err := app.Mint(t.Context(), private, github.StepRead)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "token", token)
	slog.New(slog.NewTextHandler(&log, nil)).Info("x", "token", token)
	if out := log.String() + fmt.Sprintf("%v %+v %#v %s %+v", token, token, token, []any{token}, struct{ x github.Token }{token}); strings.Contains(out, token.Value()) {
		t.Error("a token was printed")
	}
}

func TestOpenPull(t *testing.T) {
	t.Parallel()
	for _, repo := range []string{public, private} {
		s, app := start(t)
		token, err := app.Mint(t.Context(), repo, github.StepPublish)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := app.Pull(t.Context(), token, "agent/x"); ok || err != nil {
			t.Errorf("there is one already: %v", err)
		}
		first, err := app.OpenPull(t.Context(), token, "agent/x", "Title", "Body")
		if err != nil || first.Number != 1 || first.URL != "https://github.com/"+repo+"/pull/1" || first.State != "open" {
			t.Fatalf("%+v, %v", first, err)
		}
		want := githubtest.Pull{Number: 1, Repo: repo, Head: "agent/x", Base: "main", Title: "Title", Body: "Body", State: "open"}
		if s.Pulls[0] != want {
			t.Errorf("got %+v", s.Pulls[0])
		}
		// After a restart, and even if a person closed it: never a second one.
		s.Do(func() { s.Pulls[0].State = "closed" })
		if again, err := app.OpenPull(t.Context(), token, "agent/x", "Title", "Body"); err != nil || again.Number != 1 || again.State != "closed" || len(s.Pulls) != 1 {
			t.Errorf("again: %+v, %v", again, err)
		}
		watch, _ := app.Mint(t.Context(), repo, github.StepWatch)
		if _, err := app.OpenPull(t.Context(), watch, "agent/y", "Title", "Body"); err == nil {
			t.Error("a token to watch opened one")
		}
	}
}

func TestCI(t *testing.T) {
	t.Parallel()
	type R = githubtest.Run
	for name, tc := range map[string]struct {
		runs []R
		want github.CI
	}{
		"nothing yet":               {nil, github.CINone},
		"another repo's":            {[]R{{ID: 1, SHA: sha, Status: "completed", Conclusion: "failure"}, {ID: 2, SHA: sha, Fork: true, Status: "completed", Conclusion: "action_required"}}, github.CIRed},
		"another branch's":          {[]R{{ID: 1, SHA: sha, Status: "completed", Conclusion: "failure"}, {ID: 2, SHA: sha, Branch: "other", Status: "completed", Conclusion: "success"}}, github.CIRed},
		"a push's":                  {[]R{{ID: 1, SHA: sha, Event: "push", Status: "completed", Conclusion: "failure"}}, github.CINone},
		"waits for an approval":     {[]R{{ID: 1, SHA: sha, Status: "waiting"}}, github.CIStopped},
		"another commit's":          {[]R{{ID: 1, SHA: "x", Status: "completed", Conclusion: "failure"}}, github.CINone},
		"green":                     {[]R{{ID: 1, SHA: sha, Status: "completed", Conclusion: "success"}}, github.CIGreen},
		"queued":                    {[]R{{ID: 1, SHA: sha, Status: "queued"}}, github.CIRunning},
		"red, and one still runs":   {[]R{{ID: 1, WorkflowID: 1, SHA: sha, Status: "completed", Conclusion: "failure"}, {ID: 2, WorkflowID: 2, SHA: sha, Status: "in_progress"}}, github.CIRunning},
		"one of two is red":         {[]R{{ID: 1, WorkflowID: 1, SHA: sha, Status: "completed", Conclusion: "failure"}, {ID: 2, WorkflowID: 2, SHA: sha, Status: "completed", Conclusion: "success"}}, github.CIRed},
		"red and then green":        {[]R{{ID: 1, WorkflowID: 1, SHA: sha, Status: "completed", Conclusion: "failure"}, {ID: 2, WorkflowID: 1, SHA: sha, Status: "completed", Conclusion: "success"}}, github.CIGreen},
		"green, the newest first":   {[]R{{ID: 2, WorkflowID: 1, SHA: sha, Status: "completed", Conclusion: "success"}, {ID: 1, WorkflowID: 1, SHA: sha, Status: "completed", Conclusion: "failure"}}, github.CIGreen},
		"one still runs, and red":   {[]R{{ID: 1, WorkflowID: 1, SHA: sha, Status: "in_progress"}, {ID: 2, WorkflowID: 2, SHA: sha, Status: "completed", Conclusion: "failure"}}, github.CIRunning},
		"too slow":                  {[]R{{ID: 1, SHA: sha, Status: "completed", Conclusion: "timed_out"}}, github.CIRed},
		"cancelled":                 {[]R{{ID: 1, SHA: sha, Status: "completed", Conclusion: "cancelled"}}, github.CIStopped},
		"waits for a person":        {[]R{{ID: 1, SHA: sha, Status: "completed", Conclusion: "action_required"}}, github.CIStopped},
		"red, another is cancelled": {[]R{{ID: 1, WorkflowID: 1, SHA: sha, Status: "completed", Conclusion: "failure"}, {ID: 2, WorkflowID: 2, SHA: sha, Status: "completed", Conclusion: "cancelled"}}, github.CIRed},
	} {
		for _, repo := range []string{public, private} {
			s, app := start(t)
			s.Runs = tc.runs
			token, err := app.Mint(t.Context(), repo, github.StepWatch)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := app.CI(t.Context(), token, branch, sha); got != tc.want || err != nil {
				t.Errorf("%s: %q %v, want %q", name, got, err, tc.want)
			}
		}
	}
}

func TestFailedLogs(t *testing.T) {
	t.Parallel()
	stamp := "2026-12-29T10:00:00.1234567Z "
	log := "\uFEFF" + stamp + "start\n" + strings.Repeat(stamp+"noise\n", 20_000) +
		stamp + "\x1b[31m--- FAIL: TestGreeting\x1b[0m\n" + stamp + "got \"hello\" \x00\xff\x1b]0;title\x07\n" +
		stamp + "##[error]Process completed with exit code 2.\n" + strings.Repeat(stamp+"Post job cleanup.\n", 3000)
	for _, repo := range []string{public, private} {
		s, app := start(t)
		s.Runs = []githubtest.Run{
			{ID: 7, WorkflowID: 1, SHA: sha, Status: "completed", Conclusion: "failure", Log: log},
			{ID: 8, WorkflowID: 2, SHA: sha, Status: "completed", Conclusion: "success", Log: "fine"},
		}
		token, err := app.Mint(t.Context(), repo, github.StepWatch)
		if err != nil {
			t.Fatal(err)
		}
		logs, err := app.FailedLogs(t.Context(), token, branch, sha)
		if err != nil || len(logs) != 1 {
			t.Fatalf("%d logs, %v", len(logs), err)
		}
		if logs[0].URL != "https://github.com/"+repo+"/actions/runs/7/job/7" {
			t.Error(logs[0].URL)
		}
		text := logs[0].Text
		if !strings.HasSuffix(text, "noise\n--- FAIL: TestGreeting\ngot \"hello\" ?\n##[error]Process completed with exit code 2.") || len(text) > 16<<10 || len(text) < 15<<10 {
			t.Errorf("%d bytes, that end in %q", len(text), text[max(0, len(text)-200):])
		}
	}
	// Not more than three, and not one that expired.
	s, app := start(t)
	for id := range int64(5) {
		s.Runs = append(s.Runs, githubtest.Run{ID: id + 1, WorkflowID: id, SHA: sha, Status: "completed", Conclusion: "failure", Log: "x", Expired: id == 0})
	}
	token, _ := app.Mint(t.Context(), public, github.StepWatch)
	if logs, err := app.FailedLogs(t.Context(), token, branch, sha); err != nil || len(logs) != 3 || !strings.HasSuffix(logs[0].URL, "/runs/2/job/2") {
		t.Errorf("%d logs, %v", len(logs), err)
	}
	// Somebody made so many that the real one may not be there.
	for id := range int64(100) {
		s.Runs = append(s.Runs, githubtest.Run{ID: id + 10, SHA: sha, Fork: true, Status: "completed"})
	}
	if ci, err := app.CI(t.Context(), token, branch, sha); err == nil {
		t.Errorf("too many runs: %s", ci)
	}
	// A log that is one huge line, or full of errors, or where nothing can be read, or that never got written.
	for name, body := range map[string]string{"one line": strings.Repeat("x", 5<<20), "escapes": strings.Repeat("\x1b]", 10<<20), "all errors": strings.Repeat("##[error]x\n", 300_000), "nothing": ""} {
		s, app := start(t)
		s.Runs = []githubtest.Run{{ID: 7, SHA: sha, Status: "completed", Conclusion: "failure", Log: body}}
		token, _ := app.Mint(t.Context(), public, github.StepWatch)
		logs, err := app.FailedLogs(t.Context(), token, branch, sha)
		if err != nil || (name == "nothing" || name == "escapes") != (len(logs) == 0) || len(logs) == 1 && len(logs[0].Text) > 16<<10 {
			t.Errorf("%s: %d logs, %v", name, len(logs), err)
		}
	}
}

// The failure must be in what the agent gets, wherever the log has it.
func TestFailedLogsHaveTheFailure(t *testing.T) {
	t.Parallel()
	const failure = "--- FAIL: TestGreeting"
	noise := func(n int) string { return strings.Repeat("noise\n", n) }
	for name, tc := range map[string]struct{ log, want string }{
		"a later step fails too": {noise(20_000) + failure + "\n##[error]exit code 2\n" + noise(20_000) + "##[error]No files were found\n", failure},
		"a long cleanup":         {noise(20_000) + failure + "\n##[error]exit code 2\n" + noise(100_000), failure},
		"too long":               {failure + "\n##[error]exit code 2\n" + strings.Repeat(noise(1000), 12_000), "its end was not read"},
		"hidden text":            {"a\u202eb\u200bc\U000e0041\n", "abc"},
	} {
		s, app := start(t)
		s.Runs = []githubtest.Run{{ID: 7, SHA: sha, Status: "completed", Conclusion: "failure", Log: tc.log}}
		token, _ := app.Mint(t.Context(), public, github.StepWatch)
		logs, err := app.FailedLogs(t.Context(), token, branch, sha)
		if err != nil || len(logs) != 1 || !strings.Contains(logs[0].Text, tc.want) || len(logs[0].Text) > 16<<10 {
			t.Errorf("%s: %d logs, %v", name, len(logs), err)
		}
	}
}
