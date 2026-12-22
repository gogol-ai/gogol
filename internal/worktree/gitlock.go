package worktree

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Git is held off a worktree while gogol takes an attempt's checkpoint or
// undoes an interrupted attempt: gogol holds git's own
// lock files of the branch ref, of the worktree's HEAD and of its index,
// so that every git command that takes one of them before it writes fails
// before it changes anything. Writers that do not use these locks are not
// stopped.

// ReadBranch reads branch and HEAD in the worktree at root, failing when
// git cannot say (the confirmed reading of Publish): an absent branch
// (Head "") or a detached HEAD is only reported when git answers so.
func ReadBranch(ctx context.Context, root, branch string) (BranchState, error) {
	st, err := readBranch(ctx, root, gitEnv(), branch)
	return BranchState{Head: st.head, HEAD: st.HEAD}, err
}

// RefFormat is the ref store of the repository at root: "files" or
// "reftable". A git too old to know the question keeps refs in files.
func RefFormat(ctx context.Context, root string) (string, error) {
	out, code, err := gitx(ctx, root, gitEnv(), "", "rev-parse", "--show-ref-format")
	if err != nil || code != 0 {
		return "", gitFailure("read the ref format", out, code, err)
	}
	switch out = strings.TrimSpace(out); out {
	case "--show-ref-format":
		// Echoed by a git that does not know the option: before reftable.
		return "files", nil
	case "":
		return "", fmt.Errorf("read the ref format: git gave no answer")
	}
	return out, nil
}

// gitDirs are the worktree's own git directory, which holds its HEAD and
// index, and the repository's common directory, which holds its refs.
type gitDirs struct{ own, common string }

func readGitDirs(ctx context.Context, root string) (gitDirs, error) {
	out, code, err := gitx(ctx, root, gitEnv(), "", "rev-parse", "--absolute-git-dir", "--git-common-dir")
	if err != nil || code != 0 {
		return gitDirs{}, gitFailure("find the git directory", out, code, err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
		return gitDirs{}, fmt.Errorf("find the git directory: unexpected answer %q", out)
	}
	d := gitDirs{own: lines[0], common: lines[1]}
	if !filepath.IsAbs(d.common) {
		d.common = filepath.Join(root, d.common)
	}
	return d, nil
}

// ResetIndex writes the index of the worktree at root to the tree of
// head without changing any file: `git read-tree <head>` into a temporary
// index, renamed over the index. It never takes index.lock, so it works
// while gogol holds it. The temporary index has a name of its own for each
// call, of run's private files: git writes it through a lock file of its
// own, which a git killed while it wrote leaves behind, so a later call
// must not need that name, and StaleLocks removes both.
func ResetIndex(ctx context.Context, root, head, run string) error {
	dirs, err := readGitDirs(ctx, root)
	if err != nil {
		return err
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Errorf("write the index for %s: %w", shortSHA(head), err)
	}
	tmp := filepath.Join(dirs.own, "gogol-"+run+"-index-"+hex.EncodeToString(b)+".tmp")
	env := append(gitEnv(), "GIT_INDEX_FILE="+tmp)
	if out, code, err := gitx(ctx, root, env, "", "read-tree", head); err != nil || code != 0 {
		_ = os.Remove(tmp)
		return gitFailure("write the index for "+shortSHA(head), out, code, err)
	}
	if err := os.Rename(tmp, filepath.Join(dirs.own, "index")); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write the index for %s: %w", shortSHA(head), err)
	}
	return nil
}

// lockOwner parses a lock file's content; ok is false for one gogol did
// not write.
func lockOwner(b []byte) (LockOwner, bool) {
	s := string(b)
	if !strings.HasSuffix(s, "\n") {
		return LockOwner{}, false
	}
	f := strings.Fields(s)
	if len(f) != 5 || f[0] != "gogol" || (f[1] != "checkpoint" && f[1] != "rollback") {
		return LockOwner{}, false
	}
	n, err := strconv.Atoi(f[4])
	if err != nil {
		return LockOwner{}, false
	}
	return LockOwner{Purpose: f[1], Run: f[2], Task: f[3], Attempt: n}, true
}

// lockFile is one of the three locks: its name in hooks and messages, the
// directory its private file is prepared in, and its path.
type lockFile struct{ name, dir, path string }

func lockFiles(dirs gitDirs, branch string) []lockFile {
	return []lockFile{
		{"index", dirs.own, filepath.Join(dirs.own, "index.lock")},
		{"HEAD", dirs.own, filepath.Join(dirs.own, "HEAD.lock")},
		{"branch", dirs.common, filepath.Join(dirs.common, "refs", "heads", filepath.FromSlash(branch)+".lock")},
	}
}

// privatePath is the file lock name of owner is prepared in. It names the
// task and attempt as well as the run: the branch's lock is prepared in the
// repository's common git directory, which the lanes of one run share, so
// two lanes taking their locks at once must not prepare the same file.
func privatePath(dir string, owner LockOwner, name string) string {
	return filepath.Join(dir, fmt.Sprintf("gogol-%s-%s-%d-%s.tmp", owner.Run, owner.Task, owner.Attempt, name))
}

// privateFiles lists the private files of run in dir, whatever their task
// and attempt: those of its locks, its temporary indexes, and the lock
// files git left beside one of those (ResetIndex).
func privateFiles(dir, run string) ([]string, error) {
	var out []string
	for _, pat := range []string{"gogol-" + run + "-*.tmp", "gogol-" + run + "-*.tmp.lock"} {
		m, err := filepath.Glob(filepath.Join(dir, pat))
		if err != nil {
			return nil, err
		}
		out = append(out, m...)
	}
	return out, nil
}

