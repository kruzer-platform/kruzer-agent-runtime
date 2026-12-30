// Package githubtest is a GitHub for the tests. It checks the App's signature and what each token
// may do, on a private repo too, where GitHub asks for permissions that a public one hides.
package githubtest

import (
	"cmp"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github"
)

// The App.
const (
	AppID        = 1234
	Installation = 5678
	Org          = "kruzer-platform"
)

// has is what the real App has (ADR 0019).
var has = map[string]string{
	"contents": "write", "pull_requests": "write", "issues": "write", "checks": "read",
	"statuses": "read", "actions": "read", "metadata": "read",
}

// Repo of the organization.
type Repo struct {
	ID       int64
	FullName string
	Private  bool
	Archived bool
	Disabled bool
	Topics   []string
	// Hidden ones are not in the App's installation.
	Hidden bool
}

// Run of a workflow, with one job.
type Run struct {
	ID, WorkflowID     int64
	SHA                string
	Status, Conclusion string
	Log                string
	// Branch is agent/x if it is empty, and Event pull_request.
	Branch, Event string
	// Fork says that it is of another repo's pull request.
	Fork bool
	// Expired says that its log is not there any more.
	Expired bool
}

// Pull request.
type Pull struct {
	Number                        int
	Repo, Head, Base, Title, Body string
	State                         string
}

type grant struct {
	repo        *Repo
	permissions map[string]string
}

// Server is the API. Change its fields only through Do.
type Server struct {
	*httptest.Server
	key *rsa.PrivateKey

	mu     sync.Mutex
	tokens map[string]grant
	Repos  map[string]*Repo // by short name
	Runs   []Run
	Pulls  []Pull
	// Calls are the requests so far: "METHOD /path".
	Calls []string
	// Minted are the permissions of each token that was asked for, but those that only look.
	Minted []map[string]string
	// Answer, if it is not nil, can answer first.
	Answer func(w http.ResponseWriter, r *http.Request) bool
	// Sha returns the commit of a branch, for a new pull request.
	Sha func(repo, branch string) string
}

// New starts a GitHub with these repos.
func New(t *testing.T, repos ...Repo) *Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{key: key, tokens: map[string]grant{}, Repos: map[string]*Repo{}, Sha: func(string, string) string { return "" }}
	for i, repo := range repos {
		if repo.ID == 0 {
			repo.ID = int64(100 + i)
		}
		if repo.FullName == "" {
			t.Fatal("a repo needs a name")
		}
		s.Repos[short(repo.FullName)] = &repo
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func short(name string) string { return name[strings.LastIndex(name, "/")+1:] }

// Do changes the server while nobody asks it anything.
func (s *Server) Do(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// Key is the App's private key, as GitHub gives it.
func (s *Server) Key() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(s.key)})
}

// App returns the App of this GitHub.
func (s *Server) App(t *testing.T) *github.App {
	t.Helper()
	app, err := github.New(github.Config{ID: AppID, Installation: Installation, Org: Org, APIURL: s.URL}, s.Key())
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// May says whether a token gives that access to the contents of a repo. "" is no token.
func (s *Server) May(token, fullName string, write bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.Repos[short(fullName)]
	if repo == nil || repo.FullName != fullName {
		return false
	}
	g, ok := s.tokens[token]
	if token != "" && !ok {
		return false
	}
	return s.may(g, repo, "contents", write)
}

func (s *Server) may(g grant, repo *Repo, permission string, write bool) bool {
	if g.repo != repo {
		return !write && !repo.Private && permission != "actions"
	}
	level := g.permissions[permission]
	return level == "write" || !write && (level == "read" || !repo.Private && permission != "actions")
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Calls = append(s.Calls, r.Method+" "+r.URL.Path)
	if s.Answer != nil && s.Answer(w, r) {
		return
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/app/installations/%d/access_tokens", Installation):
		s.mint(w, r, bearer)
	case parts[0] == "logs": // where the logs are: whoever has the address reads them, without a token
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		i := slices.IndexFunc(s.Runs, func(x Run) bool { return x.ID == id })
		if r.Header.Get("Authorization") != "" || i < 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(s.Runs[i].Log)) // #nosec G705 -- a test
	default:
		g, ok := s.tokens[bearer]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
			delete(s.tokens, bearer)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if len(parts) < 3 || parts[0] != "repos" || s.Repos[parts[2]] == nil || s.Repos[parts[2]].FullName != parts[1]+"/"+parts[2] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s.repo(w, r, g, s.Repos[parts[2]], r.Method+" "+strings.Join(parts[3:], "/"))
	}
}

