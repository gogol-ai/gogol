// Package guard detects writes an attempt must not make and puts protected
// files back. It knows nothing of tasks or storage: the engine
// gives it a working directory, a directory for its snapshot and the rules.
package guard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gogol-ai/gogol/internal/snapshot"
)

// Change kinds and rules of a Violation.
const (
	Created  = snapshot.Created
	Modified = snapshot.Modified
	Deleted  = snapshot.Deleted
	Mode     = snapshot.Mode

	RuleProtected     = snapshot.RuleProtected
	RuleOutsideWrites = snapshot.RuleOutsideWrites
)

// The records of package snapshot, under the names this package has always
// given them.
type (
	Rules     = snapshot.Rules
	Entry     = snapshot.Entry
	Snapshot  = snapshot.Snapshot
	Violation = snapshot.Violation
	Change    = snapshot.Change
	State     = snapshot.State
)

var (
	ErrNoSnapshot   = snapshot.ErrNoSnapshot
	ErrCopyMismatch = snapshot.ErrCopyMismatch
)

// SaveFile writes s to path atomically: a file that exists is complete.
func SaveFile(s *Snapshot, path string) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := writeFileSync(tmp, b); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadFile reads a snapshot SaveFile wrote; ErrNoSnapshot if there is none.
func LoadFile(path string) (*Snapshot, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoSnapshot
	}
	if err != nil {
		return nil, err
	}
	var s Snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("read snapshot %s: %w", path, err)
	}
	if s.Files == nil {
		s.Files = map[string]Entry{}
	}
	return &s, nil
}

// Changes is snapshot.Changes.
func Changes(before, after *Snapshot) []Change { return snapshot.Changes(before, after) }

// RestoreTemp is snapshot.RestoreTemp.
func RestoreTemp(p, token string) string { return snapshot.RestoreTemp(p, token) }

// CopyPath is snapshot.CopyPath.
func CopyPath(dir, p string) string { return snapshot.CopyPath(dir, p) }

// Files inside the snapshot directory.
const (
	manifestName = "snapshot.json"
	copiesDir    = snapshot.CopiesDir
)

// Take records the state of workDir's files in dir: a copy of every file
// matching rules.Protected, and then, last, the manifest with every file's
// hash and mode. The manifest is written atomically, so that a manifest
// that exists is complete. stateDir, if inside workDir, is left out.
func Take(ctx context.Context, workDir, stateDir, dir string, rules Rules) error {
	return takeSnapshot(ctx, workDir, stateDir, dir, rules, false)
}

func takeSnapshot(ctx context.Context, workDir, stateDir, dir string, rules Rules, copyAll bool) error {
	list, err := List(ctx, workDir)
	if err != nil {
		return err
	}
	skip := stateRel(workDir, stateDir)
	snap := &Snapshot{Files: map[string]Entry{}}
	if err := os.MkdirAll(filepath.Join(dir, copiesDir), 0o700); err != nil {
		return fmt.Errorf("create snapshot directory: %w", err)
	}
	for _, p := range list {
		if excluded(p, skip) {
			continue
		}
		var copyTo string
		if copyAll || MatchAny(rules.Protected, p) {
			copyTo = CopyPath(dir, p)
		}
		e, ok, err := inspect(workDir, p, copyTo)
		if err != nil {
			return fmt.Errorf("snapshot %s: %w", p, err)
		}
		if ok {
			snap.Files[p] = e
		}
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, manifestName+".tmp")
	if err := writeFileSync(tmp, b); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, manifestName)); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	return nil
}

// Load reads the snapshot Take stored in dir; ErrNoSnapshot if there is none.
func Load(dir string) (*Snapshot, error) {
	b, err := os.ReadFile(filepath.Join(dir, manifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoSnapshot
	}
	if err != nil {
		return nil, err
	}
	var s Snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("read snapshot: %w", err)
	}
	if s.Files == nil {
		s.Files = map[string]Entry{}
	}
	return &s, nil
}

