package guard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// The functions below serve the independent review: a snapshot
// with a copy of every listed file before the work, the tree the reviewer
// is given after it, a hash binding the review to that tree, the diff
// between the two and the restoration of anything the reviewer changed.

// RuleReadOnly is the rule of a Violation by a reviewer: it changed the tree
// it was given to judge.
const RuleReadOnly = "read_only"

// TakeAll is Take with a copy of every listed file, not only the protected
// ones, so that the work's changes can be shown and undone file by file.
func TakeAll(ctx context.Context, workDir, stateDir, dir string, rules Rules) error {
	return takeSnapshot(ctx, workDir, stateDir, dir, rules, true)
}

// Scan lists and hashes the files of workDir as Take does, without copying
// anything. stateDir, if inside workDir, is left out.
func Scan(ctx context.Context, workDir, stateDir string) (*Snapshot, error) {
	list, err := List(ctx, workDir)
	if err != nil {
		return nil, err
	}
	skip := stateRel(workDir, stateDir)
	snap := &Snapshot{Files: map[string]Entry{}}
	for _, p := range list {
		if excluded(p, skip) {
			continue
		}
		e, ok, err := inspect(workDir, p, "")
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", p, err)
		}
		if ok {
			snap.Files[p] = e
		}
	}
	return snap, nil
}

// ScanAgainst is Scan that also looks at the paths of ref that are no
// longer listed (they became ignored), as a comparison with ref must.
func ScanAgainst(ctx context.Context, workDir, stateDir string, ref *Snapshot) (*Snapshot, error) {
	cur, err := Scan(ctx, workDir, stateDir)
	if err != nil {
		return nil, err
	}
	skip := stateRel(workDir, stateDir)
	for p := range ref.Files {
		if _, ok := cur.Files[p]; ok || excluded(p, skip) {
			continue
		}
		e, ok, err := inspect(workDir, p, "")
		if err != nil {
			return nil, fmt.Errorf("compare %s: %w", p, err)
		}
		if ok {
			cur.Files[p] = e
		}
	}
	return cur, nil
}

// RemoveEmptiedDirs removes, deepest first, each directory that contained
// one of the removed paths (relative to workDir, slash-separated), is now
// empty, and is the parent of no path of base: a directory the work made
// and a rollback emptied. Git records no directories, so whether
// one was empty at the start cannot be known; an empty directory base does
// not need is removed. A directory that is a symlink or lies below one, or
// below a file, is never touched, nor workDir itself. It returns the
// directories removed, in the order removed, and the errors met.
func RemoveEmptiedDirs(workDir string, base *Snapshot, removed []string) ([]string, []error) {
	keep := map[string]bool{}
	for p := range base.Files {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			keep[d] = true
		}
	}
	cand := map[string]bool{}
	for _, p := range removed {
		for d := path.Dir(p); d != "." && d != "/" && !keep[d]; d = path.Dir(d) {
			cand[d] = true
		}
	}
	dirs := make([]string, 0, len(cand))
	for d := range cand {
		dirs = append(dirs, d)
	}
	// Deepest first, then in path order.
	sort.Slice(dirs, func(i, j int) bool {
		if a, b := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/"); a != b {
			return a > b
		}
		return dirs[i] < dirs[j]
	})
	var done []string
	var errs []error
	for _, d := range dirs {
		if !filepath.IsLocal(filepath.FromSlash(d)) {
			continue
		}
		if bad, err := linkedParent(workDir, d+"/x"); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d, err))
			continue
		} else if bad != "" {
			continue // through a link or a file: never removed through it
		}
		full := filepath.Join(workDir, filepath.FromSlash(d))
		entries, err := os.ReadDir(full)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", d, err))
			continue
		case len(entries) > 0:
			continue
		}
		if err := os.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("%s: %w", d, err))
			continue
		}
		done = append(done, d)
	}
	return done, errs
}

// CopyFiles copies the regular files among paths from workDir into
// dir/files, as Take does, and checks each copy against snap: a file that
// changed since snap was taken is an error.
func CopyFiles(workDir, dir string, snap *Snapshot, paths []string) error {
	for _, p := range paths {
		want, ok := snap.Files[p]
		if !ok || want.Link != "" {
			continue
		}
		got, ok, err := inspect(workDir, p, CopyPath(dir, p))
		if err != nil {
			return fmt.Errorf("copy %s: %w", p, err)
		}
		if !ok || got != want {
			return fmt.Errorf("copy %s: the file changed while the tree was read", p)
		}
	}
	return nil
}

// VerifyCopy checks that dir holds the copy of the regular file p that the
// manifest entry e records: present, with content of hash e.Hash. A
// symlink entry has no copy and always verifies.
func VerifyCopy(dir, p string, e Entry) error {
	if e.Link != "" {
		return nil
	}
	f, err := os.Open(CopyPath(dir, p))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %w (missing)", p, ErrCopyMismatch)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != e.Hash {
		return fmt.Errorf("%s: %w", p, ErrCopyMismatch)
	}
	return nil
}

// Revert compares workDir with snap and puts every path that differs back
// to what snap records, taking the content of a regular file from
// source(p). It returns each change, with rule RuleReadOnly and whether it
// was restored, in path order. stateDir, if inside workDir, is left out.
func Revert(ctx context.Context, workDir, stateDir string, snap *Snapshot, source func(p string) string) ([]Violation, error) {
	cur, err := ScanAgainst(ctx, workDir, stateDir, snap)
	if err != nil {
		return nil, err
	}
	var out []Violation
	for _, c := range Changes(snap, cur) {
		v := Violation{Path: c.Path, Change: c.Change, Rule: RuleReadOnly}
		old, had := snap.Files[c.Path]
		if err := restoreFrom(workDir, c.Path, old, had, source(c.Path), "", nil); err != nil {
			v.Error = "restore failed: " + err.Error()
		} else {
			v.Restored = true
		}
		out = append(out, v)
	}
	return out, nil
}

