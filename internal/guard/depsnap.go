package guard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The functions below serve a group's dependency snapshots: a read-only
// copy of the tree a dependency's run was recorded with, made for one
// launch of a dependent member, and checked against its manifest without
// git wherever the dependency is used.

// Files of a dependency snapshot's root.
const (
	DepManifestName = "snapshot.json"
	depTreeName     = "tree"
)

// DepManifest is what a dependency snapshot records about itself: whose
// tree it holds and every file and link of it, as the evidence anchor
// records them.
type DepManifest struct {
	Member string           `json:"member"`
	RunID  string           `json:"run_id"`
	Tree   string           `json:"tree_sha256"`
	Files  map[string]Entry `json:"files"`
}

// DepTree is the directory of a snapshot's root that holds the copy: the
// directory a dependent member's tasks are given.
func DepTree(root string) string { return filepath.Join(root, depTreeName) }

// SnapshotError says why a dependency snapshot cannot be made or is not
// intact: the path concerned (slash-separated, relative to the copy; empty
// for the snapshot as a whole) and the reason. More holds the further
// differences a verification found, at most maxDiffs in all.
type SnapshotError struct {
	Path   string
	Reason string
	More   []*SnapshotError
	// Omitted counts the differences found beyond those named.
	Omitted int
}

// maxDiffs is how many differences a verification names.
const maxDiffs = 10

func (e *SnapshotError) Error() string {
	one := func(e *SnapshotError) string {
		if e.Path == "" {
			return e.Reason
		}
		return e.Path + ": " + e.Reason
	}
	out := one(e)
	for _, m := range e.More {
		out += "; " + one(m)
	}
	if e.Omitted > 0 {
		out += fmt.Sprintf("; and %d more", e.Omitted)
	}
	return out
}

func snapErr(p, format string, a ...any) error {
	return &SnapshotError{Path: p, Reason: fmt.Sprintf(format, a...)}
}

// treeDirs are the directories a tree of these paths has: every proper
// prefix of a path, and "" for the top.
func treeDirs(files map[string]Entry) map[string]bool {
	dirs := map[string]bool{"": true}
	for p := range files {
		// CheckTree refuses an absolute path before this runs; "/" ends
		// the walk all the same.
		for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	return dirs
}

// CheckTree refuses a tree a snapshot cannot hold, or whose tree hash
// would not tell it from another tree: every path must be relative, clean,
// inside the tree and free of line breaks and NUL; every file must have a
// content hash of 64 hex digits and permission bits only; every link a
// target free of line breaks and NUL and no content hash. Then the links
// must keep to CheckLinks. It is checked on the scan before a launch is
// recorded, before a snapshot is written, and on a manifest before
// anything in it is used.
func CheckTree(files map[string]Entry) error {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		e := files[p]
		if reason := pathReason(p); reason != "" {
			return snapErr(strconv.Quote(p), "%s", reason)
		}
		switch {
		case e.Mode&^0o777 != 0:
			return snapErr(p, "mode %o is more than permission bits", e.Mode)
		case e.Link != "" && e.Hash != "":
			return snapErr(p, "a link with a content hash")
		case e.Link != "" && strings.ContainsAny(e.Link, "\n\x00"):
			return snapErr(p, "link to %q: a line break or NUL in its target, which the tree hash could not tell from another tree", e.Link)
		case e.Link == "" && !isSHA256Hex(e.Hash):
			return snapErr(p, "a file without a content hash of 64 hex digits")
		}
	}
	return CheckLinks(files)
}

func pathReason(p string) string {
	switch {
	case p == "" || p == ".":
		return "an empty path"
	case strings.ContainsAny(p, "\n\x00"):
		return "a line break or NUL in the path, which the tree hash could not tell from another tree"
	case strings.HasPrefix(p, "/"):
		return "an absolute path"
	case p == ".." || strings.HasPrefix(p, "../"):
		return "a path that leaves the tree"
	case path.Clean(p) != p:
		return "a path that is not clean"
	}
	return ""
}

