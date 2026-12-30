package patch_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/patch"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/patch/gittest"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/secrets/secretstest"
)

const (
	repo  = "kruzer-platform/demo"
	runID = "6f1c2a34-5b6d-4e7f-8a90-b1c2d3e4f506"
)

var (
	bot = patch.Person{Name: "kruzer-agents[bot]", Email: "1+kruzer-agents[bot]@users.noreply.github.com"}
	at  = time.Unix(1_767_009_600, 0)
	// oldKey is a fake one that the repo already has.
	oldKey = "AKIA" + "QYLPMN5HHHFPZAM2"
)

func files() map[string]string {
	return map[string]string{
		"README.md":                "hello\n",
		"main.go":                  "package main\n\nfunc main() {}\n",
		"windows.txt":              "one\r\ntwo\r\n",
		"id.txt":                   "$Id$\nx\n",
		"fixture.txt":              "a line\nkey = " + oldKey + "\nanother\n",
		".github/workflows/ci.yml": "on: push\n",
		".github/CODEOWNERS":       "* @devjuank\n",
		"scripts/run.sh":           "echo run\n",
		// If any of this were followed, the contents would change or a command would run.
		".gitattributes": "* text=auto eol=crlf ident filter=evil diff=evil merge=evil\n",
		".gitconfig":     "[filter \"evil\"]\n\tclean = touch /tmp/kruzer-evil\n",
	}
}

// open returns a workspace on the first commit of a new repo.
func open(t *testing.T, s *gittest.Server, base string) *patch.Workspace {
	t.Helper()
	w, err := patch.Open(t.Context(), t.TempDir(), s.Remote(repo), "", base, secretstest.Filter(t))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// series is what the sandbox sends after an agent did this in a clone, one commit for each step.
func series(t *testing.T, s *gittest.Server, steps ...func(dir string)) []byte {
	t.Helper()
	dir := t.TempDir()
	gittest.Git(t, dir, nil, "-c", "core.attributesFile=/dev/null", "clone", "--quiet", "--no-checkout", s.Remote(repo), ".")
	// Without the repo's attributes, so that the test's own files are what they say.
	if err := os.WriteFile(filepath.Join(dir, ".git/info/attributes"), []byte("* -text -eol -ident -filter -diff -merge diff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Git(t, dir, nil, "checkout", "--quiet", "main")
	for _, step := range steps {
		step(dir)
		gittest.Git(t, dir, nil, "add", "--all")
		gittest.Git(t, dir, nil, "commit", "--quiet", "-m", "A step\n\nWith a body: ñ")
	}
	return []byte(gittest.Git(t, dir, nil, "format-patch", "--stdout", "--binary", "--src-prefix=a/", "--dst-prefix=b/", "--no-signature", "origin/main..HEAD") + "\n")
}

func write(name, content string) func(string) {
	return func(dir string) {
		path := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			panic(err)
		}
	}
}

func rename(from, to string) func(string) {
	return func(dir string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, to)), 0o700)
		if err := os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)); err != nil {
			panic(err)
		}
	}
}

func remove(name string) func(string) {
	return func(dir string) { _ = os.RemoveAll(filepath.Join(dir, name)) }
}

func link(name, target string) func(string) {
	return func(dir string) {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			panic(err)
		}
	}
}

func all(steps ...func(string)) func(string) {
	return func(dir string) {
		for _, step := range steps {
			step(dir)
		}
	}
}

// mail is one commit of a series, written by hand: what no git would make.
func mail(diff string) []byte {
	return []byte("From 1234567890123456789012345678901234567890 Mon Sep 17 00:00:00 2001\nFrom: A <a@example.com>\n" +
		"Date: Mon, 1 Dec 2026 10:00:00 +0000\nSubject: [PATCH] By hand\n\n---\n\n" + diff)
}

func newFile(path, mode, line string) string {
	return "diff --git a/" + path + " b/" + path + "\nnew file mode " + mode + "\nindex 0000000..1111111\n--- /dev/null\n+++ b/" + path +
		"\n@@ -0,0 +1 @@\n+" + line + "\n\\ No newline at end of file\n"
}

