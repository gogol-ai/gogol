package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Temporary detached worktrees for gogol verify: a checkout
// of a commit outside every working directory, with no branch, where checks
// are re-run; and the read-only plumbing verify needs to compare commits.

// detachedConfig is passed to every git command that adds, checks out or
// cleans a temporary worktree: no hooks (gogol runs no repository code),
// no file system monitor or untracked cache. Filters and attributes apply
// on purpose: it is that repository's checkout.
var detachedConfig = []string{
	"-c", "core.hooksPath=" + os.DevNull,
	"-c", "core.fsmonitor=false",
	"-c", "core.untrackedCache=false",
}

// gitd runs git with detachedConfig and the sanitised environment in dir.
func gitd(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, detachedConfig...), args...)...)
	cmd.Dir, cmd.Env = dir, gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("git %s: %s", firstCommand(args), msg)
	}
	return stdout.String(), nil
}

// AddDetached adds a worktree at path in the repository of top, detached
// at sha, with nothing checked out yet (CheckoutClean fills it).
func AddDetached(ctx context.Context, top, path, sha string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	_, err := gitd(ctx, top, "worktree", "add", "--detach", "--no-checkout", path, sha)
	return err
}

// CheckoutClean makes the worktree at path hold exactly commit sha: a
// forced detached checkout, then every untracked and ignored file removed,
// so that nothing a previous step left (build output, caches) remains.
func CheckoutClean(ctx context.Context, path, sha string) error {
	if _, err := gitd(ctx, path, "checkout", "--quiet", "--detach", "--force", sha); err != nil {
		return err
	}
	_, err := gitd(ctx, path, "clean", "-ffdxq")
	return err
}

// RemoveDetached removes the worktree at path from the repository of top
// and from disk: `git worktree remove --force`, else the directory is
// deleted and git's record of it pruned. A path already gone is pruned.
func RemoveDetached(ctx context.Context, top, path string) error {
	if _, err := os.Stat(path); err == nil {
		if _, err := gitd(ctx, top, "worktree", "remove", "--force", "--force", path); err == nil {
			return nil
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	_, err := gitd(ctx, top, "worktree", "prune")
	return err
}

// PruneLeftovers removes every temporary worktree named tree/ one level
// below dir (dir/<anything>/tree), as RemoveDetached does: those of earlier
// verifies of a run that were killed.
func PruneLeftovers(ctx context.Context, top, dir string) error {
	matches, err := filepath.Glob(filepath.Join(dir, "*", "tree"))
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range matches {
		if _, err := gitd(ctx, top, "worktree", "remove", "--force", "--force", m); err != nil {
			if err := os.RemoveAll(m); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if _, err := gitd(ctx, top, "worktree", "prune"); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// DiffRaw lists the entries that differ between the trees of commits a and
// b in the repository of dir, renames as a deletion and an addition, from
// `git diff-tree -r -z --no-renames --raw`: plumbing, which reads no diff
// configuration, with modes and object ids, so content, executable bit and
// symlink target all count.
func DiffRaw(ctx context.Context, dir, a, b string) ([]RawChange, error) {
	out, err := runc(ctx, dir, "diff-tree", "-r", "-z", "--no-renames", "--raw", "--no-abbrev", a, b)
	if err != nil {
		return nil, err
	}
	return parseRaw(out)
}

// parseRaw reads the -z output of diff-tree --raw: ":old new oid oid S\0path\0".
func parseRaw(out string) ([]RawChange, error) {
	var res []RawChange
	parts := strings.Split(out, "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		head, path := parts[i], parts[i+1]
		if head == "" {
			break
		}
		f := strings.Fields(strings.TrimPrefix(head, ":"))
		if len(f) != 5 || f[4] == "" {
			return nil, fmt.Errorf("git diff-tree: unexpected entry %q", head)
		}
		res = append(res, RawChange{Path: path, OldMode: f[0], NewMode: f[1], OldID: f[2], NewID: f[3], Status: f[4][0]})
	}
	return res, nil
}

// Contains reports whether the repository of dir has commit sha.
func Contains(ctx context.Context, dir, sha string) bool {
	if sha == "" {
		return false
	}
	_, err := runc(ctx, dir, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// TopLevel is the top of the work tree containing dir.
func TopLevel(ctx context.Context, dir string) (string, error) {
	out, err := runc(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Prefix is dir's path inside its work tree, slash-separated, "" at the top.
func Prefix(ctx context.Context, dir string) (string, error) {
	out, err := runc(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(strings.TrimSpace(out), "/"), nil
}

// Blob returns the content of path in commit sha, in the repository of dir.
func Blob(ctx context.Context, dir, sha, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "cat-file", "blob", sha+":"+path)
	cmd.Dir, cmd.Env = dir, gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git cat-file: %s", strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// FirstParents lists the first-parent ancestors of tip, tip first, down to
// but not including base (all of them when base is "" or not an ancestor).
func FirstParents(ctx context.Context, dir, tip, base string) ([]string, error) {
	args := []string{"rev-list", "--first-parent", tip}
	if base != "" {
		if in, err := IsAncestor(ctx, dir, base, tip); err == nil && in {
			args = append(args, "^"+base)
		}
	}
	out, err := runc(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// ResolveCommit resolves rev to a full commit hash in the repository of dir.
func ResolveCommit(ctx context.Context, dir, rev string) (string, error) {
	out, err := runc(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil || strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("%s names no commit", rev)
	}
	return strings.TrimSpace(out), nil
}

// MainTree returns the main working tree of the repository dir belongs to:
// the first entry of `git worktree list --porcelain`, which names it
// whichever worktree asks. It is the checkout the operator works in, where
// ignored local files live that a linked worktree does not have.
func MainTree(ctx context.Context, dir string) (string, error) {
	out, err := gitd(ctx, dir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	for _, f := range strings.Split(out, "\x00") {
		if p, ok := strings.CutPrefix(f, "worktree "); ok && p != "" {
			return p, nil
		}
	}
	return "", errors.New("git worktree list names no working tree")
}
