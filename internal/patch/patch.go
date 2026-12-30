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
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/child"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets"
)

const (
	// maxPatches in a series: each one is three processes.
	maxPatches = 100
	// maxContentBytes is what the changed files may have in all, before and after: it is read whole
	// to look for secrets. Also the binary files of a series, as git would hold them in memory.
	maxContentBytes = 10 << 20
	// maxRepoFileBytes is for any file of the repo: git reads whole each one that a patch changes.
	maxRepoFileBytes = 32 << 20
	maxFiles         = 1000
	// Each directory is one more object, for git and for GitHub.
	maxDirectories  = 1000
	maxDepth        = 40
	maxWrittenFiles = 5000
	maxPathBytes    = 1000
	openTimeout     = 2 * time.Minute
	commitTimeout   = 4 * time.Minute
)

// maxWrittenBytes and maxWrittenFiles are what applying a series may leave on the disk: each of its
// commits writes its own copy of every file it changes, also if a later one changes it again.
var maxWrittenBytes int64 = 100 << 20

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

// ErrBranchMoved means that the run's branch has something that the run did not put there. Trying
// again changes nothing.
var ErrBranchMoved = errors.New("the run's branch has another commit")

// ErrPushRefused means that the server does not take the commit, by a rule of its own.
var ErrPushRefused = errors.New("the server refused the push")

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
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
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
	mine, cancel := context.WithTimeout(ctx, commitTimeout)
	defer cancel()
	sha, err := w.makeCommit(mine, series, message, author, at, known)
	switch {
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		err = refuse(TooLarge, "it takes too long to check")
	case errors.Is(err, secrets.ErrTooMany):
		err = refuse(HasSecret, "the filter found too many secrets")
	}
	w.commit = sha
	return sha, err
}

func (w *Workspace) makeCommit(ctx context.Context, series []byte, message string, author Person, at time.Time, known secrets.Known) (string, error) {
	if !personPattern.MatchString(author.Name) || !personPattern.MatchString(author.Email) || strings.TrimSpace(message) == "" {
		return "", errors.New("the commit needs an author and a message")
	}
	index := "GIT_INDEX_FILE=" + filepath.Join(w.dir, "index")
	if err := w.checkRepo(ctx); err != nil {
		return "", err
	}
	if _, err := w.git(ctx, command{args: []string{"read-tree", w.base}, env: []string{index}}); err != nil {
		return "", err
	}
	if err := w.apply(ctx, series, index); err != nil {
		return "", err
	}
	// Before there is a tree: writing one with thousands of directories is slow.
	changes, err := w.check(ctx, index)
	if err != nil {
		return "", err
	}
	if err := w.checkSecrets(ctx, changes, series, message, known); err != nil {
		return "", err
	}
	out, err := w.git(ctx, command{args: []string{"write-tree"}, env: []string{index}})
	if err != nil {
		return "", err
	}
	tree := string(bytes.TrimSpace(out))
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
	return string(bytes.TrimSpace(out)), nil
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
	if commitsIn(series) > maxPatches { // mailsplit would write a file for each one
		return refuse(TooLarge, "it has too many commits")
	}
	// --keep-cr: a file with Windows line ends is changed as it is.
	if _, err := w.git(ctx, command{args: []string{"mailsplit", "--keep-cr", "-o" + mails}, stdin: bytes.NewReader(series)}); err != nil {
		return w.refusal(ctx, err, "it is not a series of commits")
	}
	entries, err := os.ReadDir(mails) // sorted: 0001, 0002…
	if err != nil {
		return err
	}
	filesBefore, bytesBefore, err := w.written()
	if err != nil {
		return err
	}
	message, diff := filepath.Join(w.dir, "message"), filepath.Join(w.dir, "diff")
	binary, files := 0, 0
	for _, entry := range entries {
		mail, err := os.ReadFile(filepath.Join(mails, entry.Name())) // #nosec G304 -- git named it, by its number
		if err != nil {
			return err
		}
		if _, err := w.git(ctx, command{args: []string{"mailinfo", "--no-scissors", "-n", message, diff}, stdin: bytes.NewReader(mail)}); err != nil {
			return w.refusal(ctx, err, "one of its commits cannot be read")
		}
		data, err := os.ReadFile(diff) // #nosec G304 -- our own file
		if err != nil {
			return err
		}
		if hasLongName(data) {
			return refuse(TooLarge, "a file is too deep, or its name too long")
		}
		if files += bytes.Count(data, []byte("\ndiff --git ")); files > maxFiles {
			return refuse(TooLarge, "it changes too many files")
		}
		for _, mode := range modePattern.FindAllSubmatch(data, -1) {
			if !slices.Contains([]string{modeFile, modeExecutable, modeLink, modeSubmodule}, string(mode[1])) {
				return refuse(Forbidden, "it adds something that is not a file")
			}
		}
		size, err := binaryBytes(data)
		if binary += size; err != nil || binary > maxContentBytes {
			return refuse(TooLarge, "its binary files are too large, or cannot be read")
		}
		_, err = w.git(ctx, command{args: []string{"apply", "--cached", "--whitespace=nowarn", "-"}, env: []string{index}, stdin: bytes.NewReader(data)})
		if err != nil {
			return w.refusal(ctx, err, "it does not apply on the commit it was made for")
		}
		filesNow, bytesNow, err := w.written()
		if err != nil {
			return err
		}
		if filesNow-filesBefore > maxWrittenFiles || bytesNow-bytesBefore > maxWrittenBytes {
			return refuse(TooLarge, "its commits write too much")
		}
	}
	return nil
}

