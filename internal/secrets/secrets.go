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
	_ "embed" // gitleaks.version
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/child"
)

// GitleaksVersion is the one of the runtime's image, and of the tests.
//
//go:embed gitleaks.version
var GitleaksVersion string

// RuleKnown is the rule of a finding that is one of the values in Known.
const RuleKnown = "known-value"

const (
	// minKnownChars is the shortest value that Known takes: a shorter one would be found in any
	// text, and an empty one means that whoever asks could not read it.
	minKnownChars = 16
	// gitleaks reads its input in blocks, and adds to each one at most 25,000 bytes until it finds
	// an empty line. With shorter pieces, without empty lines but the one after each, none is ever cut.
	// They overlap, so that what the end of a piece cuts is whole in the next one.
	pieceBytes   = 22_000
	overlapBytes = 6_000
	// foundExit is what gitleaks answers when it found something. 1 is any error of its own.
	foundExit   = 42
	batchBytes  = 1 << 20
	maxFindings = 10_000
	scanTimeout = 2 * time.Minute
	maxOutput   = 16 << 20
)

var limits = child.Limits{Memory: 256, Seconds: 60}

// ErrTooMany means that there are more secrets than anybody would list.
var ErrTooMany = errors.New("too many secrets")

// ErrFailed means that the filter did not work: the texts were not looked at whole.
var ErrFailed = errors.New("the filter for secrets failed")

var errCanary = errors.New("it did not find the canary")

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

// Secret returns the value, to compare it. Never log it. The text may not have it like this: it could
// be encoded there, or have empty lines inside.
func (f Finding) Secret() string { return f.secret }

// PartOf says whether x already had this secret. The filter can also find a part of a long one, so
// a part counts.
func (f Finding) PartOf(x Finding) bool {
	return f.Rule == x.Rule && strings.Contains(x.secret, f.secret)
}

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
		configFile:   config,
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

// config has gitleaks' own rules. Some of them are only for files with a certain name, and the
// filter gives it no names: here they are for any text.
const config = `[extend]
useDefault = true
[[rules]]
id = "freemius-secret-key"
path = ".*"
[[rules]]
id = "hashicorp-tf-password"
path = ".*"
[[rules]]
id = "kubernetes-secret-yaml"
path = ".*"
[[rules]]
id = "nuget-config-password"
path = ".*"
`

const (
	configFile = "gitleaks.toml"
	// Its JSON report repeats the whole line of each finding, and a text can be a single line.
	templateFile = "gitleaks.tmpl"
)

// Find returns every secret in the texts, once. An error means that they were not looked at whole,
// and so that they must not be published.
func (f *Filter) Find(ctx context.Context, known Known, texts ...[]byte) ([]Finding, error) {
	found, err := FindKnown(known, texts...)
	if err != nil {
		return nil, err
	}
	byRule, err := f.gitleaks(ctx, texts)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFailed, err)
	}
	return append(found, byRule...), nil
}

// FindKnown returns only the known values that are in the texts.
func FindKnown(known Known, texts ...[]byte) ([]Finding, error) {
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
	out := [][]byte{raw, bytes.Join(bytes.Fields(raw), nil), []byte(lower), []byte(strings.ToUpper(lower))}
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

// keyBody is a line of a private key.
var keyBody = regexp.MustCompile(`[A-Za-z0-9+/]{50}`)

// gitleaks returns what its rules find, looking at a part of the texts at a time: its memory grows
// with what it finds.
func (f *Filter) gitleaks(ctx context.Context, texts [][]byte) ([]Finding, error) {
	var out []Finding
	seen := map[Finding]bool{}
	batch := new(bytes.Buffer)
	// A private key that the end of a piece cuts must not go on in the next piece: this ends it.
	mark := rand.Text()
	end := "\n\ntext\n\n" + mark + " KEY-----\n\ntext\n\n"
	scan := func() error {
		found, err := f.scan(ctx, batch.Bytes())
		batch.Reset()
		for _, x := range found {
			secret, _, cut := strings.Cut(x.secret, "\n\ntext\n\n"+mark)
			if cut && !keyBody.MatchString(secret) {
				continue // code that names the start of a key, and the mark as its end
			}
			x.secret = secret
			if !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
		if err == nil && len(out) > maxFindings {
			err = ErrTooMany
		}
		return err
	}
	for piece := range pieces(withoutEmptyLines(texts)) {
		if batch.Len()+len(piece) > batchBytes {
			if err := scan(); err != nil {
				return nil, err
			}
		}
		batch.Write(piece)
		batch.WriteString(end)
	}
	err := scan()
	return out, err
}

// scan runs gitleaks once. A secret made for this call goes last: if it is not in the answer,
// gitleaks did not read everything.
func (f *Filter) scan(ctx context.Context, batch []byte) ([]Finding, error) {
	canary := "ghs_" + (rand.Text() + rand.Text())[:36]
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	cmd := child.Command(ctx, limits, f.bin, "stdin",
		"--config", filepath.Join(f.dir, configFile),
		"--report-format", "template", "--report-template", filepath.Join(f.dir, templateFile), "--report-path", "-",
		"--gitleaks-ignore-path", f.dir, "--ignore-gitleaks-allow", // no text says what to ignore
		"--exit-code", fmt.Sprint(foundExit), "--no-banner", "--no-color", "--log-level", "error")
	cmd.Dir = f.dir
	cmd.Env = []string{"HOME=" + f.dir, "TMPDIR=" + f.dir, "GOMEMLIMIT=100MiB", "GOMAXPROCS=2"}
	cmd.Stdin = io.MultiReader(strings.NewReader(padding), bytes.NewReader(batch), strings.NewReader(canary))
	// Its messages, on stderr, could quote the text: dropped.
	report, err := child.Output(ctx, cmd, maxOutput)
	if code, failed := child.Failed(err); !failed || code != foundExit {
		if err == nil {
			err = errCanary
		}
		return nil, fmt.Errorf("gitleaks: %w", err)
	}
	return parse(string(report), canary)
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
		return nil, fmt.Errorf("gitleaks: %w", errCanary)
	}
	return out, nil
}

// emptyLines are where gitleaks may cut its input, and a private key can have one inside.
var emptyLines = regexp.MustCompile(`\n\s*\n`)

func withoutEmptyLines(texts [][]byte) [][]byte {
	out := make([][]byte, len(texts))
	for i, text := range texts {
		out[i] = emptyLines.ReplaceAll(text, []byte("\n"))
	}
	return out
}

// pieces cuts the texts as gitleaks needs them.
func pieces(texts [][]byte) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for _, text := range texts {
			for len(text) > pieceBytes {
				if !yield(text[:pieceBytes]) {
					return
				}
				text = text[pieceBytes-overlapBytes:]
			}
			if !yield(text) {
				return
			}
		}
	}
}

// padding goes first: gitleaks takes its input for a binary file, and does not look at it, if it
// has a certain mark at the start or up to 32 KiB later.
var padding = strings.Repeat("text\n\n", 40<<10/6)