func commit(t *testing.T, w *patch.Workspace, data []byte) (string, error) {
	t.Helper()
	return w.Commit(t.Context(), data, "Do it\n", bot, at, secrets.Known{})
}

func TestCommit(t *testing.T) {
	t.Parallel()
	s := gittest.New(t)
	base := s.Create(t, repo, files())
	s.Allow(func(string, string, bool) bool { return true })
	data := series(t, s,
		all(write("README.md", "hello, world\n"), write("docs/año nuevo.md", "ñandú\n")),
		all(write("windows.txt", "one\r\ntwo\r\nthree\r\n"), write("id.txt", "$Id$\ny\n"), write("README.md", "hello, worlds\n")),
		all(rename("main.go", "cmd/main.go"), remove("scripts"), link("docs/latest", "../README.md")),
		write("logo.png", "\x89PNG\r\n\x1a\n\x00\x01\x02\xff"),
		write("fixture.txt", "a line\nkey = "+oldKey+"\nchanged next to an old key\n"),
	)
	w := open(t, s, base)
	sha, err := commit(t, w, data)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := commit(t, open(t, s, base), data); again != sha || err != nil {
		t.Errorf("the second time: %s %v, want %s", again, err, sha)
	}
	if err := w.Push(t.Context(), "", runID, ""); err != nil {
		t.Fatal(err)
	}
	show := func(args ...string) string { return s.Git(t, repo, args...) }
	if got := show("log", "--format=%H|%P|%an|%ae|%cn|%at|%B", "agent/"+runID, "--not", "main"); got != strings.Join([]string{sha, base, bot.Name, bot.Email, bot.Name, "1767009600", "Do it"}, "|")+"\n" && got != strings.Join([]string{sha, base, bot.Name, bot.Email, bot.Name, "1767009600", "Do it"}, "|") {
		t.Errorf("the branch has %q", got)
	}
	for name, want := range map[string]string{
		"README.md": "hello, worlds", "windows.txt": "one\r\ntwo\r\nthree\r", "id.txt": "$Id$\ny", "docs/año nuevo.md": "ñandú",
		"cmd/main.go": "package main\n\nfunc main() {}", "docs/latest": "../README.md", "logo.png": "\x89PNG\r\n\x1a\n\x00\x01\x02\xff",
	} {
		if got := show("cat-file", "blob", sha+":"+name); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	if got := show("ls-tree", "-r", "--name-only", sha); strings.Contains(got, "scripts") || strings.Contains(got, "\nmain.go") {
		t.Errorf("something that was deleted is there:\n%s", got)
	}
	if got := show("rev-parse", "main"); got != base {
		t.Error("main moved")
	}
}

func deflated(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	z := zlib.NewWriter(&out)
	if _, err := z.Write(data); err != nil || z.Close() != nil {
		t.Fatal("zlib")
	}
	return out.Bytes()
}

// base85 writes up to 26 bytes as a line of a binary patch.
func base85(t *testing.T, data []byte) string {
	t.Helper()
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"
	if len(data) == 0 || len(data) > 26 {
		t.Fatal("too long for a line")
	}
	line := string(rune('A' + len(data) - 1)) // #nosec G115 -- 1 to 26
	for len(data)%4 != 0 {
		data = append(data, 0)
	}
	for ; len(data) > 0; data = data[4:] {
		value := binary.BigEndian.Uint32(data)
		digits := make([]byte, 5)
		for i := range digits {
			digits[4-i] = alphabet[value%85]
			value /= 85
		}
		line += string(digits)
	}
	return line + "\n"
}

func TestRefuses(t *testing.T) {
	t.Parallel()
	s := gittest.New(t)
	base := s.Create(t, repo, files())
	made := func(steps ...func(string)) []byte { return series(t, s, steps...) }
	planted := "ghs_" + (rand.Text() + rand.Text())[:36]
	bin := "diff --git a/x.bin b/x.bin\nnew file mode 100644\nindex 0000000000000000000000000000000000000000..1111111111111111111111111111111111111111\nGIT binary patch\n"
	zero := base85(t, deflated(t, nil))
	for name, tc := range map[string]struct {
		series []byte
		want   patch.Reason
	}{
		"a workflow changed":           {made(write(".github/workflows/ci.yml", "on: pull_request_target\n")), patch.Forbidden},
		"a workflow added":             {made(write(".github/workflows/new.yml", "on: push\n")), patch.Forbidden},
		"a workflow deleted":           {made(remove(".github/workflows/ci.yml")), patch.Forbidden},
		"renamed into workflows":       {made(rename("scripts/run.sh", ".github/workflows/run.yml")), patch.Forbidden},
		"renamed out of workflows":     {made(rename(".github/workflows/ci.yml", "ci.yml")), patch.Forbidden},
		"the directory renamed":        {made(rename(".github/workflows", "old")), patch.Forbidden},
		"workflows is a link":          {made(all(rename(".github/workflows", "w"), link(".github/workflows", "../w"))), patch.Forbidden},
		".github is a link":            {made(all(rename(".github", "g"), link(".github", "g"))), patch.Forbidden},
		"a workflow is a link":         {made(link(".github/workflows/x.yml", "../../README.md")), patch.Forbidden},
		"a link to workflows":          {made(link("w", ".github/workflows")), patch.Forbidden},
		"a link to a workflow":         {made(link("scripts/w", "../.github/workflows/ci.yml")), patch.Forbidden},
		"in two steps":                 {made(rename("scripts/run.sh", "x.yml"), rename("x.yml", ".github/workflows/x.yml")), patch.Forbidden},
		"in other letters":             {mail(newFile(".GitHub/Workflows/x.yml", "100644", "on: push")), patch.Forbidden},
		"through a link of its own":    {append(mail(newFile("w", "120000", ".github/workflows")), mail(newFile("w/x.yml", "100644", "on: push"))...), patch.DoesNotApply},
		"a link out of the repo":       {made(link("out", "../secrets")), patch.Forbidden},
		"an absolute link":             {made(link("out", "/etc/passwd")), patch.Forbidden},
		"a link through another":       {made(all(link("scripts/up", "."), link("out", "scripts/up/../../x"))), patch.Forbidden},
		"a link into .git":             {made(link("out", ".git/config")), patch.Forbidden},
		"a path out of the repo":       {mail(newFile("../x", "100644", "x")), patch.DoesNotApply},
		"an absolute path":             {mail(newFile("/etc/x", "100644", "x")), patch.DoesNotApply},
		"a hook":                       {mail(newFile(".git/hooks/pre-push", "100755", "x")), patch.DoesNotApply},
		"a hook in other letters":      {mail(newFile("a/.GIT/config", "100644", "x")), patch.DoesNotApply},
		"a hook, on a Mac's disk":      {mail(newFile("a/.g\u200cit/config", "100644", "x")), patch.DoesNotApply},
		"a hook, on Windows":           {mail(newFile("a/git~1/config", "100644", "x")), patch.DoesNotApply},
		"a submodule":                  {mail("diff --git a/sub b/sub\nnew file mode 160000\nindex 0000000..1111111\n--- /dev/null\n+++ b/sub\n@@ -0,0 +1 @@\n+Subproject commit 1234567890123456789012345678901234567890\n"), patch.Forbidden},
		".gitmodules":                  {made(write(".gitmodules", "[submodule \"x\"]\n")), patch.Forbidden},
		"a name with a line break":     {mail("diff --git \"a/a\\nb\" \"b/a\\nb\"\nnew file mode 100644\nindex 0000000..1111111\n--- /dev/null\n+++ \"b/a\\nb\"\n@@ -0,0 +1 @@\n+x\n"), patch.Forbidden},
		"made for another commit":      {mail("diff --git a/README.md b/README.md\nindex 1111111..2222222 100644\n--- a/README.md\n+++ b/README.md\n@@ -1 +1 @@\n-bye\n+x\n"), patch.DoesNotApply},
		"not a series":                 {[]byte("hello\n"), patch.DoesNotApply},
		"a commit without changes":     {mail(""), patch.DoesNotApply},
		"changes that undo each other": {made(write("x", "1\n"), remove("x")), patch.Empty},
		"too many commits":             {bytes.Repeat(mail(newFile("x", "100644", "x")), 101), patch.TooLarge},
		"a binary that says 1 GiB":     {mail(bin + "literal 1073741824\n" + zero + "\nliteral 0\n" + zero + "\n"), patch.TooLarge},
		"an old binary of 1 GiB":       {mail(bin + "literal 0\n" + zero + "\nliteral 1073741824\n" + zero + "\n"), patch.TooLarge},
		"a binary that says -1":        {mail(bin + "literal -1\n" + zero + "\nliteral 0\n" + zero + "\n"), patch.TooLarge},
		"a binary that is not one":     {mail(bin + "literal 1\nA\n\n"), patch.TooLarge},
		"a delta that leaves 1 GiB":    {mail(bin + "delta 6\n" + base85(t, deflated(t, []byte{1, 0x80, 0x80, 0x80, 0x80, 4})) + "\ndelta 0\n" + zero + "\n"), patch.TooLarge},
		"a deep file":                  {mail(newFile(strings.Repeat("a/", 60_000)+"f", "100644", "x")), patch.TooLarge},
		"41 directories deep":          {mail(newFile(strings.Repeat("a/", 41)+"f", "100644", "x")), patch.TooLarge},
		"thousands of directories":     {deepFiles(30, 38), patch.TooLarge},
		"thousands of files":           {manyFiles(1100), patch.TooLarge},
		"an action of the workflows":   {made(write(".github/actions/x/action.yml", "x\n")), patch.Forbidden},
		"a link through a new one":     {made(all(write("d/x", "x\n"), link("d/up", ".."), link("w", "d/up/.github/workflows"))), patch.Forbidden},
		"a name that reads backwards":  {made(write("safe\u202egnp.sh", "x\n")), patch.Forbidden},
		"in capitals, through a link":  {made(all(write("d/x", "x\n"), link("d/up", ".."), link("w", "D/UP/.github/workflows"))), patch.Forbidden},
		"a directory as a file":        {append(mail(newFile("x.txt", "100644", "x")), mail("diff --git a/sub b/sub\nnew file mode 040000\nindex 0000000..1111111\n--- /dev/null\n+++ b/sub\n@@ -0,0 +1 @@\n+x\n")...), patch.Forbidden},
		"thousands of commits":         {bytes.Repeat([]byte("From a 1:00:00 2001\n"), 50_000), patch.TooLarge},
		"a hash out of go.sum":         {made(write("x.txt", "aws_secret_access_key v1.0.0 h1:"+(rand.Text() + rand.Text())[:43]+"=\n")), patch.HasSecret},
		"a store of keys":              {made(write("certs/Client.P12", "x\n")), patch.HasSecret},
		"a key in a file":              {made(write("x.txt", "token: "+planted+"\n")), patch.HasSecret},
		"a key next to an old one":     {made(write("fixture.txt", "key = "+oldKey+"\ntoken: "+planted+"\n")), patch.HasSecret},
		"a key in base64":              {made(write("x.txt", base64.StdEncoding.EncodeToString([]byte("token: "+planted+"\n")))), patch.HasSecret},
		"a key in a binary":            {made(write("x.png", "\x89PNG\r\n\x1a\n\x00 "+planted+" \x00\xff")), patch.HasSecret},
		"a key in a link":              {made(link("x", planted)), patch.HasSecret},
		"a key in a name":              {made(write(planted+".txt", "x\n")), patch.HasSecret},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := open(t, s, base)
			sha, err := commit(t, w, tc.series)
			var refused *patch.Refused
			if !errors.As(err, &refused) || refused.Reason != tc.want {
				t.Fatalf("%q %v, want %s", sha, err, tc.want)
			}
			if strings.Contains(err.Error(), planted) {
				t.Error("the error quotes the key")
			}
			if err := w.Push(t.Context(), "", runID, ""); err == nil {
				t.Error("it was pushed")
			}
		})
	}
}

