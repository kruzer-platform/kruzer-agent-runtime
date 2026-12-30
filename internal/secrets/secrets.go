// Package secrets looks for secrets in what the runtime is about to publish or to store (phase 2
// plan, D20 and D22): the values it knows, and what gitleaks' own rules find. It is a filter and
// not a guarantee: whoever wants to hide a value from it can.
//
// Everything it reads is untrusted, and what it finds is a secret: neither gets into an error.
package secrets

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// RuleKnown is the rule of a finding that is one of the values in Known.
const RuleKnown = "known-value"

const (
	// minKnownChars is the shortest value that Known takes: a shorter one would be found in any
	// text, and an empty one means that whoever asks could not read it.
	minKnownChars = 16
	// gitleaks reads its input in blocks, and adds to each one at most 25,000 bytes until it finds
	// an empty line. With shorter pieces, each followed by an empty line, no piece is ever cut.
	// They overlap, so that what the end of a piece cuts is whole in the next one.
	pieceBytes   = 22_000
	overlapBytes = 6_000
	// foundExit is what gitleaks answers when it found something. 1 is any error of its own.
	foundExit   = 42
	scanTimeout = 2 * time.Minute
	maxOutput   = 32 << 20
)

// Known is what a run received, and so must not come out.
type Known struct {
	Values []string
	// TokenHashes are the SHA-256 of the result tokens, which the record keeps instead of them.
	TokenHashes [][]byte
}

// Finding is a secret that was found. Printing it shows only its rule.
type Finding struct {
	Rule   string
	secret string
}

// Secret returns the value, to take it out of a text or to compare it. Never log it.
func (f Finding) Secret() string { return f.secret }

func (f Finding) String() string { return f.Rule }

// GoString is for %#v.
func (f Finding) GoString() string { return f.Rule }

// Filter runs gitleaks.
type Filter struct {
	bin string
	dir string // with its configuration
}

