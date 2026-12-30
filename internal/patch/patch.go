// Package patch turns what a sandbox sent into one commit, and pushes it to the run's branch
// (phase 2 plan, D4 and D22).
//
// The series comes from a model that reads untrusted text. It is applied to an index, in a repo
// without a working tree, so nothing of the repo or of the patch runs or is written as a file. What
// counts is the tree it leaves: that is what is checked, and all that is published. Its own commits
// are not, so nothing can hide in one that a later one undoes.
package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets"
)

const (
	// maxPatches in a series: each one is three processes.
	maxPatches = 100
	// maxBinaryBytes is what all the binary files of a series may have once uncompressed: a small
	// patch can say that it has gigabytes, and git would take that memory.
	maxBinaryBytes = 4 << 20
	// maxContentBytes is what the changed files may have in all, before and after: it is read whole
	// to look for secrets.
	maxContentBytes = 10 << 20
	maxFiles        = 1000
)

// Reason says why a patch was refused. None of them quotes the patch.
type Reason string

// The reasons.
const (
	DoesNotApply Reason = "patch_does_not_apply"
	Empty        Reason = "patch_empty"
	Forbidden    Reason = "patch_forbidden" // a path, a link or a kind of file that no agent may change
	TooLarge     Reason = "patch_too_large"
	HasSecret    Reason = "patch_secret"
)

// Refused is a patch that must not be published. Trying again changes nothing.
type Refused struct {
	Reason Reason
	// Detail is the runtime's own text.
	Detail string
}

func (r *Refused) Error() string { return string(r.Reason) + ": " + r.Detail }

func refuse(reason Reason, detail string) error { return &Refused{reason, detail} }

// Person signs the commits.
type Person struct{ Name, Email string }

// Workspace is a repo with one commit in it, in a directory of its own.
type Workspace struct {
	bin, dir, gitDir string
	remote, scheme   string
	base             string
	filter           *secrets.Filter
	commit           string // the last one that Commit made
}

var (
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	runPattern    = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	personPattern = regexp.MustCompile(`^[^<>\x00-\x1f]+$`)
)

// Open fetches the commit base of remote into dir, an empty directory that the caller deletes. The
// token reads the repo; it is empty for a public one.
func Open(ctx context.Context, dir, remote, token, base string, filter *secrets.Filter) (*Workspace, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return nil, err
	}
	scheme, err := schemeOf(remote)
	if err != nil {
		return nil, err
	}
	if !commitPattern.MatchString(base) {
		return nil, errors.New("the base is not a commit")
	}
	if filter == nil {
		return nil, errors.New("there is no filter for secrets")
	}
	w := &Workspace{bin: bin, dir: dir, gitDir: filepath.Join(dir, "repo.git"), remote: remote, scheme: scheme, base: base, filter: filter}
	if _, err := w.git(ctx, command{args: []string{"init", "--quiet", "--bare", "--template=", w.gitDir}}); err != nil {
		return nil, err
	}
	// By its SHA: the branch could have moved. Without its history, which a push does not need.
	_, err = w.git(ctx, command{
		args: []string{"fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", remote, base},
		env:  withToken(remote, token),
	})
	return w, err
}

// Commit applies the series on the base, checks what it leaves and makes one commit of it. The
// same arguments always give the same commit, so doing it again after a restart is harmless.
// message is published too, and so goes through the filter; known is what the run received.
func (w *Workspace) Commit(ctx context.Context, series []byte, message string, author Person, at time.Time, known secrets.Known) (string, error) {
	w.commit = ""
	if !personPattern.MatchString(author.Name) || !personPattern.MatchString(author.Email) || strings.TrimSpace(message) == "" {
		return "", errors.New("the commit needs an author and a message")
	}
	index := "GIT_INDEX_FILE=" + filepath.Join(w.dir, "index")
	if _, err := w.git(ctx, command{args: []string{"read-tree", w.base}, env: []string{index}}); err != nil {
		return "", err
	}
	if err := w.apply(ctx, series, index); err != nil {
		return "", err
	}
	out, err := w.git(ctx, command{args: []string{"write-tree"}, env: []string{index}})
	if err != nil {
		return "", err
	}
	tree := string(bytes.TrimSpace(out))
	changes, err := w.check(ctx, tree)
	if err != nil {
		return "", err
	}
	if err := w.checkSecrets(ctx, changes, series, message, known); err != nil {
		return "", err
	}
	date := strconv.FormatInt(at.Unix(), 10) + " +0000"
	out, err = w.git(ctx, command{
		args: []string{"commit-tree", tree, "-p", w.base, "-F", "-"},
		env: []string{
			"GIT_AUTHOR_NAME=" + author.Name, "GIT_AUTHOR_EMAIL=" + author.Email, "GIT_AUTHOR_DATE=" + date,
			"GIT_COMMITTER_NAME=" + author.Name, "GIT_COMMITTER_EMAIL=" + author.Email, "GIT_COMMITTER_DATE=" + date,
		},
		stdin: strings.NewReader(message),
	})
	if err != nil {
		return "", err
	}
	w.commit = string(bytes.TrimSpace(out))
	return w.commit, nil
}