// Compare compares workDir with the snapshot in dir and returns every change
// that breaks the rules, in path order. A protected path wins over Writes.
// Protected paths that changed are restored from the copies in dir; the
// result says for each whether that worked. Changes outside Writes that are
// not protected are reported and left in place.
func Compare(ctx context.Context, workDir, stateDir, dir string, rules Rules) ([]Violation, error) {
	before, err := Load(dir)
	if err != nil {
		return nil, err
	}
	list, err := List(ctx, workDir)
	if err != nil {
		return nil, err
	}
	// The union with the snapshot's files shows deletions, and a file that
	// stopped being listed (it became ignored) is still looked at.
	paths := map[string]bool{}
	for _, p := range list {
		paths[p] = true
	}
	for p := range before.Files {
		paths[p] = true
	}
	skip := stateRel(workDir, stateDir)
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		if !excluded(p, skip) {
			sorted = append(sorted, p)
		}
	}
	sort.Strings(sorted)

	var out []Violation
	for _, p := range sorted {
		old, had := before.Files[p]
		cur, has, err := inspect(workDir, p, "")
		if err != nil {
			return nil, fmt.Errorf("compare %s: %w", p, err)
		}
		change := ""
		switch {
		case !had && !has:
		case !had:
			change = Created
		case !has:
			change = Deleted
		case old.Hash != cur.Hash || old.Link != cur.Link:
			change = Modified
		case old.Mode != cur.Mode:
			change = Mode
		}
		if change == "" {
			continue
		}
		v := Violation{Path: p, Change: change}
		switch {
		case MatchAny(rules.Protected, p):
			v.Rule = RuleProtected
		case len(rules.Writes) > 0 && !MatchAny(rules.Writes, p):
			v.Rule = RuleOutsideWrites
		default:
			continue
		}
		if v.Rule == RuleProtected {
			if err := restore(workDir, dir, p, old, had); err != nil {
				v.Error = "restore failed: " + err.Error()
			} else {
				v.Restored = true
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// List returns the files git sees in workDir (tracked, and untracked but
// not ignored), slash-separated and relative to it. Only the list comes
// from git; change detection is by content.
func List(ctx context.Context, workDir string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = workDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %w: %s", workDir, err, strings.TrimSpace(stderr.String()))
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range strings.Split(stdout.String(), "\x00") {
		// A nested repository is listed as "dir/": git does not look into it.
		if p == "" || strings.HasSuffix(p, "/") || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out, nil
}

// CheckWorkTree reports why workDir is not inside a git work tree, or nil.
func CheckWorkTree(ctx context.Context, workDir string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("git is not on PATH")
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = workDir
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return fmt.Errorf("%s is not inside a git work tree", workDir)
	}
	return nil
}

// stateRel is the state directory relative to workDir, slash-separated, or
// "" if it lies outside.
func stateRel(workDir, stateDir string) string {
	if stateDir == "" {
		return ""
	}
	w, s := realPath(workDir), realPath(stateDir)
	rel, err := filepath.Rel(w, s)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(rel)
}

func realPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	// The state directory may not exist yet: resolve the longest existing prefix.
	rest := ""
	for q := p; ; q = filepath.Dir(q) {
		if r, err := filepath.EvalSymlinks(q); err == nil {
			return filepath.Join(r, rest)
		}
		if filepath.Dir(q) == q {
			return p
		}
		rest = filepath.Join(filepath.Base(q), rest)
	}
}

// excluded reports whether p is inside .git or the state directory.
func excluded(p, stateRel string) bool {
	if p == ".git" || strings.HasPrefix(p, ".git/") {
		return true
	}
	return stateRel != "" && (p == stateRel || strings.HasPrefix(p, stateRel+"/"))
}

// inspect describes the file at workDir/p. ok is false if it does not exist
// or is not a regular file or symlink (a submodule's directory, a socket).
// With copyTo set, the content of a regular file is copied there while it is
// hashed.
func inspect(workDir, p, copyTo string) (e Entry, ok bool, err error) {
	if !filepath.IsLocal(filepath.FromSlash(p)) {
		return Entry{}, false, fmt.Errorf("path %q leaves the working directory", p)
	}
	full := filepath.Join(workDir, filepath.FromSlash(p))
	if bad, err := linkedParent(workDir, p); err != nil {
		return Entry{}, false, err
	} else if bad != "" {
		// The path now leads through a symlink or a non-directory: the file
		// is gone from the tree; never read what the link points to.
		return Entry{}, false, nil
	}
	fi, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(full)
		if err != nil {
			return Entry{}, false, err
		}
		return Entry{Mode: uint32(fi.Mode().Perm()), Link: target}, true, nil
	case !fi.Mode().IsRegular():
		return Entry{}, false, nil
	}
	f, err := os.Open(full)
	if errors.Is(err, fs.ErrNotExist) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	defer f.Close()
	h := sha256.New()
	var w io.Writer = h
	if copyTo != "" {
		if err := os.MkdirAll(filepath.Dir(copyTo), 0o700); err != nil {
			return Entry{}, false, err
		}
		cf, err := os.OpenFile(copyTo, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return Entry{}, false, err
		}
		// The copy is private, and executable where the file is: a diff of
		// two copies then shows the mode git would see.
		if fi.Mode().Perm()&0o100 != 0 {
			if err := cf.Chmod(0o700); err != nil {
				cf.Close()
				return Entry{}, false, err
			}
		}
		defer cf.Close()
		w = io.MultiWriter(h, cf)
	}
	if _, err := io.Copy(w, f); err != nil {
		return Entry{}, false, err
	}
	return Entry{Hash: hex.EncodeToString(h.Sum(nil)), Mode: uint32(fi.Mode().Perm())}, true, nil
}

// restore puts the protected path p back to what the snapshot recorded:
// the saved copy for a regular file, the saved target for a symlink, and
// nothing at all for a path that did not exist.
func restore(workDir, dir, p string, old Entry, had bool) error {
	return restoreFrom(workDir, p, old, had, CopyPath(dir, p), "", nil)
}

// restoreFrom is restore with the saved copy of a regular file at src.
// The new content is written to a temporary file beside p and renamed over
// it. With token empty that file is p + ".gogol-restore", removed first if
// it exists; otherwise it is RestoreTemp(p, token), created only if it does
// not exist, which a later restore with the same token can find and remove
// when a crash left it (RemoveRestoreTemps). staged, if set, is called once
// the temporary file is complete, before the rename.
func restoreFrom(workDir, p string, old Entry, had bool, src, token string, staged func(p string)) error {
	full := filepath.Join(workDir, filepath.FromSlash(p))
	// Restoring through a directory the work replaced with a symlink would
	// write, or remove, files outside the working directory.
	if bad, err := linkedParent(workDir, p); err != nil {
		return err
	} else if bad != "" {
		return fmt.Errorf("%s is no longer a directory (a symlink or a file); not restored through it", bad)
	}
	if !had {
		if err := os.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	if bad, err := linkedParent(workDir, p); err != nil || bad != "" {
		return fmt.Errorf("parent of %s changed while restoring", p)
	}
	tmp := full + ".gogol-restore"
	if token == "" {
		_ = os.Remove(tmp)
	} else {
		tmp = filepath.Join(workDir, filepath.FromSlash(RestoreTemp(p, token)))
	}
	// Removed only once this restore made it: an existing file of that
	// name is someone else's, and creating over it fails.
	made := false
	defer func() {
		if made {
			_ = os.Remove(tmp)
		}
	}()
	rename := func() error {
		if staged != nil {
			staged(p)
		}
		return os.Rename(tmp, full)
	}
	if old.Link != "" {
		if err := os.Symlink(old.Link, tmp); err != nil {
			return err
		}
		made = true
		return rename()
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("saved copy: %w", err)
	}
	defer in.Close()
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	made = true
	if _, err := io.Copy(dst, in); err != nil {
		dst.Close()
		return err
	}
	if err := dst.Chmod(fs.FileMode(old.Mode)); err != nil {
		dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	return rename()
}

// RemoveRestoreTemps removes the temporary files a restore with token of
// any of paths left when it was killed before its rename: only a regular
// file or a symlink of that name, never through a parent directory that is
// a symlink. It returns the ones it removed.
func RemoveRestoreTemps(workDir string, paths []string, token string) ([]string, error) {
	var removed []string
	for _, p := range paths {
		tmp := RestoreTemp(p, token)
		if bad, err := linkedParent(workDir, tmp); err != nil || bad != "" {
			continue
		}
		full := filepath.Join(workDir, filepath.FromSlash(tmp))
		fi, err := os.Lstat(full)
		if err != nil || !(fi.Mode().IsRegular() || fi.Mode()&fs.ModeSymlink != 0) {
			continue
		}
		if err := os.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, err
		}
		removed = append(removed, tmp)
	}
	return removed, nil
}

// LinkedParent is linkedParent for other packages: the first parent
// directory of p (relative to workDir, slash-separated) that is a symlink
// or not a directory, or "" when every existing parent is a real directory.
// Code that reads a path the work may have changed uses it to refuse
// reading through a link.
func LinkedParent(workDir, p string) (string, error) { return linkedParent(workDir, p) }

// linkedParent returns the first parent directory of p (relative,
// slash-separated) that exists but is not a real directory — a symlink or a
// file — or "" when every existing parent is a directory.
func linkedParent(workDir, p string) (string, error) {
	parts := strings.Split(p, "/")
	cur := workDir
	for i, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return strings.Join(parts[:i+1], "/"), nil
		}
	}
	return "", nil
}

func writeFileSync(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
