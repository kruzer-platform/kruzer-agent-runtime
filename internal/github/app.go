// Package github is the runtime's identity on GitHub, the App kruzer-agents (kruzer-platform ADR
// 0019): it mints a token for each step, reads the CI and opens pull requests.
//
// Nothing here merges, approves or labels, on purpose. No error has a token, the key, or anything
// GitHub answered.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The topics that say what kind of repo it is (ADR 0018).
const (
	topicService  = "kruzer-service"
	topicPlatform = "kruzer-platform-component"
)

var (
	// ErrNotAllowed means that no agent works on that repo, or that the App does not see it.
	ErrNotAllowed = errors.New("agents do not work on this repo")
	// ErrUnavailable means that GitHub did not answer, or asked to wait: it is worth trying later.
	ErrUnavailable = errors.New("GitHub does not answer now")
)

const (
	callTimeout = 10 * time.Second
	maxAnswer   = 8 << 20
)

// App mints tokens. Only the runtime has its key.
type App struct {
	Config
	key    *rsa.PrivateKey
	client *http.Client
}

// Config says which App this is, and where it is installed. None of it is a secret.
type Config struct {
	ID, Installation int64
	// Org is the only owner whose repos count: a topic on somebody else's repo proves nothing.
	Org string
	// APIURL is https://api.github.com, but for the tests.
	APIURL string
}

// New returns the App whose private key is in PEM.
func New(c Config, key []byte) (*App, error) {
	if c.ID <= 0 || c.Installation <= 0 || c.Org == "" || c.APIURL == "" {
		return nil, errors.New("the App's id, installation, organization and API are required")
	}
	block, _ := pem.Decode(key)
	if block == nil {
		return nil, errors.New("the App's key is not in PEM")
	}
	private, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		other, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		rsaKey, ok := other.(*rsa.PrivateKey)
		if err != nil || !ok {
			return nil, errors.New("the App's key is not an RSA private key")
		}
		private = rsaKey
	}
	return &App{Config: c, key: private, client: &http.Client{
		Timeout: callTimeout,
		// A repo that changed its name answers with a redirect: it is not the one that was asked for.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Step is what a token is for. It has the permissions of that step and no other (plan Q2).
type Step struct {
	name        string
	permissions map[string]string
}

// The steps.
var (
	// StepRead clones a private repo. It is the only one whose token reaches a sandbox.
	StepRead = Step{"read", map[string]string{"contents": "read"}}
	// StepPublish pushes the run's branch and opens its pull request.
	StepPublish = Step{"publish", map[string]string{"contents": "write", "pull_requests": "write"}}
	// StepWatch reads the CI and its logs.
	StepWatch = Step{"watch", map[string]string{"actions": "read"}}

	// stepLook reads the topics, which decide if there is another token. It never leaves this package.
	stepLook = Step{"look", nil}
)

// Repo is what GitHub says of a repo where agents work.
type Repo struct {
	ID            int64
	Name          string // owner/name, as GitHub writes it
	Private       bool
	DefaultBranch string
}

// Token acts on one repo, for one step and for an hour. Printing it does not show it.
type Token struct {
	Repo  Repo
	value string
}

// Value returns the token itself. Never log it.
func (t Token) Value() string { return t.value }

func (t Token) String() string { return "a token for " + t.Repo.Name }

// GoString is for %#v.
func (t Token) GoString() string { return t.String() }

// LogValue is for slog.
func (t Token) LogValue() slog.Value { return slog.StringValue(t.String()) }

// Look reads the repo from GitHub, and returns ErrNotAllowed if no agent works on it: only on the
// services, and never on a platform component even if it is also a service (plan D16).
func (a *App) Look(ctx context.Context, name string) (Repo, error) {
	owner, short, ok := strings.Cut(name, "/")
	if !ok || !strings.EqualFold(owner, a.Org) || !repoPattern.MatchString(short) || short == "." || short == ".." {
		return Repo{}, ErrNotAllowed
	}
	token, err := a.mint(ctx, stepLook, map[string]any{"repositories": []string{short}}, 0)
	if err != nil {
		return Repo{}, err
	}
	var x struct {
		ID            int64    `json:"id"`
		FullName      string   `json:"full_name"`
		Private       *bool    `json:"private"`
		Archived      bool     `json:"archived"`
		Disabled      bool     `json:"disabled"`
		DefaultBranch string   `json:"default_branch"`
		Topics        []string `json:"topics"`
	}
	if err := a.call(ctx, http.MethodGet, "/repos/"+a.Org+"/"+short, token, nil, &x); err != nil {
		return Repo{}, fmt.Errorf("reading the repo: %w", err)
	}
	if !strings.EqualFold(x.FullName, name) || x.ID <= 0 || x.Private == nil || x.Archived || x.Disabled ||
		!slices.Contains(x.Topics, topicService) || slices.Contains(x.Topics, topicPlatform) {
		return Repo{}, ErrNotAllowed
	}
	return Repo{ID: x.ID, Name: x.FullName, Private: *x.Private, DefaultBranch: x.DefaultBranch}, nil
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// Mint returns a token for one step on one repo. It looks at the repo every time: nothing of an
// earlier answer is kept.
func (a *App) Mint(ctx context.Context, name string, step Step) (Token, error) {
	if len(step.permissions) == 0 {
		return Token{}, errors.New("a token needs a step") // none asks for all the App has
	}
	repo, err := a.Look(ctx, name)
	if err != nil {
		return Token{}, err
	}
	return a.mintFor(ctx, repo, step)
}

// mintFor asks by the repo's id: another one could have taken its name since.
func (a *App) mintFor(ctx context.Context, repo Repo, step Step) (Token, error) {
	value, err := a.mint(ctx, step, map[string]any{"repository_ids": []int64{repo.ID}}, repo.ID)
	return Token{repo, value}, err
}

// Reader returns the repo, and the token a sandbox needs to clone it: none if it is public.
func (a *App) Reader(ctx context.Context, name string) (Repo, string, error) {
	repo, err := a.Look(ctx, name)
	if err != nil || !repo.Private {
		return repo, "", err
	}
	token, err := a.mintFor(ctx, repo, StepRead)
	return repo, token.value, err
}

// Revoke ends a token before its hour.
func (a *App) Revoke(ctx context.Context, t Token) error {
	return a.call(ctx, http.MethodDelete, "/installation/token", t.value, nil, nil)
}

// mint asks for a token, and refuses one that can do more than what was asked for.
func (a *App) mint(ctx context.Context, step Step, body map[string]any, id int64) (string, error) {
	jwt, err := a.jwt(time.Now())
	if err != nil {
		return "", err
	}
	// GitHub adds metadata: read to every token.
	want := map[string]string{"metadata": "read"}
	maps.Copy(want, step.permissions)
	body["permissions"] = want
	var x struct {
		Token        string            `json:"token"`
		Permissions  map[string]string `json:"permissions"`
		Selection    string            `json:"repository_selection"`
		Repositories []struct {
			ID int64 `json:"id"`
		} `json:"repositories"`
	}
	err = a.call(ctx, http.MethodPost, "/app/installations/"+strconv.FormatInt(a.Installation, 10)+"/access_tokens", jwt, body, &x)
	if status := (*statusError)(nil); errors.As(err, &status) && status.code == http.StatusUnprocessableEntity {
		return "", ErrNotAllowed // the App does not see that repo
	}
	if err != nil {
		return "", fmt.Errorf("minting a token to %s: %w", step.name, err)
	}
	if x.Token == "" || !maps.Equal(x.Permissions, want) || x.Selection != "selected" ||
		len(x.Repositories) != 1 || id != 0 && x.Repositories[0].ID != id {
		return "", fmt.Errorf("minting a token to %s: GitHub gave another one than asked for", step.name)
	}
	return x.Token, nil
}

// jwt proves to GitHub that this is the App, for some minutes.
func (a *App) jwt(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	payload := fmt.Sprintf(`{"iat":%d,"exp":%d,"iss":"%d"}`, now.Add(-time.Minute).Unix(), now.Add(8*time.Minute).Unix(), a.ID)
	signed := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(payload))
	hash := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, hash[:])
	if err != nil {
		return "", errors.New("signing as the App failed")
	}
	return signed + "." + enc.EncodeToString(signature), nil
}

// statusError is an answer that is not the expected one.
type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("GitHub answered HTTP %d", e.code) }