// apply leaves in the index what the series does, one patch after the other as git am does.
func (w *Workspace) apply(ctx context.Context, series []byte, index string) error {
	mails := filepath.Join(w.dir, "mails")
	if err := os.RemoveAll(mails); err != nil {
		return err
	}
	if err := os.Mkdir(mails, 0o700); err != nil {
		return err
	}
	if bytes.Count(series, []byte("\nFrom ")) > maxPatches {
		return refuse(TooLarge, "it has too many commits")
	}
	// --keep-cr: a file with Windows line ends is changed as it is.
	if _, err := w.git(ctx, command{args: []string{"mailsplit", "--keep-cr", "-o" + mails}, stdin: bytes.NewReader(series)}); err != nil {
		if exited(err) {
			return refuse(DoesNotApply, "it is not a series of commits")
		}
		return err
	}
	entries, err := os.ReadDir(mails) // sorted: 0001, 0002…
	if err != nil {
		return err
	}
	message, diff := filepath.Join(w.dir, "message"), filepath.Join(w.dir, "diff")
	binary := 0
	for _, entry := range entries {
		mail, err := os.ReadFile(filepath.Join(mails, entry.Name())) // #nosec G304 -- git named it, by its number
		if err != nil {
			return err
		}
		if _, err := w.git(ctx, command{args: []string{"mailinfo", "--no-scissors", "-n", message, diff}, stdin: bytes.NewReader(mail)}); err != nil {
			if exited(err) {
				return refuse(DoesNotApply, "one of its commits cannot be read")
			}
			return err
		}
		data, err := os.ReadFile(diff) // #nosec G304 -- our own file
		if err != nil {
			return err
		}
		if binary, err = countBinary(data, binary); err != nil {
			return err
		}
		_, err = w.git(ctx, command{args: []string{"apply", "--cached", "--whitespace=nowarn", "-"}, env: []string{index}, stdin: bytes.NewReader(data)})
		if exited(err) {
			return refuse(DoesNotApply, "it does not apply on the commit it was made for")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

var binaryPattern = regexp.MustCompile(`(?m)^(literal|delta) .*$`)

// countBinary adds up the size of the binary files, as git reads it before it takes the memory. A
// delta does not say how large its result is, so it is refused: an agent can add a binary file, or
// replace it with one that git does not write as a delta.
func countBinary(diff []byte, total int) (int, error) {
	for _, line := range binaryPattern.FindAll(diff, -1) {
		size, ok := strings.CutPrefix(string(line), "literal ")
		if !ok {
			return 0, refuse(TooLarge, "it changes part of a binary file")
		}
		n, err := strconv.ParseUint(size, 10, 31)
		if err != nil || total+int(n) > maxBinaryBytes { // #nosec G115 -- 31 bits
			return 0, refuse(TooLarge, "its binary files are too large")
		}
		total += int(n) // #nosec G115 -- 31 bits
	}
	return total, nil
}

// Push publishes the last commit in the run's own branch, and in no other. previous is what the
// branch has now, the base in a fix round, or empty if it must not exist. A branch that already
// has this commit is not an error; one with anything else is, and nothing is overwritten.
func (w *Workspace) Push(ctx context.Context, token, runID, previous string) error {
	switch {
	case w.commit == "":
		return errors.New("there is no commit to push")
	case !runPattern.MatchString(runID):
		return errors.New("the run's id is not a UUID")
	case previous != "" && previous != w.base:
		return errors.New("the commit does not follow from what the branch has")
	}
	ref := "refs/heads/" + Branch(runID)
	_, err := w.git(ctx, command{
		args: []string{"push", "--quiet", "--no-verify", "--no-follow-tags", "--recurse-submodules=no",
			"--force-with-lease=" + ref + ":" + previous, w.remote, w.commit + ":" + ref},
		env: withToken(w.remote, token),
	})
	return err
}

// Branch is where a run publishes.
func Branch(runID string) string { return "agent/" + runID }

// checkSecrets looks for them in everything that would be published, and for the run's own values
// in all the series too. What the changed files already had is not the agent's doing.
func (w *Workspace) checkSecrets(ctx context.Context, changes []change, series []byte, message string, known secrets.Known) error {
	before, after, err := w.contents(ctx, changes)
	if err != nil {
		return err
	}
	for _, c := range changes {
		after = append(after, []byte(c.path))
	}
	found, err := w.filter.Find(ctx, known, append(after, []byte(message))...)
	if err != nil {
		return err
	}
	if len(found) > 0 {
		old, err := w.filter.Find(ctx, secrets.Known{}, before...)
		if err != nil {
			return err
		}
		found = slices.DeleteFunc(found, func(f secrets.Finding) bool {
			return f.Rule != secrets.RuleKnown && slices.Contains(old, f)
		})
	}
	if len(found) == 0 && (len(known.Values) > 0 || len(known.TokenHashes) > 0) {
		all, err := w.filter.Find(ctx, known, series)
		if err != nil {
			return err
		}
		found = slices.DeleteFunc(all, func(f secrets.Finding) bool { return f.Rule != secrets.RuleKnown })
	}
	if len(found) > 0 {
		return refuse(HasSecret, fmt.Sprintf("the filter found a secret (%s)", found[0].Rule))
	}
	return nil
}
