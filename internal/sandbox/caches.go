package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// linkCaches gives Go the caches baked in the image. They are read-only, and Go has to write
// to its caches, so HOME gets folders of its own with links to the image's files: about two
// seconds and 50 MB, instead of copying 1.3 GB to the pod's disk.
//
// The caches only hit at the paths they were built with: the same HOME as in the Dockerfile.
func linkCaches(from, home string, now time.Time) error {
	build := filepath.Join(home, ".cache", "go-build")
	// Errors do not stop the others: what is missing is only slower.
	return errors.Join(
		mirror(filepath.Join(from, "mod"), filepath.Join(home, "go", "pkg", "mod"), func(name string, dir bool) how {
			// A module is a folder named name@version. Its files must not be links (go:embed
			// refuses them), so the link is the folder. Not so @v, in the downloads: Go adds
			// versions there.
			if dir && strings.Index(name, "@") > 0 {
				return link
			}
			if dir {
				return makeDir
			}
			// The downloads are small, and Go locks and writes some of them again.
			return duplicate
		}),
		mirror(filepath.Join(from, "build"), build, func(name string, dir bool) how {
			switch {
			case dir && !strings.HasSuffix(name, "-d"): // <hash>-d is a cached binary's folder
				return makeDir
			case strings.HasSuffix(name, "-a"): // the index entries, which Go may write again
				return duplicate
			}
			return link
		}),
		// Go deletes what was not used in 5 days, once a day. In an image older than that, the
		// first command would delete what the next ones need: say that it was done just now.
		replace(filepath.Join(build, "trim.txt"), []byte(strconv.FormatInt(now.Unix(), 10))),
		mirror(filepath.Join(from, "golangci-lint"), filepath.Join(home, ".cache", "golangci-lint"), func(_ string, dir bool) how {
			if dir {
				return makeDir
			}
			return duplicate
		}),
		replace(filepath.Join(home, ".cache", "golangci-lint", "trim.txt"), []byte(strconv.FormatInt(now.Unix(), 10))),
	)
}

type how int

const (
	makeDir how = iota
	link
	duplicate
)

func mirror(from, to string, decide func(name string, dir bool) how) error {
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		if rel == "." {
			return os.MkdirAll(target, 0o700)
		}
		switch decide(d.Name(), d.IsDir()) {
		case makeDir:
			return os.Mkdir(target, 0o700)
		case duplicate:
			data, err := os.ReadFile(path) // #nosec G304 G122 -- the image's own read-only files
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, 0o600) // #nosec G703 -- under HOME
		}
		if err := os.Symlink(path, target); err != nil { // #nosec G122 -- the same
			return err
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
}

// replace writes a new file: writing through a link would touch the image's.
func replace(path string, data []byte) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
