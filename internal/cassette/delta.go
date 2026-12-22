package cassette

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"

	"github.com/gogol-ai/gogol/internal/snapshot"
)

// The tree delta of an attempt: the paths whose entry differs
// between its start tree and the tree its worker left, rebuilt from what
// the run stored and accepted only when the rebuilt tree hashes to the hash
// gogol recorded for it.

// runFiles reads a run's stored trees.
type runFiles struct {
	stateDir string
	runID    string
	// git reads the repository's objects and the trees and their records.
	git     Repository
	repo    string // a directory of the repository holding the run's objects
	workDir string // the run's working directory (worktree root + prefix)
	prefix  string
	// blobs caches the SHA-256 of git blobs, by blob id.
	blobs map[string]string
}

func (f *runFiles) runDir() string { return filepath.Join(f.stateDir, "runs", f.runID) }

func (f *runFiles) guardDir(task string, n int) string {
	return filepath.Join(f.runDir(), "guard", fmt.Sprintf("%s.%d", task, n))
}

func (f *runFiles) reviewDir(task string, n int) string {
	return filepath.Join(f.runDir(), "review", fmt.Sprintf("%s.%d", task, n))
}

func (f *runFiles) rollbackDir(task string, n int) string {
	return filepath.Join(f.runDir(), "rollback", fmt.Sprintf("%s.%d", task, n))
}

func (f *runFiles) anchorFile(task string, n int) string {
	return filepath.Join(f.runDir(), "anchors", fmt.Sprintf("%s.%d.json", task, n))
}

// rollbackChanges is the part of a rollback's changes.json export reads
// (engine.rollbackChanges).
type rollbackChanges struct {
	BaseAttempt    int     `json:"base_attempt"`
	BaseTreeSHA256 string  `json:"base_tree_sha256"`
	TreeBefore     string  `json:"tree_before"`
	EndTreeSHA256  *string `json:"end_tree_sha256"`
	Paths          []struct {
		Path   string          `json:"path"`
		Change string          `json:"change"`
		Before *snapshot.Entry `json:"before"`
		After  *snapshot.Entry `json:"after"`
	} `json:"paths"`
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// target is the hash of the tree attempt n of task left, in the order of
// D2: its end.json, its anchor, the rollback that undid it, its anchors
// file. "" when none is recorded.
func (f *runFiles) target(task string, n int, anchor string) string {
	if end, err := f.git.LoadSnapshot(filepath.Join(f.guardDir(task, n), "end.json")); err == nil {
		return end.Hash()
	}
	if anchor != "" {
		return anchor
	}
	var ch rollbackChanges
	if readJSON(filepath.Join(f.rollbackDir(task, n), "changes.json"), &ch) == nil && ch.EndTreeSHA256 != nil {
		return *ch.EndTreeSHA256
	}
	if snap, err := f.git.LoadSnapshot(f.anchorFile(task, n)); err == nil {
		return snap.Hash()
	}
	return ""
}

// contentFunc returns the content of the regular file p with entry e in a
// rebuilt tree, checked against e.Hash.
type contentFunc func(p string, e snapshot.Entry) ([]byte, error)

// rebuilt is a tree rebuilt from one source.
type rebuilt struct {
	source  string
	snap    *snapshot.Snapshot
	content contentFunc
}

// fromCopies reads content from the copies gogol keeps in snapshot-like
// directories (snapshot.CopyPath), the first whose content has the hash.
func fromCopies(dirs ...string) contentFunc {
	return func(p string, e snapshot.Entry) ([]byte, error) {
		for _, d := range dirs {
			if d == "" {
				continue
			}
			b, err := os.ReadFile(snapshot.CopyPath(d, p))
			if err == nil && sha256Hex(b) == e.Hash {
				return b, nil
			}
		}
		return nil, fmt.Errorf("no stored copy of %s with sha256 %s", p, short(e.Hash))
	}
}

// rebuild rebuilds the tree attempt n of task left from each source of D2
// in order and passes every one that hashes to target to accept, until
// accept returns nil (a source whose manifest matches but that
// lacks a needed copy, e.g. after a prune, falls through to the next). It
// returns the accepted source, nil when none was, with the reasons the
// others were not used.
func (f *runFiles) rebuild(ctx context.Context, task string, n int, commit, target string, accept func(*rebuilt) error) (*rebuilt, []string) {
	var tried []string
	own := f.guardDir(task, n)
	try := func(r *rebuilt, err error) *rebuilt {
		switch {
		case err != nil:
			tried = append(tried, err.Error())
			return nil
		case r == nil:
			return nil
		case r.snap.Hash() != target:
			tried = append(tried, fmt.Sprintf("%s: rebuilds tree %s, not %s", r.source, short(r.snap.Hash()), short(target)))
			return nil
		}
		if err := accept(r); err != nil {
			tried = append(tried, err.Error())
			return nil
		}
		return r
	}
	sources := []func() (*rebuilt, error){
		// 1. The review's copies.
		func() (*rebuilt, error) { return f.fromReview(task, n, own) },
		// 2. The rollback's evidence.
		func() (*rebuilt, error) { return f.fromRollback(task, n, own) },
		// 3. The run commit, from git objects.
		func() (*rebuilt, error) { return f.fromCommit(ctx, commit) },
		// 4. The next attempt's full copy.
		func() (*rebuilt, error) { return f.fromNext(task, n, own) },
		// 5. The live worktree.
		func() (*rebuilt, error) { return f.fromWorktree(ctx) },
	}
	for _, src := range sources {
		if r := try(src()); r != nil {
			return r, tried
		}
	}
	return nil, tried
}

func (f *runFiles) fromReview(task string, n int, own string) (*rebuilt, error) {
	dir := f.reviewDir(task, n)
	snap, err := f.git.LoadSnapshot(filepath.Join(dir, "tree.json"))
	if errors.Is(err, snapshot.ErrNoSnapshot) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("review: %v", err)
	}
	var base struct {
		BaseAttempt int `json:"base_attempt"`
	}
	baseDir := ""
	if readJSON(filepath.Join(dir, "base.json"), &base) == nil && base.BaseAttempt > 0 {
		baseDir = f.guardDir(task, base.BaseAttempt)
	}
	return &rebuilt{"review", snap, fromCopies(filepath.Join(dir, "after"), baseDir, own)}, nil
}