func isSHA256Hex(h string) bool {
	if len(h) != 64 {
		return false
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// CheckLinks refuses a tree with a link that would lead out of it: every
// link's target must be relative and, followed one component at a time
// from the link's directory, never leave the tree, pass before its last
// component only through directories of the tree (never a file, a link or
// a name the tree does not hold), and end at a file, link or directory of
// the tree. Cleaning a target first would not do: with d -> ".", the target
// "d/.." cleans to "." but leads to the tree's parent.
func CheckLinks(files map[string]Entry) error {
	dirs := treeDirs(files)
	paths := make([]string, 0, len(files))
	for p, e := range files {
		if e.Link != "" {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		if reason := linkReason(files, dirs, p, files[p].Link); reason != "" {
			return snapErr(p, "link to %q: %s", files[p].Link, reason)
		}
	}
	return nil
}

func linkReason(files map[string]Entry, dirs map[string]bool, p, target string) string {
	if strings.HasPrefix(target, "/") {
		return "an absolute target"
	}
	var stack []string
	if d := path.Dir(p); d != "." {
		stack = strings.Split(d, "/")
	}
	var names []string
	for _, c := range strings.Split(target, "/") {
		if c != "" {
			names = append(names, c)
		}
	}
	if len(names) == 0 {
		return "an empty target"
	}
	for i, c := range names {
		switch c {
		case ".":
			continue
		case "..":
			if len(stack) == 0 {
				return "it leaves the tree"
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, c)
		if i == len(names)-1 {
			break
		}
		cur := strings.Join(stack, "/")
		if !dirs[cur] {
			switch e, ok := files[cur]; {
			case ok && e.Link != "":
				return fmt.Sprintf("it goes on through the link %s", cur)
			case ok:
				return fmt.Sprintf("it goes on through the file %s", cur)
			default:
				return fmt.Sprintf("it goes through %s, which is not a directory of the tree", cur)
			}
		}
	}
	end := strings.Join(stack, "/")
	if dirs[end] {
		return ""
	}
	if _, ok := files[end]; ok {
		if strings.HasSuffix(target, "/") {
			return fmt.Sprintf("%s is not a directory", end)
		}
		return ""
	}
	if end == ".git" || strings.HasPrefix(end, ".git/") {
		return "it names git's own files, which a snapshot does not hold"
	}
	return fmt.Sprintf("it names %s, which the tree does not hold (an ignored or unlisted file, or nothing)", end)
}

// WriteDepSnapshot makes a dependency snapshot at root from srcDir, whose
// files snap describes (a Scan of srcDir whose hash is the recorded tree):
// every regular file copied and checked against its entry, every link made
// as a link, each file's permission bits without write bits, every
// directory without write bits, and the manifest written before the
// directories are closed. root must not exist. A link that breaks
// CheckLinks, or a file that changed since snap was taken, fails it. A
// snapshot that WriteDepSnapshot made is used only after VerifyDepSnapshot.
func WriteDepSnapshot(srcDir string, snap *Snapshot, root, member, runID string) error {
	if err := CheckTree(snap.Files); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		return fmt.Errorf("create the snapshot's directory: %w", err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		return fmt.Errorf("create the snapshot %s: %w", root, err)
	}
	tree := DepTree(root)
	if err := os.Mkdir(tree, 0o700); err != nil {
		return err
	}
	paths := make([]string, 0, len(snap.Files))
	for p := range snap.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		want := snap.Files[p]
		dst := filepath.Join(tree, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return snapErr(p, "cannot create its directory: %v", err)
		}
		if want.Link != "" {
			if err := os.Symlink(want.Link, dst); err != nil {
				return snapErr(p, "cannot make the link: %v", err)
			}
			continue
		}
		if err := copyChecked(srcDir, p, dst, want); err != nil {
			return err
		}
	}
	m := DepManifest{Member: member, RunID: runID, Tree: snap.Hash(), Files: snap.Files}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := filepath.Join(root, DepManifestName+".tmp")
	if err := writeFileSync(tmp, b); err != nil {
		return fmt.Errorf("write the snapshot's manifest: %w", err)
	}
	if err := os.Chmod(tmp, 0o444); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(root, DepManifestName)); err != nil {
		return fmt.Errorf("write the snapshot's manifest: %w", err)
	}
	return closeDirs(root)
}

// copyChecked copies srcDir/p to dst, created new (a second path that
// differs only in case on a case-insensitive file system fails here),
// hashing what it copies, and requires the entry want; the copy gets
// want's permission bits without write bits.
func copyChecked(srcDir, p, dst string, want Entry) error {
	if bad, err := linkedParent(srcDir, p); err != nil {
		return snapErr(p, "%v", err)
	} else if bad != "" {
		return snapErr(p, "changed since the tree was checked: %s is no longer a directory", bad)
	}
	src := filepath.Join(srcDir, filepath.FromSlash(p))
	fi, err := os.Lstat(src)
	if err != nil {
		return snapErr(p, "changed since the tree was checked: %v", err)
	}
	if !fi.Mode().IsRegular() {
		return snapErr(p, "changed since the tree was checked: no longer a regular file")
	}
	in, err := os.Open(src)
	if err != nil {
		return snapErr(p, "cannot be read: %v", err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return snapErr(p, "another path of the tree was already copied to the same place (paths that differ only in case on a case-insensitive file system?)")
	}
	if err != nil {
		return snapErr(p, "cannot be copied: %v", err)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(h, out), in); err != nil {
		out.Close()
		return snapErr(p, "cannot be copied: %v", err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return snapErr(p, "cannot be copied: %v", err)
	}
	if err := out.Close(); err != nil {
		return snapErr(p, "cannot be copied: %v", err)
	}
	got := Entry{Hash: hex.EncodeToString(h.Sum(nil)), Mode: uint32(fi.Mode().Perm())}
	if got != want {
		return snapErr(p, "changed since the tree was checked")
	}
	if err := os.Chmod(dst, readOnly(want.Mode)); err != nil {
		return snapErr(p, "cannot set its mode: %v", err)
	}
	return nil
}

func readOnly(mode uint32) fs.FileMode { return fs.FileMode(mode).Perm() &^ 0o222 }

// closeDirs removes the write bits of every directory under root, root
// included, the deepest first.
func closeDirs(root string) error {
	var dirs []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	}); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], 0o555); err != nil {
			return fmt.Errorf("close %s: %w", dirs[i], err)
		}
	}
	return nil
}

