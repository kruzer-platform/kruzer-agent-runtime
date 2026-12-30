package secrets_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets/secretstest"
)

// Made here: a key written in this file would be found by the repo's own gitleaks.
func gitHubToken() string { return "ghs_" + (rand.Text() + rand.Text())[:36] }
func awsKey() string      { return "AKIA" + rand.Text()[:16] }

// noise returns n bytes in lines without a secret nor an empty line.
func noise(n int) string {
	return strings.Repeat("the quick brown fox jumps over the lazy dog\n", n/44+1)[:n]
}

func rules(found []secrets.Finding) (out []string) {
	for _, f := range found {
		out = append(out, f.Rule)
	}
	return out
}

func TestFindByRule(t *testing.T) {
	t.Parallel()
	f := secretstest.Filter(t)
	for name, tc := range map[string]struct{ text, rule string }{
		"nothing":        {"func main() {}\n", ""},
		"empty":          {"", ""},
		"a GitHub token": {"x = " + gitHubToken(), "github-app-token"},
		"an AWS key":     {"id: " + awsKey() + "\n", "aws-access-token"},
		"a private key": {"-----BEGIN RSA PRIVATE" + " KEY-----\n" + strings.Repeat(rand.Text()+rand.Text()+"\n", 20) +
			"-----END RSA PRIVATE" + " KEY-----\n", "private-key"},
		"in base64": {"data: " + base64.StdEncoding.EncodeToString([]byte("token="+gitHubToken()+"\n")), "github-app-token"},
		// What an agent could write so that gitleaks looks away.
		"with an allow comment": {"x = " + gitHubToken() + " # gitleaks" + ":allow", "github-app-token"},
		"after a PDF's start":   {"%PDF-1.7\n" + gitHubToken(), "github-app-token"},
		"after a zip's start":   {"PK\x03\x04\x00\x00" + "\n" + gitHubToken(), "github-app-token"},
		"after a tar's mark":    {strings.Repeat("a", 251) + "\n     ustar\x00\n" + gitHubToken(), "github-app-token"},
		// Rules that gitleaks only has for files with a certain name.
		"in a Kubernetes Secret": {"apiVersion: v1\nkind: Secret\nmetadata:\n  name: x\ndata:\n  password: " + base64.StdEncoding.EncodeToString([]byte(rand.Text())) + "\n", "kubernetes-secret-yaml"},
		"in a nuget.config":      {"<add key=\"ClearTextPassword\" value=\"" + rand.Text() + "\" />", "nuget-config-password"},
		"in a Terraform file":    {"administrator_login_password = \"" + rand.Text()[:16] + "\"\n", "hashicorp-tf-password"},
		"in a PHP file":          {"'secret_key' => 'sk_" + (rand.Text() + rand.Text())[:29] + "',\n", "freemius-secret-key"},
		"among binary":           {"\x00\x01\xff\n" + gitHubToken() + "\n\x00", "github-app-token"},
		"at the end of a 2 MiB":  {noise(2<<20) + "\n" + gitHubToken(), "github-app-token"},
		"in a single long line":  {strings.Repeat("a ", 300_000) + gitHubToken() + strings.Repeat(" b", 300_000), "github-app-token"},
		"on two texts' boundary": {noise(22_000-20) + " " + gitHubToken() + " " + noise(9000), "github-app-token"},
	} {
		t.Run(name, func(t *testing.T) {
			found, err := f.Find(t.Context(), secrets.Known{}, []byte(tc.text), []byte("a last text"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.rule == "" && len(found) != 0 || tc.rule != "" && !slices.Contains(rules(found), tc.rule) {
				t.Errorf("found %v, want %q", found, tc.rule)
			}
		})
	}
}

// Wherever gitleaks cuts its input, there is a token: every one must be found.
func TestFindAtEveryCut(t *testing.T) {
	t.Parallel()
	f := secretstest.Filter(t)
	var text strings.Builder
	want := map[string]bool{}
	for text.Len() < 5<<16 { // more would be over the limit of findings
		token := gitHubToken()
		want[token] = true
		text.WriteString(token + " ")
	}
	found, err := f.Find(t.Context(), secrets.Known{}, []byte(text.String()))
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range found {
		delete(want, x.Secret())
	}
	if len(want) != 0 {
		t.Errorf("%d tokens were missed", len(want))
	}
}

func TestTooManyFindings(t *testing.T) {
	t.Parallel()
	var text strings.Builder
	for text.Len() < 1<<20 {
		text.WriteString(gitHubToken() + " ")
	}
	if _, err := secretstest.Filter(t).Find(t.Context(), secrets.Known{}, []byte(text.String())); !errors.Is(err, secrets.ErrTooMany) {
		t.Error(err)
	}
}

func TestFindKnown(t *testing.T) {
	t.Parallel()
	f := secretstest.Filter(t)
	value := "sk-" + strings.ToLower(rand.Text()) // no rule needs to know its shape
	token := rand.Text()
	hash := sha256.Sum256([]byte(token))
	known := secrets.Known{Values: []string{"another value, not there", value}, TokenHashes: [][]byte{hash[:]}}
	wrapped := base64.StdEncoding.EncodeToString([]byte("some text before " + value + " and after"))
	for name, tc := range map[string]struct {
		text string
		want bool
	}{
		"nothing":               {"hello " + rand.Text(), false},
		"as it is":              {"a" + value + "b", true},
		"hexadecimal":           {hex.EncodeToString([]byte("a" + value)), true},
		"HEXADECIMAL":           {strings.ToUpper(hex.EncodeToString([]byte(value))), true},
		"base64":                {base64.StdEncoding.EncodeToString([]byte(value)), true},
		"base64, one after":     {base64.StdEncoding.EncodeToString([]byte("a" + value + "a")), true},
		"base64, two after":     {base64.URLEncoding.EncodeToString([]byte("ab" + value + "xyz")), true},
		"base64 in lines":       {wrapped[:20] + "\n" + wrapped[20:40] + "\r\n" + wrapped[40:], true},
		"the result token":      {"it is " + token + ".", true},
		"the token, surrounded": {"ABC" + token + "XYZ", true},
		"half a token":          {token[:20], false},
	} {
		t.Run(name, func(t *testing.T) {
			found, err := f.Find(t.Context(), known, []byte("a first text"), []byte(tc.text))
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(rules(found), secrets.RuleKnown) != tc.want {
				t.Errorf("found %v", found)
			}
		})
	}
	for name, bad := range map[string]secrets.Known{
		"an empty value": {Values: []string{""}}, "a short value": {Values: []string{"abc"}}, "not a hash": {TokenHashes: [][]byte{{1}}},
	} {
		if _, err := f.Find(t.Context(), bad, []byte("text")); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// If the filter does not work, nothing may pass.
func TestABrokenFilterIsAnError(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"it finds nothing":              "cat >/dev/null; exit 0",
		"it fails":                      "cat >/dev/null; exit 1",
		"it does not read all":          "exit 42",
		"it says found, without saying": "cat >/dev/null; exit 42",
		"its report is something else":  "cat >/dev/null; echo hello; exit 42",
	} {
		bin := filepath.Join(t.TempDir(), "gitleaks")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil { // #nosec G306 -- it has to run
			t.Fatal(err)
		}
		if _, err := secrets.New(t.Context(), bin, t.TempDir()); err == nil {
			t.Errorf("%s, and it was accepted", name)
		}
	}
	if _, err := secrets.New(t.Context(), "/does/not/exist", t.TempDir()); err == nil {
		t.Error("a filter without gitleaks was accepted")
	}
}

func TestAFindingDoesNotPrintItsSecret(t *testing.T) {
	t.Parallel()
	f := secretstest.Filter(t)
	token := gitHubToken()
	found, err := f.Find(t.Context(), secrets.Known{}, []byte(token))
	if err != nil || len(found) != 1 || found[0].Secret() != token {
		t.Fatalf("found %d, %v", len(found), err)
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		if strings.Contains(fmt.Sprintf(format, found), token) {
			t.Errorf("%s prints it", format)
		}
	}
}

// Old private keys have an empty line after their first ones.
func TestFindAKeyWithAnEmptyLine(t *testing.T) {
	t.Parallel()
	f := secretstest.Filter(t)
	key := "-----BEGIN RSA PRIVATE" + " KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,0123456789ABCDEF\n\n" +
		strings.Repeat(rand.Text()+rand.Text()+"\n", 25) + "-----END RSA PRIVATE" + " KEY-----\n"
	for n := range 40 {
		text := noise(n*1713) + "\n" + key + noise(n*997)
		found, err := f.Find(t.Context(), secrets.Known{}, []byte(text))
		if err != nil || !slices.Contains(rules(found), "private-key") {
			t.Errorf("after %d bytes: %v %v", n*1713, found, err)
		}
	}
}
