// Package secretstest gives the tests a real filter for secrets.
package secretstest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets"
)

// build compiles the gitleaks of the runtime's image, and leaves it in the user's cache. Go checks
// it against its checksum database.
func build() (string, error) {
	mod, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(strings.TrimSpace(string(mod))), "internal/secrets/gitleaks.version"))
	if err != nil {
		return "", err
	}
	version := strings.TrimSpace(string(data))
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "kruzer-agent-runtime", "gitleaks-"+version)
	bin := filepath.Join(dir, "gitleaks")
	if _, err := os.Stat(bin); err == nil { // #nosec G703 -- the version is a file of this repo
		return bin, nil
	}
	cmd := exec.Command("go", "install", "github.com/zricethezav/gitleaks/v8@"+version) // #nosec G204 -- a file of this repo
	cmd.Env = append(os.Environ(), "GOBIN="+dir, "GOFLAGS=")
	cmd.Stderr = os.Stderr
	return bin, cmd.Run()
}

// One for all the tests of a package: starting it runs it once.
var filter = sync.OnceValues(func() (*secrets.Filter, error) {
	bin, err := build()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "secretstest")
	if err != nil {
		return nil, err
	}
	return secrets.New(context.Background(), bin, dir)
})

// Filter returns a filter that works.
func Filter(t *testing.T) *secrets.Filter {
	t.Helper()
	f, err := filter()
	if err != nil {
		t.Fatalf("a filter for the tests: %v", err)
	}
	return f
}
