// Package snapshot is the record of a working tree that the guard, a
// rollback, a review and an evidence anchor keep: each file's hash, mode and
// link target, the hash of the whole tree, the changes between two records,
// and the write rules and violations judged against them. It touches no
// file: package guard scans trees, saves and loads these records and
// restores files. It imports no other package of gogol, so that the engine
// can name these records without depending on the code that does.
package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Change kinds and rules of a Violation.
const (
	Created  = "created"
	Modified = "modified"
	Deleted  = "deleted"
	Mode     = "mode"

	RuleProtected     = "protected"
	RuleOutsideWrites = "outside_writes"
)

// CopiesDir is the directory, inside a snapshot's directory, that holds
// the copies of its files.
const CopiesDir = "files"

// Rules are a task's write rules: globs relative to the working directory.
type Rules struct {
	Protected []string // must not be created, changed or deleted
	Writes    []string // if non-empty, the only other paths that may change
}

// Entry is what the snapshot records about one file: the SHA-256 of its
// content, its permission bits, and its target if it is a symbolic link
// (then Hash is empty).
type Entry struct {
	Hash string `json:"hash,omitempty"`
	Mode uint32 `json:"mode"`
	Link string `json:"link,omitempty"`
}

// Snapshot is the state of the files git sees in a working directory.
type Snapshot struct {
	Files map[string]Entry `json:"files"`
}

// Violation is one path an attempt changed against the rules.
type Violation struct {
	Path     string `json:"path"`
	Change   string `json:"change"`
	Rule     string `json:"rule"`
	Restored bool   `json:"restored"`
	Error    string `json:"error,omitempty"`
}

// ErrNoSnapshot is returned by Compare when dir holds no complete snapshot:
// the attempt that was to take it never ran its work.
var ErrNoSnapshot = errors.New("no snapshot")

// Hash is the SHA-256 of the tree s describes: over its paths in byte
// order, one line each of "path NUL hash NUL mode NUL link". Only content,
// permission bits and link targets count, never times or git's state.
func (s *Snapshot) Hash() string {
	paths := make([]string, 0, len(s.Files))
	for p := range s.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		e := s.Files[p]
		fmt.Fprintf(h, "%s\x00%s\x00%o\x00%s\n", p, e.Hash, e.Mode, e.Link)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Change is one path that differs between two snapshots.
type Change struct {
	Path   string `json:"path"`
	Change string `json:"change"` // Created, Modified, Deleted or Mode
}

// Changes lists the paths that differ from before to after, in path order.
func Changes(before, after *Snapshot) []Change {
	paths := map[string]bool{}
	for p := range before.Files {
		paths[p] = true
	}
	for p := range after.Files {
		paths[p] = true
	}
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)
	var out []Change
	for _, p := range sorted {
		old, had := before.Files[p]
		cur, has := after.Files[p]
		if c := ChangeOf(old, had, cur, has); c != "" {
			out = append(out, Change{Path: p, Change: c})
		}
	}
	return out
}

// ChangeOf is the change from old (had: it existed) to cur (has: it
// exists): Created, Deleted, Modified, Mode, or "" for none.
func ChangeOf(old Entry, had bool, cur Entry, has bool) string {
	switch {
	case !had && !has:
		return ""
	case !had:
		return Created
	case !has:
		return Deleted
	case old.Hash != cur.Hash || old.Link != cur.Link:
		return Modified
	case old.Mode != cur.Mode:
		return Mode
	}
	return ""
}

// ErrCopyMismatch is returned by VerifyCopy when the copy of a file in a
// snapshot directory is missing or its content no longer has the hash the
// manifest records for it.
var ErrCopyMismatch = errors.New("copy does not match its record")

// State is a path's state in a tree: its entry, or absent (Exists false).
type State struct {
	Entry  Entry
	Exists bool
}

// Same reports whether a and b are the same state, as Changes compares.
func (a State) Same(b State) bool {
	return a.Exists == b.Exists && (!a.Exists || ChangeOf(a.Entry, true, b.Entry, true) == "")
}

// Describe is a one-line summary of violations for an attempt's error.
func Describe(vs []Violation) string {
	paths := make([]string, 0, len(vs))
	for _, v := range vs {
		paths = append(paths, v.Path)
	}
	const show = 5
	more := ""
	if len(paths) > show {
		more = fmt.Sprintf(" and %d more", len(paths)-show)
		paths = paths[:show]
	}
	return fmt.Sprintf("write violation: %d path(s) changed against the write rules: %s%s", len(vs), strings.Join(paths, ", "), more)
}

// RestoreTemp is the temporary file (relative, slash-separated) a restore
// with token writes p's content to before renaming it over p: in p's
// directory, named by the token and a hash of p, so that it is never a
// file of the work's and is the same for every restore of p with token.
func RestoreTemp(p, token string) string {
	h := sha256.Sum256([]byte(p))
	return path.Join(path.Dir(p), ".gogol-restore-"+token+"-"+hex.EncodeToString(h[:8]))
}

// CopyPath is where Take stored its copy of the file p in dir.
func CopyPath(dir, p string) string { return filepath.Join(dir, CopiesDir, filepath.FromSlash(p)) }