// deepFiles adds n files, each one in as many new directories.
func deepFiles(n, depth int) []byte {
	var diff strings.Builder
	for i := range n {
		diff.WriteString(newFile(strings.Repeat(fmt.Sprintf("d%d/", i), depth)+"f", "100644", "x"))
	}
	return mail(diff.String())
}

func manyFiles(n int) []byte {
	var diff strings.Builder
	for i := range n {
		diff.WriteString(newFile(fmt.Sprintf("f%d", i), "100644", "x"))
	}
	return mail(diff.String())
}

// Small patches that would take all the memory or the time: the limits of the process stop them,
// or else what they leave is too large.
func TestRefusesWhatCostsTooMuch(t *testing.T) {
	t.Parallel()
	files := files()
	files["big.txt"] = strings.Repeat("a line of a file\n", 300_000) // 5 MiB
	files["same.txt"] = strings.Repeat("a\n", 400_000)
	s := gittest.New(t)
	base := s.Create(t, repo, files)
	var copies, again, slow strings.Builder
	for i := range 200 {
		fmt.Fprintf(&copies, "diff --git a/big.txt b/c%d\nsimilarity index 99%%\ncopy from big.txt\ncopy to c%d\n--- a/big.txt\n+++ b/c%d\n@@ -1,3 +1,4 @@\n a line of a file\n+%d\n a line of a file\n a line of a file\n", i, i, i, i)
		again.WriteString("diff --git a/big.txt b/big.txt\n--- a/big.txt\n+++ b/big.txt\n@@ -100,4 +100,5 @@\n a line of a file\n a line of a file\n+x\n a line of a file\n a line of a file\n")
	}
	const hunk = 200_000
	fmt.Fprintf(&slow, "diff --git a/same.txt b/same.txt\n--- a/same.txt\n+++ b/same.txt\n@@ -10,%d +10,%d @@\n%s-b\n+c\n a\n a\n a\n", hunk+4, hunk+4, strings.Repeat(" a\n", hunk))
	for name, series := range map[string][]byte{"copies": mail(copies.String()), "the same file again": mail(again.String()), "a hunk that almost fits": mail(slow.String())} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := open(t, s, base)
			start := time.Now()
			_, err := commit(t, w, series)
			var refused *patch.Refused
			if !errors.As(err, &refused) && (err != nil || name != "the same file again" || runtime.GOOS == "linux") {
				t.Errorf("%v", err)
			}
			t.Logf("%s: %v", time.Since(start).Round(time.Millisecond), err)
		})
	}
}

