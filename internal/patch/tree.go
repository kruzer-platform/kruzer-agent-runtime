package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/visible"
)

// Modes of the entries of a tree.
const (
	modeNone       = "000000"
	modeFile       = "100644"
	modeExecutable = "100755"
	modeLink       = "120000"
	modeSubmodule  = "160000"
)

// change is one path that is not the same in both trees.
type change struct {
	path             string
	oldMode, newMode string
	oldBlob, newBlob string
}

// check refuses an index that differs from the base in something that no agent may change. It looks
// at the files and not at the patch, so it does not matter how the patch got there: a rename is a
// path that went and another that came.
func (w *Workspace) check(ctx context.Context, index string) ([]change, error) {
	out, err := w.git(ctx, command{args: []string{"diff-index", "--cached", "-z", "--raw", "--no-renames", "--no-abbrev", w.base}, env: []string{index}})
	if err != nil {
		return nil, err
	}
	changes, err := parseRaw(out)
	switch {
	case err != nil:
		return nil, err
	case len(changes) == 0:
		return nil, refuse(Empty, "it changes nothing")
	case len(changes) > maxFiles:
		return nil, refuse(TooLarge, "it changes too many files")
	}
	directories := map[string]bool{}
	for _, c := range changes {
		if len(c.path) > maxPathBytes || strings.Count(c.path, "/") > maxDepth {
			return nil, refuse(TooLarge, "a file is too deep, or its name too long")
		}
		for dir := path.Dir(c.path); dir != "." && !directories[dir]; dir = path.Dir(dir) {
			directories[dir] = true
		}
	}
	if len(directories) > maxDirectories {
		return nil, refuse(TooLarge, "it changes too many directories")
	}
	links, err := w.links(ctx, index)
	if err != nil {
		return nil, err
	}
	for _, c := range changes {
		if err := w.checkChange(ctx, c, links); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

func (w *Workspace) checkChange(ctx context.Context, c change, links map[string]bool) error {
	switch {
	case ciPath(c.path):
		return refuse(Forbidden, "it changes .github/workflows or .github/actions")
	case strings.EqualFold(c.path, ".gitmodules"):
		return refuse(Forbidden, "it changes the submodules")
	case !utf8.ValidString(c.path) || strings.ContainsFunc(c.path, func(r rune) bool { return !visible.Rune(r) }):
		return refuse(Forbidden, "a file's name has characters that cannot be shown")
	}
	switch c.newMode {
	case modeNone, modeFile, modeExecutable:
		return nil
	case modeLink:
		target, err := w.git(ctx, command{args: []string{"cat-file", "blob", c.newBlob}})
		if err != nil {
			return err
		}
		if !linkStays(c.path, string(target), links) {
			return refuse(Forbidden, "a symbolic link leaves the repo, or goes to .github/workflows")
		}
		return nil
	}
	return refuse(Forbidden, "it adds something that is not a file")
}

// ciPath says whether a path is .github/workflows, is inside it, or takes the place of .github. The
// same for .github/actions, which the workflows run. In any case: a disk that does not tell them
// apart would.
func ciPath(p string) bool {
	parts := strings.Split(p, "/")
	return strings.EqualFold(parts[0], ".github") &&
		(len(parts) == 1 || strings.EqualFold(parts[1], "workflows") || strings.EqualFold(parts[1], "actions"))
}

// linkStays says whether a link ends inside the repo. ".." may only go first, where it means the
// link's own directory: after a name, that name could be another link. So every link that a patch
// adds goes from a real directory of the repo down to a name in it, and not through another link.
func linkStays(link, target string, links map[string]bool) bool {
	if target == "" || strings.HasPrefix(target, "/") || strings.ContainsAny(target, "\\\x00") {
		return false
	}
	named := false
	for part := range strings.SplitSeq(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if named {
				return false
			}
		default:
			if strings.EqualFold(part, ".git") {
				return false
			}
			named = true
		}
	}
	p := path.Join(path.Dir(link), target)
	if p == ".." || strings.HasPrefix(p, "../") || ciPath(p) {
		return false
	}
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		if links[strings.ToLower(dir)] {
			return false
		}
	}
	return true
}