// VerifyDepSnapshot checks that root is an intact dependency snapshot of
// the tree want: its manifest present, naming want and hashing to it, and
// its copy holding exactly the manifest's files and links, each file with
// its content and its permission bits without write bits, each link with
// its target and within CheckLinks, and every directory of the copy, its
// top included, without write bits and, but for an empty top with an empty
// manifest, holding a path of the manifest. root itself must be a
// directory, not a link, and the manifest a regular file, both without
// write bits. The directories above root are not checked: they are the
// state directory of the member that owns the snapshot. It runs no git.
// The error is a *SnapshotError naming the first difference and up to
// maxDiffs-1 more.
func VerifyDepSnapshot(root, want string) error {
	rfi, err := os.Lstat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return snapErr("", "%s does not exist", root)
	case err != nil:
		return snapErr("", "%s cannot be read: %v", root, err)
	case rfi.Mode()&fs.ModeSymlink != 0:
		return snapErr("", "%s is a link, not a snapshot's directory", root)
	case !rfi.IsDir():
		return snapErr("", "%s is not a snapshot: it is not a directory", root)
	}
	manifest := filepath.Join(root, DepManifestName)
	mfi, err := os.Lstat(manifest)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return snapErr("", "%s is not a snapshot: it has no %s", root, DepManifestName)
	case err != nil:
		return snapErr("", "its manifest cannot be read: %v", err)
	case !mfi.Mode().IsRegular():
		return snapErr("", "its manifest %s is not a regular file", manifest)
	}
	b, err := os.ReadFile(manifest)
	if err != nil {
		return snapErr("", "its manifest cannot be read: %v", err)
	}
	var m DepManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return snapErr("", "its manifest cannot be read: %v", err)
	}
	if m.Files == nil {
		m.Files = map[string]Entry{}
	}
	if m.Tree != want {
		return snapErr("", "its manifest names the tree %s, required %s", m.Tree, want)
	}
	if err := CheckTree(m.Files); err != nil {
		return err
	}
	if got := (&Snapshot{Files: m.Files}).Hash(); got != want {
		return snapErr("", "its manifest's files hash to %s, not to the tree %s it names", got, want)
	}
	dirs := treeDirs(m.Files)
	tree := DepTree(root)
	fi, err := os.Lstat(tree)
	if err != nil || !fi.IsDir() {
		return snapErr("", "it has no directory %s", depTreeName)
	}
	seen := map[string]bool{}
	// The first maxDiffs differences are kept; the others only counted.
	var diffs []*SnapshotError
	omitted := 0
	diff := func(p, format string, a ...any) {
		if len(diffs) >= maxDiffs {
			omitted++
			return
		}
		diffs = append(diffs, &SnapshotError{Path: p, Reason: fmt.Sprintf(format, a...)})
	}
	if perm := rfi.Mode().Perm(); perm&0o222 != 0 {
		diff("", "its directory %s has a write bit (%o)", root, perm)
	}
	if perm := mfi.Mode().Perm(); perm&0o222 != 0 {
		diff("", "its manifest %s has a write bit (%o)", manifest, perm)
	}
	err = filepath.WalkDir(tree, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(tree, full)
		if err != nil {
			return err
		}
		p := filepath.ToSlash(rel)
		if p == "." {
			p = ""
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			name := p
			if name == "" {
				name = depTreeName + "/"
			}
			if mode.Perm()&0o222 != 0 {
				diff(name, "a directory with a write bit (%o)", mode.Perm())
			}
			if !dirs[p] {
				diff(name, "a directory the manifest does not hold")
				return fs.SkipDir
			}
		case mode&fs.ModeSymlink != 0:
			e, ok := m.Files[p]
			if !ok || e.Link == "" {
				diff(p, "a link the manifest does not hold")
				return nil
			}
			seen[p] = true
			target, err := os.Readlink(full)
			if err != nil {
				return err
			}
			if target != e.Link {
				diff(p, "a link to %q, the manifest records %q", target, e.Link)
			}
		case mode.IsRegular():
			e, ok := m.Files[p]
			if !ok || e.Link != "" {
				diff(p, "a file the manifest does not hold")
				return nil
			}
			seen[p] = true
			if mode.Perm() != readOnly(e.Mode) {
				diff(p, "mode %o, required %o", mode.Perm(), readOnly(e.Mode))
			}
			h, err := hashFile(full)
			if err != nil {
				return err
			}
			if h != e.Hash {
				diff(p, "its content differs from the manifest's")
			}
		default:
			diff(p, "neither a file, a link nor a directory")
		}
		return nil
	})
	if err != nil {
		return snapErr("", "it cannot be read: %v", err)
	}
	if len(seen) != len(m.Files) {
		paths := make([]string, 0, len(m.Files))
		for p := range m.Files {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			if !seen[p] {
				diff(p, "missing")
			}
		}
	}
	if len(diffs) == 0 {
		return nil
	}
	first := diffs[0]
	first.More, first.Omitted = diffs[1:], omitted
	return first
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// OpenForRemoval gives every directory under root, root included, its
// owner's write bit back, so that root can be removed. gogol does not
// remove snapshots itself; this is for tests and for the operator's
// command a leftover names.
func OpenForRemoval(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, 0o755)
		}
		return nil
	})
}