// What a service's agent does every day must not look like an attack.
func TestCommitsOrdinaryChanges(t *testing.T) {
	t.Parallel()
	image := make([]byte, 50_000)
	_, _ = rand.Read(image)
	changed := bytes.Clone(image)
	changed[25_000]++
	sum := func(n int) string { // what go mod tidy writes: "auth" and "api" next to a hash look like a key
		hash := sha256.Sum256([]byte(strconv.Itoa(n)))
		h := base64.StdEncoding.EncodeToString(hash[:])
		return fmt.Sprintf("golang.org/x/oauth2 v0.3%d.0 h1:%s\ngolang.org/x/oauth2 v0.3%d.0/go.mod h1:%s\nk8s.io/api v0.38.%d h1:%s\n", n, h, n, h, n, h)
	}
	long := strings.Repeat("a line of the fixture\n", 2000) + "key = " + oldKey + "\n"
	pem := "-----BEGIN RSA PRIVATE" + " KEY-----\n" + strings.Repeat(rand.Text()+rand.Text()+"\n", 50) + "-----END RSA PRIVATE" + " KEY-----\n"
	files := files()
	files["logo.png"], files["go.sum"], files["long.txt"], files["old.pem"] = string(image), sum(1), long, strings.Repeat("x\n", 10_000)+pem
	header := "package x\n\nfunc isKey(s string) bool {\n\treturn strings.HasPrefix(s, \"-----BEGIN PRIVATE" + " KEY-----\")\n}\n" +
		strings.Repeat("\n// Something else that this package does, in many words.\nfunc other() {}\n", 5)
	files["key.go"] = header
	files["zeros.bin"] = strings.Repeat("\x00", 4<<20)
	s := gittest.New(t)
	base := s.Create(t, repo, files)
	for name, step := range map[string]func(string){
		"go.sum":                       write("go.sum", sum(1)+sum(2)+sum(3)),
		"one byte of an image":         write("logo.png", string(changed)),
		"code that reads keys":         write("other.go", header),
		"next to code that does":       write("key.go", header+"\nfunc more() {}\n"),
		"a large binary goes":          remove("zeros.bin"),
		"a file with an old key":       write("long.txt", "one more line\n"+long),
		"above an old private key":     write("old.pem", strings.Repeat("x\n", 9_000)+pem),
		"a text about binary patches":  write("x.md", "GIT binary patch\nliteral 99999999999\n"),
		"a file that git calls binary": all(write("x.txt", "a\x00b\n"), write("README.md", "\x00")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := commit(t, open(t, s, base), series(t, s, step)); err != nil {
				t.Error(err)
			}
		})
	}
}