// checkRepo refuses a repo with a file so large that git would not fit in memory with it.
func (w *Workspace) checkRepo(ctx context.Context) error {
	out, err := w.git(ctx, command{args: []string{"ls-tree", "-r", "-z", "--full-tree", "--format=%(objectsize)", w.base}})
	if err != nil {
		return err
	}
	for size := range strings.SplitSeq(string(out), "\x00") {
		if n, err := strconv.Atoi(size); err == nil && n > maxRepoFileBytes { // a submodule has no size
			return refuse(TooLarge, "the repo has a file that is too large")
		}
	}
	return nil
}

// links returns every link of the repo as the series leaves it, and refuses a repo whose workflows
// are links: there, a change to any other file could be a change to a workflow.
func (w *Workspace) links(ctx context.Context, index string) (map[string]bool, error) {
	out, err := w.git(ctx, command{args: []string{"ls-files", "--stage", "-z"}, env: []string{index}})
	if err != nil {
		return nil, err
	}
	links := map[string]bool{}
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		meta, name, _ := strings.Cut(entry, "\t")
		mode, _, _ := strings.Cut(meta, " ")
		if mode == modeLink {
			links[strings.ToLower(name)] = true
		}
		if ciPath(name) && mode != modeFile && mode != modeExecutable {
			return nil, refuse(Forbidden, "the repo's workflows are links")
		}
	}
	return links, nil
}

// parseRaw reads git diff-index -z --raw: ":old new old-blob new-blob status", NUL, the path, NUL.
func parseRaw(out []byte) ([]change, error) {
	if len(out) == 0 {
		return nil, nil
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(fields)%2 != 0 {
		return nil, errors.New("git diff-index: its output cannot be read")
	}
	changes := make([]change, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(meta) != 5 {
			return nil, errors.New("git diff-index: its output cannot be read")
		}
		changes = append(changes, change{fields[i+1], meta[0], meta[1], meta[2], meta[3]})
	}
	return changes, nil
}

type file struct {
	path string
	data []byte
}

// contents reads the changed files as they were and as they are now.
func (w *Workspace) contents(ctx context.Context, changes []change) (before, after []file, err error) {
	var ids strings.Builder
	type entry struct {
		path string
		now  bool
	}
	var entries []entry
	add := func(path, mode, blob string, now bool) {
		if mode == modeFile || mode == modeExecutable || mode == modeLink {
			ids.WriteString(blob + "\n")
			entries = append(entries, entry{path, now})
		}
	}
	for _, c := range changes {
		add(c.path, c.oldMode, c.oldBlob, false)
		add(c.path, c.newMode, c.newBlob, true)
	}
	// The sizes first: reading them costs nothing.
	sizes, err := w.git(ctx, command{args: []string{"cat-file", "--batch-check=%(objectsize)"}, stdin: strings.NewReader(ids.String())})
	if err != nil {
		return nil, nil, err
	}
	total := 0
	for size := range strings.FieldsSeq(string(sizes)) {
		n, err := strconv.Atoi(size)
		if err != nil {
			return nil, nil, errors.New("git cat-file: a blob is missing")
		}
		if total += n; total > maxContentBytes {
			return nil, nil, refuse(TooLarge, "the files it changes are too large")
		}
	}
	out, err := w.git(ctx, command{args: []string{"cat-file", "--batch=%(objectsize)"}, stdin: strings.NewReader(ids.String())})
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		head, rest, ok := bytes.Cut(out, []byte{'\n'})
		n, err := strconv.Atoi(string(head))
		if !ok || err != nil || len(rest) < n+1 {
			return nil, nil, fmt.Errorf("git cat-file: its output cannot be read")
		}
		if e.now {
			after = append(after, file{e.path, rest[:n]})
		} else {
			before = append(before, file{e.path, rest[:n]})
		}
		out = rest[n+1:]
	}
	return before, after, nil
}