// ForeignLockError is a lock file gogol did not write: git, or a person,
// holds it. gogol never removes it.
type ForeignLockError struct{ Path string }

func (e *ForeignLockError) Error() string {
	return fmt.Sprintf("git's lock file %s exists and was not written by gogol: a git command may be running in the worktree, or one was killed and left it; gogol leaves it alone", e.Path)
}

// GitLocks are lock files gogol holds.
type GitLocks struct {
	owner LockOwner
	held  []string
}

// LockGit takes the lock files of branch, of HEAD and of the index of the
// worktree at root, the index first. Each is prepared
// under a private name in the same git directory and published by a hard
// link, which never replaces a file, so a crash leaves no lock file, or a
// complete one, and at most a private file. hook, if set, is called after
// each private file is written ("lock:prepared:<name>") and after each
// lock is published ("lock:linked:<name>"). A lock file that exists fails
// with *ForeignLockError, after releasing those taken.
func LockGit(ctx context.Context, root, branch string, owner LockOwner, hook func(point string)) (*GitLocks, error) {
	dirs, err := readGitDirs(ctx, root)
	if err != nil {
		return nil, err
	}
	l := &GitLocks{owner: owner}
	for _, f := range lockFiles(dirs, branch) {
		if err := l.take(f, hook); err != nil {
			if rerr := l.Release(); rerr != nil {
				err = errors.Join(err, rerr)
			}
			return nil, err
		}
	}
	return l, nil
}

func (l *GitLocks) take(f lockFile, hook func(string)) error {
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return fmt.Errorf("lock %s: %w", f.path, err)
	}
	private := privatePath(f.dir, l.owner, f.name)
	if err := os.WriteFile(private, []byte(lockContent(l.owner)), 0o644); err != nil {
		return fmt.Errorf("lock %s: %w", f.path, err)
	}
	if hook != nil {
		hook("lock:prepared:" + f.name)
	}
	if err := os.Link(private, f.path); err != nil {
		_ = os.Remove(private)
		if errors.Is(err, fs.ErrExist) {
			return &ForeignLockError{Path: f.path}
		}
		return fmt.Errorf("lock %s (gogol publishes its lock files with a hard link, which this file system may refuse): %w", f.path, err)
	}
	l.held = append(l.held, f.path)
	if hook != nil {
		hook("lock:linked:" + f.name)
	}
	if err := os.Remove(private); err != nil {
		return fmt.Errorf("lock %s: remove %s: %w", f.path, private, err)
	}
	return nil
}

// Release removes the lock files l holds that still hold its content, the
// last taken first.
func (l *GitLocks) Release() error {
	if l == nil {
		return nil
	}
	var errs []error
	for i := len(l.held) - 1; i >= 0; i-- {
		p := l.held[i]
		b, err := os.ReadFile(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("release %s: %w", p, err))
			continue
		}
		if string(b) != lockContent(l.owner) {
			errs = append(errs, fmt.Errorf("release %s: it no longer holds gogol's lock", p))
			continue
		}
		if err := os.Remove(p); err != nil {
			errs = append(errs, fmt.Errorf("release %s: %w", p, err))
		}
	}
	l.held = nil
	return errors.Join(errs...)
}

// StaleLocks removes the lock files of branch, HEAD and the index of the
// worktree at root that name run, and the private files of run, as left by
// a gogol that died holding them. It returns the paths it removed and the
// lock files that are not gogol's, which it never removes.
func StaleLocks(ctx context.Context, root, branch, run string) (removed, foreign []string, err error) {
	dirs, err := readGitDirs(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	privates := map[string][]string{}
	for _, f := range lockFiles(dirs, branch) {
		if _, seen := privates[f.dir]; !seen {
			if privates[f.dir], err = privateFiles(f.dir, run); err != nil {
				return nil, nil, err
			}
		}
		for _, p := range privates[f.dir] {
			if err := os.Remove(p); err == nil {
				removed = append(removed, p)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return removed, foreign, err
			}
		}
		b, err := os.ReadFile(f.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, foreign, err
		}
		o, ours := lockOwner(b)
		if !ours {
			foreign = append(foreign, f.path)
			continue
		}
		if o.Run != run {
			continue // another run's: its own resume removes it
		}
		if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, foreign, err
		}
		removed = append(removed, f.path)
	}
	return removed, foreign, nil
}

// HeldLocks lists the lock files of branch, HEAD and the index of the
// worktree at root that exist, gogol's or not, for status.
func HeldLocks(ctx context.Context, root, branch string) ([]string, error) {
	dirs, err := readGitDirs(ctx, root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range lockFiles(dirs, branch) {
		if _, err := os.Lstat(f.path); err == nil {
			out = append(out, f.path)
		}
	}
	return out, nil
}

// IndexMatches reports whether the index of the worktree at root holds
// exactly the tree of head, reading it without taking its lock.
func IndexMatches(ctx context.Context, root, head string) (bool, error) {
	out, code, err := gitx(ctx, root, gitEnv(), "", "diff-index", "--cached", "--quiet", "--no-renames", head, "--")
	switch {
	case err == nil && code == 0:
		return true, nil
	case err == nil && code == 1:
		return false, nil
	}
	return false, gitFailure("compare the index with "+shortSHA(head), out, code, err)
}