// Only the hashes of go.sum are not looked at.
func TestGoSumHidesNothing(t *testing.T) {
	t.Parallel()
	s := gittest.New(t)
	base := s.Create(t, repo, files())
	planted := "ghs_" + (rand.Text() + rand.Text())[:36]
	hash := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, line := range []string{planted, "x/" + planted + " v1.0.0 h1:" + hash, "x v1.0.0-" + planted + " h1:" + hash, "x v1 h1:" + hash + " " + planted} {
		var refused *patch.Refused
		if _, err := commit(t, open(t, s, base), series(t, s, write("go.sum", line+"\n"))); !errors.As(err, &refused) || refused.Reason != patch.HasSecret {
			t.Errorf("%v", err)
		}
	}
}

// A workspace that does not work says nothing about the patch.
func TestABrokenWorkspaceIsNotARefusal(t *testing.T) {
	t.Parallel()
	s := gittest.New(t)
	base := s.Create(t, repo, files())
	dir := t.TempDir()
	w, err := patch.Open(t.Context(), dir, s.Remote(repo), "", base, secretstest.Filter(t))
	if err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(dir, "repo.git/objects")
	chmod := func(mode fs.FileMode) {
		_ = filepath.WalkDir(objects, func(path string, d fs.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, mode) // #nosec G122 -- our own directory
			}
			return nil
		})
	}
	chmod(0o500) // #nosec G302 -- directories
	defer chmod(0o700)
	data := series(t, s, write("x.txt", "x\n"))
	var refused *patch.Refused
	if _, err := commit(t, w, data); err == nil || errors.As(err, &refused) {
		t.Errorf("not writable: %v", err)
	}
	chmod(0o700)
	if _, err := commit(t, w, data); err != nil {
		t.Errorf("writable again: %v", err)
	}
}