// New returns a filter that runs the gitleaks in bin, after seeing it work. dir must exist, and be
// nobody else's.
func New(ctx context.Context, bin, dir string) (*Filter, error) {
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, err
	}
	for name, content := range map[string]string{
		configFile:   "[extend]\nuseDefault = true\n",
		templateFile: `{{ range . }}{{ .RuleID }} {{ .Secret | b64enc }}{{ "\n" }}{{ end }}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			return nil, err
		}
	}
	f := &Filter{bin: path, dir: dir}
	if _, err := f.Find(ctx, Known{}); err != nil {
		return nil, err
	}
	return f, nil
}

const (
	configFile = "gitleaks.toml"
	// Its JSON report repeats the whole line of each finding, and a text can be a single line.
	templateFile = "gitleaks.tmpl"
)

// Find returns every secret in the texts, once. An error means that they were not looked at whole,
// and so that they must not be published.
func (f *Filter) Find(ctx context.Context, known Known, texts ...[]byte) ([]Finding, error) {
	found, err := findKnown(known, texts)
	if err != nil {
		return nil, err
	}
	byRule, err := f.gitleaks(ctx, texts)
	if err != nil {
		return nil, fmt.Errorf("the filter for secrets failed: %w", err)
	}
	seen := map[Finding]bool{}
	return slices.DeleteFunc(append(found, byRule...), func(x Finding) bool {
		again := seen[x]
		seen[x] = true
		return again
	}), nil
}

func findKnown(known Known, texts [][]byte) ([]Finding, error) {
	var out []Finding
	forms := make([][][]byte, len(known.Values))
	for i, v := range known.Values {
		if len(v) < minKnownChars {
			return nil, errors.New("a value to look for is empty or too short")
		}
		forms[i] = encodings(v)
	}
	if len(forms) > 0 {
		for _, text := range texts {
			packed := bytes.Join(bytes.Fields(text), nil) // base64 is often cut in lines
			for i, v := range known.Values {
				if slices.ContainsFunc(forms[i], func(form []byte) bool {
					return bytes.Contains(text, form) || bytes.Contains(packed, form)
				}) {
					out = append(out, Finding{RuleKnown, v})
				}
			}
		}
	}
	for _, hash := range known.TokenHashes {
		if len(hash) != sha256.Size {
			return nil, errors.New("a hash to look for is not a SHA-256")
		}
	}
	if len(known.TokenHashes) > 0 {
		for _, text := range texts {
			out = append(out, findTokens(known.TokenHashes, text)...)
		}
	}
	return out, nil
}

// tokenChars is the length of a result token: rand.Text, in base32.
var tokenChars = len(rand.Text())

func findTokens(hashes [][]byte, text []byte) (out []Finding) {
	run := 0
	for i, c := range text {
		if c < 'A' && (c < '2' || c > '7') || c > 'Z' {
			run = 0
			continue
		}
		if run++; run < tokenChars {
			continue
		}
		candidate := text[i+1-tokenChars : i+1]
		hash := sha256.Sum256(candidate)
		if slices.ContainsFunc(hashes, func(h []byte) bool { return bytes.Equal(h, hash[:]) }) {
			out = append(out, Finding{RuleKnown, string(candidate)})
		}
	}
	return out
}

// encodings returns the value as it is, in hexadecimal and in base64, wherever it starts inside
// what was encoded.
func encodings(v string) [][]byte {
	raw := []byte(v)
	lower := hex.EncodeToString(raw)
	out := [][]byte{raw, []byte(lower), []byte(strings.ToUpper(lower))}
	for shift := range 3 {
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			text := enc.EncodeToString(append(make([]byte, shift), raw...))
			// The characters at both ends also depend on what is next to the value.
			start := (shift*8 + 5) / 6
			end := (shift + len(raw)) * 8 / 6
			out = append(out, []byte(text[start:end]))
		}
	}
	return out
}

// gitleaks returns what the default rules find. A secret made for this call goes last: if it is
// not in the answer, gitleaks did not read everything.
func (f *Filter) gitleaks(ctx context.Context, texts [][]byte) ([]Finding, error) {
	canary := "ghs_" + (rand.Text() + rand.Text())[:36]
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.bin, "stdin", // #nosec G204 -- the runtime's own configuration
		"--config", filepath.Join(f.dir, configFile),
		"--report-format", "template", "--report-template", filepath.Join(f.dir, templateFile), "--report-path", "-",
		"--gitleaks-ignore-path", f.dir, "--ignore-gitleaks-allow", // no text says what to ignore
		"--exit-code", fmt.Sprint(foundExit), "--no-banner", "--no-color", "--log-level", "error")
	cmd.Dir = f.dir
	cmd.Env = []string{"HOME=" + f.dir, "TMPDIR=" + f.dir, "GOMEMLIMIT=100MiB", "GOMAXPROCS=2"}
	cmd.Stdin = pieces(append(slices.Clone(texts), []byte(canary)))
	cmd.WaitDelay = 5 * time.Second
	out := capped{max: maxOutput}
	cmd.Stdout = &out // its messages, on stderr, could quote the text: dropped
	err := cmd.Run()
	if exit := (*exec.ExitError)(nil); !errors.As(err, &exit) || exit.ExitCode() != foundExit {
		if err == nil {
			err = errors.New("it did not find the canary")
		}
		return nil, fmt.Errorf("gitleaks: %w", err)
	}
	if out.over {
		return nil, errors.New("gitleaks found too much")
	}
	return parse(out.buf.String(), canary)
}

func parse(report, canary string) ([]Finding, error) {
	complete := false
	var out []Finding
	for line := range strings.Lines(report) {
		rule, encoded, ok := strings.Cut(strings.TrimSpace(line), " ")
		secret, err := base64.StdEncoding.DecodeString(encoded)
		if !ok || err != nil {
			return nil, errors.New("gitleaks: its report cannot be read")
		}
		x := Finding{rule, string(secret)}
		if strings.Contains(x.secret, canary) {
			complete = true
			continue
		}
		out = append(out, x)
	}
	if !complete {
		return nil, errors.New("gitleaks: it did not find the canary")
	}
	return out, nil
}

// pieces joins the texts as gitleaks needs them. The first line keeps it from taking the input for
// a binary file, which it would not look at.
func pieces(texts [][]byte) *bytes.Buffer {
	var out bytes.Buffer
	out.WriteString("text\n\n")
	for _, text := range texts {
		for {
			out.Write(text[:min(len(text), pieceBytes)])
			out.WriteString("\n\n")
			if len(text) <= pieceBytes {
				break
			}
			text = text[pieceBytes-overlapBytes:]
		}
	}
	return &out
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