// WriteDiff renders the changes between two snapshots as a patch into w,
// path by path in order, with git diff --no-index over the copies gogol
// keeps: beforeDir and afterDir hold copies of the files as Take and
// CopyFiles store them. dir is a directory of gogol's own where git runs.
// Git reads no configuration besides its defaults (no system or global
// file, no repository found above dir), and no diff driver or text
// conversion runs, so nothing an agent wrote into the repository decides
// what the diff shows. Binary files are named without content; a symlink or
// a change of permission bits git does not show is stated on a line of its
// own.
func WriteDiff(ctx context.Context, dir, beforeDir, afterDir string, before, after *Snapshot, changes []Change, w io.Writer) error {
	links := map[string]string{"a": filepath.Join(beforeDir, copiesDir), "b": filepath.Join(afterDir, copiesDir)}
	for name, target := range links {
		if err := os.MkdirAll(target, 0o700); err != nil {
			return err
		}
		link := filepath.Join(dir, name)
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			return err
		}
	}
	for _, c := range changes {
		old, had := before.Files[c.Path]
		cur, has := after.Files[c.Path]
		if (had && old.Link != "") || (has && cur.Link != "") {
			fmt.Fprintf(w, "diff --git a/%s b/%s\n%s symlink: %s -> %s\n", c.Path, c.Path, c.Change, linkText(old, had), linkText(cur, has))
			continue
		}
		left, right := "/dev/null", "/dev/null"
		if had {
			left = "a/" + c.Path
		}
		if has {
			right = "b/" + c.Path
		}
		out, err := gitDiff(ctx, dir, left, right)
		if err != nil {
			return fmt.Errorf("diff %s: %w", c.Path, err)
		}
		header := fmt.Sprintf("diff --git a/%s b/%s\n", c.Path, c.Path)
		if _, rest, ok := strings.Cut(out, "\n"); ok && strings.HasPrefix(out, "diff --git ") {
			out = header + rest
		} else {
			out = header + out
		}
		if c.Change == Mode && had && has && !strings.Contains(out, "\nold mode ") {
			out += fmt.Sprintf("mode %o -> %o\n", old.Mode, cur.Mode)
		}
		if _, err := io.WriteString(w, out); err != nil {
			return err
		}
	}
	return nil
}

func linkText(e Entry, ok bool) string {
	switch {
	case !ok:
		return "(none)"
	case e.Link != "":
		return e.Link
	}
	return "(regular file)"
}

// gitDiff runs git diff --no-index on two paths relative to dir.
func gitDiff(ctx context.Context, dir, left, right string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-index", "--no-ext-diff", "--no-textconv",
		"--no-color", "--no-renames", "--no-prefix", "--", left, right)
	cmd.Dir = dir
	cmd.Env = isolatedGitEnv(dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		err = nil // the files differ
	}
	if err != nil {
		return "", fmt.Errorf("git diff: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// isolatedGitEnv is an environment in which git reads no configuration file
// and finds no repository above dir.
func isolatedGitEnv(dir string) []string {
	env := []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir),
		"GIT_PAGER=cat",
		"LC_ALL=C",
		"HOME=" + dir,
	}
	if p, ok := os.LookupEnv("PATH"); ok {
		env = append(env, "PATH="+p)
	}
	return env
}

// Excluder reports the paths a scan of workDir leaves out whatever git
// lists: .git and the state directory.
func Excluder(workDir, stateDir string) func(string) bool {
	skip := stateRel(workDir, stateDir)
	return func(p string) bool { return excluded(p, skip) }
}

// StateOf is the state of path p in workDir, as a scan reads it.
func StateOf(workDir, p string) (State, error) {
	e, ok, err := inspect(workDir, p, "")
	return State{Entry: e, Exists: ok}, err
}

// RevertPaths puts exactly the given paths of workDir back to what snap
// records, in order, taking a regular file's content from source(p), and
// leaves every other path alone. Immediately before each path
// is replaced its state is read again and must be one of accept(p); the
// first that is not stops the restore there. after, if set, is called with
// the number of paths restored so far after each one. Each path's new
// content goes through RestoreTemp(p, token), and staged, if set, is
// called once it is complete, before it replaces p. It returns the paths
// restored and, when it stopped, the path and why.
func RevertPaths(workDir string, snap *Snapshot, paths []string, source func(p string) string, accept func(p string) []State, after func(done int), token string, staged func(p string)) (restored []string, stopped string, err error) {
	if token == "" {
		return nil, "", errors.New("RevertPaths needs a token for its temporary files")
	}
	for _, p := range paths {
		cur, err := StateOf(workDir, p)
		if err != nil {
			return restored, p, fmt.Errorf("%s: read before restoring: %w", p, err)
		}
		ok := false
		for _, s := range accept(p) {
			ok = ok || s.Same(cur)
		}
		if !ok {
			return restored, p, fmt.Errorf("%s changed after it was checked: it no longer holds the content the rollback accepted, so it was not restored", p)
		}
		old, had := snap.Files[p]
		if err := restoreFrom(workDir, p, old, had, source(p), token, staged); err != nil {
			return restored, p, fmt.Errorf("%s: restore failed: %w", p, err)
		}
		restored = append(restored, p)
		if after != nil {
			after(len(restored))
		}
	}
	return restored, "", nil
}