// A repo whose workflows are links has another way to change them.
func TestRefusesARepoWithLinkedWorkflows(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"a workflow":    {"ci/ci.yml": "on: push\n", ".github/workflows/ci.yml": "-> ../../ci/ci.yml"},
		"the directory": {"ci/ci.yml": "on: push\n", ".github/workflows": "-> ../ci"},
		".github":       {"ci/workflows/ci.yml": "on: push\n", ".github": "-> ci"},
	} {
		t.Run(name, func(t *testing.T) {
			s := gittest.New(t)
			base := s.Create(t, repo, files)
			var refused *patch.Refused
			if _, err := commit(t, open(t, s, base), series(t, s, write("ci/ci.yml", "on: x\n"))); !errors.As(err, &refused) || refused.Reason != patch.Forbidden {
				t.Error(err)
			}
		})
	}
}

func TestRefusesWhatTheRunReceived(t *testing.T) {
	t.Parallel()
	s := gittest.New(t)
	base := s.Create(t, repo, files())
	value, token := "a-value-without-a-shape-"+strings.ToLower(rand.Text()), rand.Text()
	hash := sha256.Sum256([]byte(token))
	known := secrets.Known{Values: []string{value}, TokenHashes: [][]byte{hash[:]}}
	clean := series(t, s, write("x.txt", "x\n"))
	for name, tc := range map[string]struct {
		series  []byte
		message string
	}{
		"a value in a file":     {series(t, s, write("x.txt", value)), "Do it"},
		"the token in a file":   {series(t, s, write("x.txt", token)), "Do it"},
		"a value in an old one": {series(t, s, write("x.txt", value), write("x.txt", "x")), "Do it"},
		"in the message":        {clean, "Do it, " + value},
	} {
		var refused *patch.Refused
		_, err := open(t, s, base).Commit(t.Context(), tc.series, tc.message, bot, at, known)
		if !errors.As(err, &refused) || refused.Reason != patch.HasSecret {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := open(t, s, base).Commit(t.Context(), clean, "Do it", bot, at, known); err != nil {
		t.Errorf("a clean one: %v", err)
	}
}

func TestPrivateRepo(t *testing.T) {
	t.Parallel()
	s := gittest.New(t)
	base := s.Create(t, repo, files())
	const read, writes = "ghs_read", "ghs_write"
	s.Allow(func(token, _ string, write bool) bool { return token == writes || token == read && !write })
	filter, dir := secretstest.Filter(t), t.TempDir()
	if _, err := patch.Open(t.Context(), t.TempDir(), s.Remote(repo), "", base, filter); err == nil {
		t.Error("it was read without a token")
	}
	w, err := patch.Open(t.Context(), dir, s.Remote(repo), read, base, filter)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commit(t, w, mail(newFile("x", "100644", "x"))); err != nil {
		t.Fatal(err)
	}
	err = w.Push(t.Context(), read, runID, "")
	if err == nil || strings.Contains(err.Error(), read) || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString([]byte("x-access-token:"+read))) {
		t.Errorf("a push with the read token: %v", err)
	}
	if err := w.Push(t.Context(), writes, runID, ""); err != nil {
		t.Error(err)
	}
	// Neither token stays on the disk.
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, _ error) error {
		if d.Type().IsRegular() {
			data, _ := os.ReadFile(path) // #nosec G304 G122 -- a test
			for _, token := range []string{read, writes} {
				if bytes.Contains(data, []byte(token)) || bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)))) {
					t.Errorf("%s has a token", path)
				}
			}
		}
		return nil
	})
}