// modePattern is where a patch says what a file is. Git takes any mode, and hides a directory from the
// list of changes.
var modePattern = regexp.MustCompile(`(?m)^(?:new|old|new file|deleted file) mode ([^\r\n]*)`)

// commitsIn counts the lines that git could take for the start of a commit: "From", and a time.
func commitsIn(series []byte) int {
	n := 0
	for line := range bytes.Lines(series) {
		if bytes.HasPrefix(line, []byte("From ")) && bytes.IndexByte(line, ':') > 0 {
			n++
		}
	}
	return n
}

// written returns how many files the repo has on the disk, and their size.
func (w *Workspace) written() (files int, size int64, err error) {
	err = filepath.WalkDir(filepath.Join(w.gitDir, "objects"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err == nil {
			files++
			size += info.Size()
		}
		return err
	})
	return files, size, err
}

// hasLongName says whether a line that names a file is too long for any that would be accepted, with
// each byte written as four. Git needs minutes for a name with thousands of directories.
func hasLongName(diff []byte) bool {
	for line := range bytes.SplitSeq(diff, []byte{'\n'}) {
		if len(line) > 8*maxPathBytes+100 &&
			(bytes.HasPrefix(line, []byte("diff --git ")) || bytes.HasPrefix(line, []byte("rename ")) || bytes.HasPrefix(line, []byte("copy "))) {
			return true
		}
	}
	return false
}

// refusal says what an error of git about the series means. Git ends the same way for a bad patch,
// one that takes it over its limits, and a full disk. Only the last one is not the agent's: then
// the repo does not take another object.
func (w *Workspace) refusal(ctx context.Context, err error, detail string) error {
	if _, ok := child.Failed(err); !ok {
		return err
	}
	probe := command{args: []string{"hash-object", "-w", "--stdin"}, stdin: strings.NewReader(rand.Text())}
	if _, broken := w.git(ctx, probe); broken != nil {
		return fmt.Errorf("the workspace does not work: %w", broken)
	}
	return refuse(DoesNotApply, detail)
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
	out, err := w.git(ctx, command{
		args: []string{"push", "--quiet", "--porcelain", "--no-verify", "--no-follow-tags", "--recurse-submodules=no",
			"--force-with-lease=" + ref + ":" + previous, w.remote, w.commit + ":" + ref},
		env: withToken(w.remote, token),
	})
	if code, ok := child.Failed(err); ok && code == 1 { // 128 is the network or the token
		if bytes.Contains(out, []byte("[rejected]")) { // by git, for the lease
			return ErrBranchMoved
		}
		for _, rule := range refusals {
			if bytes.Contains(out, []byte(rule)) {
				return ErrPushRefused
			}
		}
		return errors.New("the server did not take the push") // for now: a lock, or an error of its own
	}
	return err
}

// refusals are how a server says that a rule does not take the commit, and never will.
var refusals = []string{"hook declined", "push declined", "refusing to", "hidden ref"}

// Branch is where a run publishes.
func Branch(runID string) string { return "agent/" + runID }

// checkSecrets looks for them in everything that would be published, and for the run's own values
// in all the series too. What the changed files already had is not the agent's doing.
func (w *Workspace) checkSecrets(ctx context.Context, changes []change, series []byte, message string, known secrets.Known) error {
	before, after, err := w.contents(ctx, changes)
	if err != nil {
		return err
	}
	texts := [][]byte{[]byte(message)}
	for _, c := range changes {
		if keyStorePattern.MatchString(c.path) && c.newMode != modeNone {
			return refuse(HasSecret, "a file is a store of keys")
		}
		texts = append(texts, []byte(c.path))
	}
	received := append(slices.Clone(texts), series)
	for _, f := range after {
		received = append(received, f.data)
	}
	found, err := secrets.FindKnown(known, received...)
	if err != nil {
		return err
	}
	if len(found) > 0 {
		return refuse(HasSecret, "it has something that the run received")
	}
	if found, err = w.filter.Find(ctx, secrets.Known{}, append(texts, withoutSums(after)...)...); err != nil {
		return err
	}
	if len(found) > 0 {
		old, err := w.filter.Find(ctx, secrets.Known{}, withoutSums(before)...)
		if err != nil {
			return err
		}
		found = slices.DeleteFunc(found, func(f secrets.Finding) bool {
			return slices.ContainsFunc(old, f.PartOf)
		})
	}
	if len(found) > 0 {
		return refuse(HasSecret, fmt.Sprintf("the filter found a secret (%s)", found[0].Rule))
	}
	return nil
}

// keyStorePattern is gitleaks' only rule that just looks at the name of a file.
var keyStorePattern = regexp.MustCompile(`(?i)\.(p12|pfx)$`)

var (
	sumFilePattern = regexp.MustCompile(`(^|/)go(\.work)?\.sum$`)
	// sumPattern is a line of go.sum, whose hashes look like keys to gitleaks.
	sumPattern = regexp.MustCompile(`(?m)^(\S+ v\d+\.\d+\.\d+\S* h1:)[A-Za-z0-9+/]{43}=$`)
)

// withoutSums returns what the files have, without the hashes of go.sum and nothing else. gitleaks
// skips go.sum by its name, which would let anything else in it through.
func withoutSums(files []file) [][]byte {
	out := make([][]byte, len(files))
	for i, f := range files {
		if out[i] = f.data; sumFilePattern.MatchString(f.path) {
			out[i] = sumPattern.ReplaceAll(f.data, []byte("$1"))
		}
	}
	return out
}
