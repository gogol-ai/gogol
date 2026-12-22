package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"
)

// Snapshot builds a dangling commit of the worktree at root:
// tip's tree with the working subdirectory subdir ("" for the top)
// replaced by its tracked and untracked, not ignored files as they are on
// disk, exclude (a path relative to subdir, "" for none: the state
// directory) left as in tip, and tip as its only parent. It uses the
// temporary index file index (an absolute path outside the worktree's git
// directory), which it removes; it never writes the worktree's own index,
// HEAD, files, any ref or reflog: only objects in the object store. paths
// are those that differ from tip inside subdir; when there are none, no
// commit is made and commit is "". at is the commit's date.
func Snapshot(ctx context.Context, root, tip, subdir, exclude string, msg CommitMessage, at time.Time, index string) (commit, tree string, paths []string, err error) {
	if !strings.HasPrefix(index, "/") {
		return "", "", nil, fmt.Errorf("the snapshot index %s is not an absolute path", index)
	}
	defer func() {
		for _, p := range []string{index, index + ".lock"} {
			if rerr := os.Remove(p); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) && err == nil {
				err = rerr
			}
		}
	}()
	env := append(commitEnv(at), "GIT_INDEX_FILE="+index, "GIT_OPTIONAL_LOCKS=0")
	if _, err := gitc(ctx, root, env, "", "read-tree", tip); err != nil {
		return "", "", nil, err
	}
	spec := ":/"
	if subdir != "" {
		spec = ":(top)" + subdir
	}
	args := []string{"add", "-A", "--", spec}
	if exclude != "" {
		args = append(args, ":(top,exclude)"+path.Join(subdir, exclude))
	}
	if _, err := gitc(ctx, root, env, "", args...); err != nil {
		return "", "", nil, err
	}
	if tree, err = gitc(ctx, root, env, "", "write-tree"); err != nil {
		return "", "", nil, err
	}
	diff := []string{"diff-tree", "-r", "-z", "--no-renames", "--name-only", tip, tree}
	if subdir != "" {
		diff = append(diff, "--", subdir)
	}
	out, err := gitc(ctx, root, env, "", diff...)
	if err != nil {
		return "", "", nil, err
	}
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return "", tree, nil, nil
	}
	if commit, err = gitc(ctx, root, env, msg.String(), "commit-tree", "--no-gpg-sign", tree, "-p", tip, "-F", "-"); err != nil {
		return "", "", nil, err
	}
	return commit, tree, paths, nil
}

// DirtyNoLock is Dirty without git's optional locks: `git
// --no-optional-locks status`, which never rewrites the worktree's index
// to refresh its stat data.
func DirtyNoLock(ctx context.Context, root string) ([]string, error) {
	tracked, untracked, err := statusWith(ctx, root, "--no-optional-locks")
	return append(tracked, untracked...), err
}