func TestPush(t *testing.T) {
	t.Parallel()
	s := gittest.New(t)
	base := s.Create(t, repo, files())
	s.Allow(func(string, string, bool) bool { return true })
	branch := func() string { return s.Git(t, repo, "for-each-ref", "--format=%(objectname)", "refs/heads/agent/") }

	w := open(t, s, base)
	if err := w.Push(t.Context(), "", runID, ""); err == nil {
		t.Error("nothing was pushed, without an error")
	}
	first, err := commit(t, w, mail(newFile("x", "100644", "x")))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "../main", "x:refs/heads/main", strings.ToUpper(runID)} {
		if err := w.Push(t.Context(), "", id, ""); err == nil {
			t.Errorf("pushed for the run %q", id)
		}
	}
	for range 2 { // the second is after a restart
		if err := w.Push(t.Context(), "", runID, ""); err != nil {
			t.Fatal(err)
		}
	}
	// Somebody else's commit is not overwritten.
	other := open(t, s, base)
	if _, err := commit(t, other, mail(newFile("y", "100644", "y"))); err != nil {
		t.Fatal(err)
	}
	if err := other.Push(t.Context(), "", runID, ""); !errors.Is(err, patch.ErrBranchMoved) || branch() != first {
		t.Errorf("the branch was overwritten: %v", err)
	}
	if err := other.Push(t.Context(), "", runID, first); err == nil || branch() != first {
		t.Errorf("a commit that does not follow was pushed: %v", err)
	}
	s.Allow(func(_, _ string, write bool) bool { return !write })
	if err := w.Push(t.Context(), "", runID, ""); err == nil || errors.Is(err, patch.ErrBranchMoved) {
		t.Errorf("without permission: %v", err)
	}
	s.Allow(func(string, string, bool) bool { return true })
	// A fix round goes on top.
	fix := open(t, s, first)
	second, err := commit(t, fix, mail(newFile("y", "100644", "y")))
	if err != nil {
		t.Fatal(err)
	}
	if err := fix.Push(t.Context(), "", runID, first); err != nil || branch() != second {
		t.Errorf("the fix round: %v", err)
	}
	if got := s.Git(t, repo, "for-each-ref", "--format=%(refname)"); got != "refs/heads/agent/"+runID+"\nrefs/heads/main" {
		t.Errorf("the repo has %s", got)
	}
}

