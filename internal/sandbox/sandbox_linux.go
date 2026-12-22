//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// bwrapArgs mounts the file system read-only and the plan's paths on top of
// it, in the plan's order: a later mount hides an earlier one at the same
// path. Paths that do not exist are skipped (the -try forms), except the
// protected ones in a writable place, which are made (placeholder).
const bwrapRoot = "--ro-bind"

func bwrapPath() (string, error) {
	p, err := exec.LookPath("bwrap")
	if err != nil {
		return "", fmt.Errorf("%w: bwrap (bubblewrap) is not installed", ErrUnsupported)
	}
	return p, nil
}

func probeArgv() ([]string, error) {
	p, err := bwrapPath()
	if err != nil {
		return nil, err
	}
	return []string{p, "--ro-bind", "/", "/", "--dev-bind", "/dev", "/dev", "--", "/bin/true"}, nil
}

func probeHint() string {
	return " (bubblewrap needs unprivileged user namespaces; some distributions restrict them)"
}

func wrap(pl plan, program string, args []string) ([]string, error) {
	p, err := bwrapPath()
	if err != nil {
		return nil, err
	}
	if ls := pl.writableLinks(); len(ls) > 0 {
		l := ls[0]
		// bubblewrap does not mount on a symbolic link, so the link could
		// be replaced by a file the program wrote.
		return nil, fmt.Errorf("sandbox: %s is a symbolic link on the way to a path that must stay read-only, and lies in a writable directory, where bubblewrap cannot protect it: "+
			"make it a regular file or directory, or do not make its directory writable", l)
	}
	// git writes a lock file next to the branch's file and renames it, so
	// the directory has to be writable. The other branches in it are bound
	// read-only, as far as a mount can: not one kept only in packed-refs,
	// one made later, or one replaced from outside while the program runs.
	var refDirs, others []string
	for _, r := range pl.refs {
		refDirs = append(refDirs, filepath.Dir(r))
		others = append(others, siblings(r)...)
	}
	steps := []step{{"--bind-try", pl.writable}, {"--bind-try", refDirs}, {"--ro-bind-try", others}, {"--ro-bind-try", pl.denied}, {"--bind-try", pl.reopen}, {"--ro-bind-try", pl.protect},
		{"--bind-try", pl.home}, {"--ro-bind-try", pl.protectAgain}}
	for _, path := range append(append([]string{}, pl.protect...), pl.protectAgain...) {
		if writableAt(steps, path) {
			if err := placeholder(path, slices.Contains(pl.dirs, path)); err != nil {
				return nil, fmt.Errorf("sandbox: %s must stay read-only, does not exist and cannot be made: %w", path, err)
			}
		}
	}
	argv := []string{p, bwrapRoot, "/", "/", "--dev-bind", "/dev", "/dev"}
	for _, step := range steps {
		for _, path := range step.paths {
			argv = append(argv, step.flag, path, path)
		}
	}
	argv = append(argv, hideArgs(pl.hidden)...)
	argv = append(argv, "--", program)
	return append(argv, args...), nil
}

// step is a list of paths mounted with one flag.
type step struct {
	flag  string
	paths []string
}

// writableAt reports whether the program could make path, were path itself
// not mounted: whether the last mount above it is writable.
func writableAt(steps []step, path string) bool {
	writable := false
	for _, s := range steps {
		for _, p := range s.paths {
			if p != path && Within(p, path) {
				if _, err := os.Stat(p); err == nil {
					writable = s.flag == "--bind-try"
				}
			}
		}
	}
	return writable
}

// placeholder makes a protected path that does not exist, because a mount
// needs something to cover and the program could otherwise make it. What it
// makes means the same to its reader as nothing: an empty directory or file,
// or an empty object where the name says JSON. It is not removed afterwards:
// that would end its protection in another sandbox that uses it.
func placeholder(path string, dir bool) error {
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if dir {
		return os.MkdirAll(path, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := ""
	if filepath.Ext(path) == ".json" {
		content = "{}\n"
	}
	// Written elsewhere and linked, so that no reader sees a part of it and
	// a file made meanwhile is kept.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gogol-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(content)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// siblings lists what lies next to the file ref, apart from git's lock
// files, which come and go.
func siblings(ref string) []string {
	entries, err := os.ReadDir(filepath.Dir(ref))
	if err != nil {
		return nil // no directory: nothing to protect, and nothing is bound
	}
	var out []string
	for _, e := range entries {
		if e.Name() != filepath.Base(ref) && !strings.HasSuffix(e.Name(), ".lock") {
			out = append(out, filepath.Join(filepath.Dir(ref), e.Name()))
		}
	}
	return out
}

// hideArgs mounts something without content over each path: an empty
// directory no one may enter over a directory, the null device, which a bind
// mount does not let anyone open, over anything else. A mount stays with its
// directory when a directory above is renamed. A path that does not exist
// has no place to mount on and is skipped.
func hideArgs(paths []string) []string {
	var argv []string
	for _, p := range paths {
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err == nil && fi.IsDir():
			argv = append(argv, "--perms", "0000", "--tmpfs", p, "--remount-ro", p)
		default:
			argv = append(argv, "--ro-bind", "/dev/null", p)
		}
	}
	return argv
}