// call asks the API, and reads its answer into out unless it is nil.
func (a *App) call(ctx context.Context, method, path, token string, body, out any) error {
	res, err := a.do(ctx, method, path, token, body)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return &statusError{res.StatusCode}
	}
	if out == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return fmt.Errorf("%w: its answer was cut", ErrUnavailable)
	}
	if len(data) > maxAnswer || json.Unmarshal(data, out) != nil {
		return errors.New("GitHub's answer cannot be read")
	}
	return nil
}

// do sends one request. What is worth trying again is already an ErrUnavailable.
func (a *App) do(ctx context.Context, method, path, token string, body any) (*http.Response, error) {
	var data io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		data = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.APIURL+path, data)
	if err != nil {
		return nil, errors.New("the request to GitHub is not valid")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "kruzer-agent-runtime")
	res, err := a.client.Do(req)
	if err != nil {
		return nil, unavailable(err)
	}
	limited := res.StatusCode == http.StatusForbidden && (res.Header.Get("Retry-After") != "" || res.Header.Get("X-RateLimit-Remaining") == "0")
	if limited || res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		_ = res.Body.Close()
		return nil, fmt.Errorf("%w: HTTP %d", ErrUnavailable, res.StatusCode)
	}
	return res, nil
}

// unavailable drops the URL from an error of the network: a log's has a signature in it.
func unavailable(err error) error {
	if x := (*url.Error)(nil); errors.As(err, &x) {
		err = x.Err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}