func TestOpenRefuses(t *testing.T) {
	t.Parallel()
	f := secretstest.Filter(t)
	sha := strings.Repeat("0", 40)
	for _, tc := range [][2]string{
		{"ext::sh -c touch% /tmp/x", sha}, {"file:///tmp/x", sha}, {"/tmp/x", sha}, {"https://user:pass@github.com/a/b.git", sha},
		{"--upload-pack=x", sha}, {"http://github.com/a/b.git", sha}, {"https://github.com/a/b.git", "main"}, {"https://github.com/a/b.git", "--all"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		if _, err := patch.Open(ctx, t.TempDir(), tc[0], "", tc[1], f); err == nil || strings.Contains(err.Error(), "git ") {
			t.Errorf("%v: %v", tc, err)
		}
		cancel()
	}
	if _, err := patch.Open(t.Context(), t.TempDir(), "https://github.com/a/b.git", "", sha, nil); err == nil {
		t.Error("it opened without a filter")
	}
}

// What a series writes counts even if a later commit changes it again.
func TestRefusesASeriesThatFillsTheDisk(t *testing.T) {
	t.Parallel()
	random := make([]byte, 1<<20)
	_, _ = rand.Read(random)
	files := files()
	files["x.txt"] = "one\n1\n2\n3\n" + base64.StdEncoding.EncodeToString(random) + "\n"
	s := gittest.New(t)
	base := s.Create(t, repo, files)
	change := func(from, to string) []byte {
		return mail(fmt.Sprintf("diff --git a/x.txt b/x.txt\n--- a/x.txt\n+++ b/x.txt\n@@ -1,4 +1,4 @@\n-%s\n+%s\n 1\n 2\n 3\n", from, to))
	}
	edits := change("one", "0")
	for i := range 15 {
		edits = append(edits, change(strconv.Itoa(i), strconv.Itoa(i+1))...)
	}
	var refused *patch.Refused
	if _, err := commit(t, open(t, s, base), edits); !errors.As(err, &refused) || refused.Reason != patch.TooLarge {
		t.Error(err)
	}
	if _, err := commit(t, open(t, s, base), change("one", "two")); err != nil {
		t.Errorf("one: %v", err)
	}
}

// A rule of the server is not another commit in the branch.
func TestTheServerRefuses(t *testing.T) {
	t.Parallel()
	s := gittest.New(t)
	s.Allow(func(string, string, bool) bool { return true })
	base := s.Create(t, repo, files())
	s.Git(t, repo, "config", "receive.hideRefs", "refs/heads/agent")
	w := open(t, s, base)
	if _, err := commit(t, w, series(t, s, write("x", "x\n"))); err != nil {
		t.Fatal(err)
	}
	if err := w.Push(t.Context(), "", runID, ""); !errors.Is(err, patch.ErrPushRefused) {
		t.Error(err)
	}
	// A server that cannot do it now is not a rule.
	s.Git(t, repo, "config", "--unset", "receive.hideRefs")
	lock := filepath.Join(s.Git(t, repo, "rev-parse", "--absolute-git-dir"), "refs", "heads", "agent", runID+".lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.Push(t.Context(), "", runID, ""); err == nil || errors.Is(err, patch.ErrPushRefused) || errors.Is(err, patch.ErrBranchMoved) {
		t.Error(err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := w.Push(t.Context(), "", runID, ""); err != nil {
		t.Error(err)
	}
}