func (f *runFiles) fromRollback(task string, n int, own string) (*rebuilt, error) {
	dir := f.rollbackDir(task, n)
	var ch rollbackChanges
	err := readJSON(filepath.Join(dir, "changes.json"), &ch)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("rollback evidence: %v", err)
	}
	baseDir := f.guardDir(task, ch.BaseAttempt)
	base, err := f.git.LoadSnapshotDir(baseDir)
	if err != nil {
		return nil, fmt.Errorf("rollback evidence: task start (attempt %d): %v", ch.BaseAttempt, err)
	}
	snap := &snapshot.Snapshot{Files: map[string]snapshot.Entry{}}
	for p, e := range base.Files {
		snap.Files[p] = e
	}
	for _, p := range ch.Paths {
		if p.After == nil {
			delete(snap.Files, p.Path)
		} else {
			snap.Files[p.Path] = *p.After
		}
	}
	return &rebuilt{"rollback evidence", snap, fromCopies(filepath.Join(dir, "after"), baseDir, own)}, nil
}

// linkMode is the permission bits a symbolic link has on this system, as
// guard records them.
func linkMode() uint32 {
	if runtime.GOOS == "linux" {
		return 0o777
	}
	return 0o755
}

func (f *runFiles) fromCommit(ctx context.Context, commit string) (*rebuilt, error) {
	if commit == "" {
		return nil, nil
	}
	files, err := f.git.TreeFiles(ctx, f.repo, commit, f.prefix)
	if err != nil {
		return nil, fmt.Errorf("run commit %s: %v", short(commit), err)
	}
	if f.blobs == nil {
		f.blobs = map[string]string{}
	}
	var need []string
	for _, tf := range files {
		if _, ok := f.blobs[tf.Blob]; !ok && (tf.Mode == "100644" || tf.Mode == "100755" || tf.Mode == "120000") {
			need = append(need, tf.Blob)
			f.blobs[tf.Blob] = ""
		}
	}
	sort.Strings(need)
	links := map[string]string{}
	err = f.git.ReadBlobs(ctx, f.repo, need, func(id string, data []byte) error {
		f.blobs[id] = sha256Hex(data)
		if len(data) < 4096 {
			links[id] = string(data)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("run commit %s: %v", short(commit), err)
	}
	snap := &snapshot.Snapshot{Files: map[string]snapshot.Entry{}}
	for p, tf := range files {
		switch tf.Mode {
		case "100644":
			snap.Files[p] = snapshot.Entry{Hash: f.blobs[tf.Blob], Mode: 0o644}
		case "100755":
			snap.Files[p] = snapshot.Entry{Hash: f.blobs[tf.Blob], Mode: 0o755}
		case "120000":
			target, ok := links[tf.Blob]
			if !ok {
				var b []byte
				if err := f.git.ReadBlobs(ctx, f.repo, []string{tf.Blob}, func(_ string, d []byte) error { b = d; return nil }); err != nil {
					return nil, fmt.Errorf("run commit %s: %v", short(commit), err)
				}
				target = string(b)
			}
			snap.Files[p] = snapshot.Entry{Mode: linkMode(), Link: target}
		default:
			// A submodule or another kind gogol's tree does not list the
			// same way: the hash check rejects the source.
			snap.Files[p] = snapshot.Entry{Hash: "git mode " + tf.Mode, Mode: 0}
		}
	}
	content := func(p string, e snapshot.Entry) ([]byte, error) {
		tf, ok := files[p]
		if !ok {
			return nil, fmt.Errorf("run commit %s has no %s", short(commit), p)
		}
		var b []byte
		if err := f.git.ReadBlobs(ctx, f.repo, []string{tf.Blob}, func(_ string, d []byte) error { b = d; return nil }); err != nil {
			return nil, err
		}
		if sha256Hex(b) != e.Hash {
			return nil, fmt.Errorf("run commit %s: %s does not have sha256 %s", short(commit), p, short(e.Hash))
		}
		return b, nil
	}
	return &rebuilt{"run commit " + short(commit), snap, content}, nil
}

func (f *runFiles) fromNext(task string, n int, own string) (*rebuilt, error) {
	dir := f.guardDir(task, n+1)
	snap, err := f.git.LoadSnapshotDir(dir)
	if errors.Is(err, snapshot.ErrNoSnapshot) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("next attempt's snapshot: %v", err)
	}
	return &rebuilt{fmt.Sprintf("snapshot of attempt %d", n+1), snap, fromCopies(dir, own)}, nil
}

func (f *runFiles) fromWorktree(ctx context.Context) (*rebuilt, error) {
	if f.workDir == "" {
		return nil, nil
	}
	if fi, err := os.Stat(f.workDir); err != nil || !fi.IsDir() {
		return nil, nil
	}
	snap, err := f.git.Scan(ctx, f.workDir, f.stateDir)
	if err != nil {
		return nil, fmt.Errorf("worktree: %v", err)
	}
	content := func(p string, e snapshot.Entry) ([]byte, error) {
		if bad, err := f.git.LinkedParent(f.workDir, p); err != nil || bad != "" {
			return nil, fmt.Errorf("worktree: %s is not read through a link", p)
		}
		b, err := os.ReadFile(filepath.Join(f.workDir, filepath.FromSlash(p)))
		if err != nil {
			return nil, err
		}
		if sha256Hex(b) != e.Hash {
			return nil, fmt.Errorf("worktree: %s changed while it was read", p)
		}
		return b, nil
	}
	return &rebuilt{"worktree", snap, content}, nil
}

// delta lists the paths that differ from start to after, with both
// entries, and collects the after contents of regular files not already in
// have into blobs.
func delta(start *snapshot.Snapshot, r *rebuilt, have, blobs map[string][]byte) ([]DeltaEntry, error) {
	out := []DeltaEntry{}
	for _, c := range snapshot.Changes(start, r.snap) {
		d := DeltaEntry{Path: c.Path}
		if e, ok := start.Files[c.Path]; ok {
			d.Before = &e
		}
		if e, ok := r.snap.Files[c.Path]; ok {
			d.After = &e
			if e.Link == "" {
				_, had := have[e.Hash]
				if _, got := blobs[e.Hash]; !had && !got {
					b, err := r.content(c.Path, e)
					if err != nil {
						return nil, fmt.Errorf("%s: %v", r.source, err)
					}
					blobs[e.Hash] = b
				}
			}
		}
		out = append(out, d)
	}
	return out, nil
}

// entryOf describes the file at workDir/p as guard does: absent (nil), a
// symbolic link with its target, or a regular file with the SHA-256 of its
// content; any other kind is an error. A parent that is a link or a file is
// returned as bad.
func entryOf(links Links, workDir, p string) (e *snapshot.Entry, bad string, err error) {
	if bad, err := links.LinkedParent(workDir, p); err != nil || bad != "" {
		return nil, bad, err
	}
	full := filepath.Join(workDir, filepath.FromSlash(p))
	fi, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		t, err := os.Readlink(full)
		if err != nil {
			return nil, "", err
		}
		return &snapshot.Entry{Mode: uint32(fi.Mode().Perm()), Link: t}, "", nil
	case !fi.Mode().IsRegular():
		return nil, "", fmt.Errorf("%s is neither a regular file nor a symbolic link", p)
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return nil, "", err
	}
	s := sha256.Sum256(b)
	return &snapshot.Entry{Hash: hex.EncodeToString(s[:]), Mode: uint32(fi.Mode().Perm())}, "", nil
}

func sameEntry(a, b *snapshot.Entry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
