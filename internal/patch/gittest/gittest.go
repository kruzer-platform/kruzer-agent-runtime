// Package gittest is a git server over HTTP, with real repos and GitHub's way to authenticate.
package gittest

import (
	"fmt"
	"net/http"
	"net/http/cgi" // #nosec G504 -- only for tests, and Go is newer than 1.6.3
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Server has repos on this disk. Its URL is https://github.com's place.
type Server struct {
	*httptest.Server
	dir   string
	mu    sync.Mutex
	allow func(token, repo string, write bool) bool
}

// New starts a server where anyone reads and nobody writes.
func New(t *testing.T) *Server {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{dir: t.TempDir(), allow: func(_, _ string, write bool) bool { return !write }}
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + s.dir, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=test", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repo, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), ".git/")
		_, token, _ := r.BasicAuth()
		write := strings.HasSuffix(r.URL.Path, "git-receive-pack") || r.URL.Query().Get("service") == "git-receive-pack"
		s.mu.Lock()
		allowed := s.allow(token, repo, write)
		s.mu.Unlock()
		if !allowed {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// Allow changes who may read, or write, a repo (owner/name): the token "" is no token. It can be
// called between two calls of git, which the race detector does not see as an order.
func (s *Server) Allow(f func(token, repo string, write bool) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allow = f
}

// Remote is the URL of a repo.
func (s *Server) Remote(repo string) string { return s.URL + "/" + repo + ".git" }

// Create makes a repo whose branch main has one commit with these files, and returns the commit. A
// content that starts with "-> " is a symbolic link.
func (s *Server) Create(t *testing.T, repo string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(s.dir, repo+".git")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	Git(t, dir, nil, "init", "--quiet", "--bare", "-b", "main")
	Git(t, dir, nil, "config", "http.receivepack", "true")
	Git(t, dir, nil, "config", "uploadpack.allowAnySHA1InWant", "true")
	for name, content := range files {
		mode := "100644"
		if target, ok := strings.CutPrefix(content, "-> "); ok {
			mode, content = "120000", target
		}
		blob := Git(t, dir, []byte(content), "hash-object", "-w", "--stdin")
		Git(t, dir, []byte(fmt.Sprintf("%s %s\t%s\n", mode, blob, name)), "update-index", "--add", "--index-info")
	}
	commit := Git(t, dir, []byte("First commit\n"), "commit-tree", Git(t, dir, nil, "write-tree"))
	Git(t, dir, nil, "update-ref", "refs/heads/main", commit)
	return commit
}

// Git runs git in a repo of the server, and returns what it says.
func (s *Server) Git(t *testing.T, repo string, args ...string) string {
	t.Helper()
	return Git(t, filepath.Join(s.dir, repo+".git"), nil, args...)
}

// Git runs git in dir, with an identity and without the machine's configuration.
func Git(t *testing.T, dir string, stdin []byte, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) // #nosec G204 -- a test
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(string(stdin))
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=/does/not/exist", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Agent", "GIT_AUTHOR_EMAIL=agent@example.com", "GIT_COMMITTER_NAME=Agent", "GIT_COMMITTER_EMAIL=agent@example.com",
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, stderr.String())
	}
	return strings.TrimRight(string(out), "\n")
}