func (s *Server) mint(w http.ResponseWriter, r *http.Request, jwt string) {
	if !s.signed(jwt) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body struct {
		Repositories  []string          `json:"repositories"`
		RepositoryIDs []int64           `json:"repository_ids"`
		Permissions   map[string]string `json:"permissions"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	var repo *Repo
	for name, x := range s.Repos {
		if !x.Hidden && (slices.Contains(body.Repositories, name) || slices.Contains(body.RepositoryIDs, x.ID)) {
			repo = x
		}
	}
	if repo == nil || len(body.Repositories)+len(body.RepositoryIDs) != 1 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	permissions := maps.Clone(body.Permissions)
	if len(permissions) == 0 {
		permissions = maps.Clone(has)
	}
	for name, level := range permissions {
		if has[name] != level && has[name] != "write" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
	}
	permissions["metadata"] = "read"
	if len(permissions) > 1 {
		s.Minted = append(s.Minted, permissions)
	}
	token := "ghs_" + (rand.Text() + rand.Text())[:36]
	s.tokens[token] = grant{repo, permissions}
	answer(w, http.StatusCreated, map[string]any{
		"token": token, "permissions": permissions, "repository_selection": "selected",
		"repositories": []any{map[string]any{"id": repo.ID}},
	})
}

func (s *Server) signed(jwt string) bool {
	i := strings.LastIndex(jwt, ".")
	if i < 0 {
		return false
	}
	signature, _ := base64.RawURLEncoding.DecodeString(jwt[i+1:])
	hash := sha256.Sum256([]byte(jwt[:i]))
	if rsa.VerifyPKCS1v15(&s.key.PublicKey, crypto.SHA256, hash[:], signature) != nil {
		return false
	}
	_, payload, _ := strings.Cut(jwt[:i], ".")
	data, _ := base64.RawURLEncoding.DecodeString(payload)
	var x struct {
		Iat, Exp int64
		Iss      string
	}
	now := time.Now().Unix()
	return json.Unmarshal(data, &x) == nil && x.Iss == strconv.Itoa(AppID) && x.Iat <= now-30 && x.Exp > now && x.Exp-x.Iat <= 600
}

func (s *Server) repo(w http.ResponseWriter, r *http.Request, g grant, repo *Repo, call string) {
	allowed := func(permission string, write bool) bool {
		ok := s.may(g, repo, permission, write)
		if !ok {
			w.WriteHeader(http.StatusForbidden)
		}
		return ok
	}
	switch {
	case call == "GET ":
		if allowed("metadata", false) {
			answer(w, http.StatusOK, map[string]any{"id": repo.ID, "full_name": repo.FullName, "private": repo.Private,
				"archived": repo.Archived, "disabled": repo.Disabled, "default_branch": "main", "topics": repo.Topics})
		}
	case call == "GET pulls":
		if !allowed("pull_requests", false) {
			return
		}
		out := []any{}
		for _, p := range s.Pulls {
			if p.Repo == repo.FullName && p.Base == r.URL.Query().Get("base") && Org+":"+p.Head == r.URL.Query().Get("head") && (p.State == "open" || r.URL.Query().Get("state") == "all") {
				out = append(out, s.pull(p))
			}
		}
		answer(w, http.StatusOK, out)
	case call == "POST pulls":
		if !allowed("pull_requests", true) {
			return
		}
		var p Pull
		_ = json.NewDecoder(r.Body).Decode(&p)
		p.Number, p.Repo, p.State = len(s.Pulls)+1, repo.FullName, "open"
		s.Pulls = append(s.Pulls, p)
		answer(w, http.StatusCreated, s.pull(p))
	case call == "GET actions/runs":
		if !allowed("actions", false) {
			return
		}
		out := []any{}
		for _, x := range s.Runs {
			from, branch, event := repo.ID, cmp.Or(x.Branch, "agent/x"), cmp.Or(x.Event, "pull_request")
			if x.Fork {
				from++
			}
			if q := r.URL.Query(); x.SHA == q.Get("head_sha") && event == q.Get("event") {
				out = append(out, map[string]any{"id": x.ID, "workflow_id": x.WorkflowID, "head_sha": x.SHA, "status": x.Status, "conclusion": x.Conclusion,
					"head_branch": branch, "head_repository": map[string]any{"id": from}})
			}
		}
		total := len(out)
		answer(w, http.StatusOK, map[string]any{"total_count": total, "workflow_runs": out[:min(total, 100)]})
	case strings.HasPrefix(call, "GET actions/runs/"): // …/<id>/jobs: a job has its run's id
		if !allowed("actions", false) {
			return
		}
		id, _ := strconv.ParseInt(strings.Split(call, "/")[2], 10, 64)
		out := []any{map[string]any{"id": 0, "conclusion": "success"}}
		for _, x := range s.Runs {
			if x.ID == id {
				out = append(out, map[string]any{"id": x.ID, "conclusion": x.Conclusion})
			}
		}
		answer(w, http.StatusOK, map[string]any{"jobs": out})
	case strings.HasPrefix(call, "GET actions/jobs/"):
		if !allowed("actions", false) {
			return
		}
		if id, _ := strconv.ParseInt(strings.Split(call, "/")[2], 10, 64); slices.ContainsFunc(s.Runs, func(x Run) bool { return x.ID == id && x.Expired }) {
			w.WriteHeader(http.StatusGone)
		} else {
			w.Header().Set("Location", s.URL+"/logs/"+strings.Split(call, "/")[2])
			w.WriteHeader(http.StatusFound)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *Server) pull(p Pull) map[string]any {
	return map[string]any{
		"number": p.Number, "state": p.State, "html_url": fmt.Sprintf("https://github.com/%s/pull/%d", p.Repo, p.Number),
		"head": map[string]any{"sha": s.Sha(p.Repo, p.Head)},
	}
}

func answer(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
