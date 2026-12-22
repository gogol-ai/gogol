// Package worktree creates, inspects and removes the git worktree a run
// works in. It shells out to git with an argument vector, never a
// shell string, to read the repository, to add a worktree and its branch,
// to remove them again, and to make run commits: gogol's own
// commits of a verified tree on the run's branch inside the run's worktree,
// never on another branch or in the operator's checkout. Landing a run
// adds the land commit on the run's branch and the fast-forward
// of the operator's current branch to it, which only the operator's
// explicit `gogol land` asks for. It never merges otherwise, never pushes
// or resets, and never force-deletes a branch except on proven integration
// (RemoveWith), with a compare-and-swap on its tip.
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

// run runs git in dir and returns its standard output. A failure carries
// git's own message.
func run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("git %s: %s", args[0], msg)
	}
	return stdout.String(), nil
}

// Inspect reports on dir for the start of a run in a worktree. It fails if
// git cannot run, dir is not inside a git work tree, or HEAD names no
// commit (an empty repository). Uncommitted changes are not an error here:
// they are listed in the result, and the caller decides.
func Inspect(ctx context.Context, dir string) (*Info, error) {
	return inspect(ctx, dir)
}

// InspectReadOnly is Inspect that leaves the repository as it was: its
// git status takes no optional lock, so it does not refresh the index's
// stat cache and rewrite .git/index (gogol doctor).
func InspectReadOnly(ctx context.Context, dir string) (*Info, error) {
	return inspect(ctx, dir, "--no-optional-locks")
}

// inspect is Inspect whose git status gets the git options opts.
func inspect(ctx context.Context, dir string, opts ...string) (*Info, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, errors.New("git is not on PATH")
	}
	if out, err := run(ctx, dir, "rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(out) != "true" {
		return nil, fmt.Errorf("%s is not inside a git work tree", dir)
	}
	out, err := run(ctx, dir, "rev-parse", "--show-toplevel", "--show-prefix")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 1 || lines[0] == "" {
		return nil, fmt.Errorf("%s is not inside a git work tree", dir)
	}
	info := &Info{Top: lines[0]}
	if len(lines) > 1 {
		info.Prefix = strings.Trim(lines[1], "/")
	}
	head, err := run(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(head) == "" {
		return nil, errors.New("HEAD does not name a commit (a repository without commits has nothing to make a worktree from)")
	}
	info.Head = strings.TrimSpace(head)
	if info.Prefix != "" {
		// Only what HEAD holds is in the worktree.
		if _, err := run(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD:"+info.Prefix); err != nil {
			return nil, fmt.Errorf("directory %s is not in HEAD, so it would not exist in the worktree", info.Prefix)
		}
	}
	if info.Tracked, info.Untracked, err = statusWith(ctx, info.Top, opts...); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(info.Top, ".gitmodules")); err == nil {
		info.Submodules = true
	}
	return info, nil
}

// status lists the changed tracked paths and the untracked, not ignored
// ones of the work tree at dir, relative to its top level.
func status(ctx context.Context, dir string) (tracked, untracked []string, err error) {
	return statusWith(ctx, dir)
}

// statusWith is status with git options before the command.
func statusWith(ctx context.Context, dir string, opts ...string) (tracked, untracked []string, err error) {
	out, err := run(ctx, dir, append(opts, "status", "--porcelain=v1", "-z", "--untracked-files=normal")...)
	if err != nil {
		return nil, nil, err
	}
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		xy, path := f[:2], f[3:]
		switch {
		case xy == "??":
			untracked = append(untracked, path)
		case xy == "!!":
		default:
			tracked = append(tracked, path)
			if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
				i++ // the entry after a rename or copy is its source path
			}
		}
	}
	return tracked, untracked, nil
}

// ErrBranchExists is returned by Create for a branch that is already there.
var ErrBranchExists = errors.New("branch already exists")

// Create adds a worktree at path, checked out from commit on the new branch
// branch, in the repository whose top level is top. It refuses to reuse an
// existing branch. path must not exist.
func Create(ctx context.Context, top, path, branch, commit string) error {
	if _, err := run(ctx, top, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		return fmt.Errorf("%w: %s", ErrBranchExists, branch)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create worktrees directory: %w", err)
	}
	_, err := run(ctx, top, "worktree", "add", "-b", branch, path, commit)
	return err
}

// Verify checks that root is still the git worktree of a run: the
// directory exists, is the top level of a linked worktree, and has branch
// checked out. The error says what is wrong.
func Verify(ctx context.Context, root, branch string) error {
	fi, err := os.Stat(root)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("worktree %s does not exist", root)
	}
	top, err := run(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("%s is no longer a git worktree", root)
	}
	if !samePath(strings.TrimSpace(top), root) {
		return fmt.Errorf("%s is no longer the top level of a git worktree (git finds %s)", root, strings.TrimSpace(top))
	}
	gitDir, common, err := dirs(ctx, root)
	if err != nil {
		return err
	}
	if samePath(gitDir, common) {
		return fmt.Errorf("%s is a main checkout, not a linked worktree", root)
	}
	cur, err := run(ctx, root, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return fmt.Errorf("worktree %s does not have branch %s checked out (HEAD is detached)", root, branch)
	}
	if got := strings.TrimSpace(cur); got != branch {
		return fmt.Errorf("worktree %s has branch %s checked out, not %s", root, got, branch)
	}
	return nil
}

// dirs returns the absolute git directory of the work tree at root and the
// common git directory of its repository.
func dirs(ctx context.Context, root string) (gitDir, common string, err error) {
	out, err := run(ctx, root, "rev-parse", "--git-dir", "--git-common-dir")
	if err != nil {
		return "", "", err
	}
	l := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(l) != 2 {
		return "", "", fmt.Errorf("git rev-parse: unexpected output %q", out)
	}
	abs := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		return p
	}
	return abs(l[0]), abs(l[1]), nil
}

// samePath reports whether a and b are the same path once symbolic links
// are resolved.
func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// Dirty lists the paths of root with uncommitted changes: tracked changes
// and untracked files that are not ignored.
func Dirty(ctx context.Context, root string) ([]string, error) {
	tracked, untracked, err := status(ctx, root)
	return append(tracked, untracked...), err
}

// Remove removes the worktree at root, which must be the worktree of branch
// (Verify), and then deletes the branch with `git branch -d`, which refuses
// a branch that is not fully merged: that branch is kept and reported. A
// worktree with uncommitted changes is refused with *ErrDirty unless force
// is set.
func Remove(ctx context.Context, root, branch string, force bool) (Removed, error) {
	return RemoveWith(ctx, root, branch, RemoveOptions{Force: force})
}

// RemoveWith is Remove with the proofs of integration: a branch is
// force-deleted if a land record names its tip (as the
// fast-forwarded commit, or as the source of a squash) and the landed
// commit is still in the landed branch; otherwise `git branch -d` is tried, and when it
// refuses, the branch is force-deleted only if every path it changed since
// its base has the tip's entry in the target; the
// deletion is a compare-and-swap on the tip read before the proofs.
// Otherwise the branch is kept and Removed says why.
func RemoveWith(ctx context.Context, root, branch string, o RemoveOptions) (Removed, error) {
	if err := Verify(ctx, root, branch); err != nil {
		return Removed{}, err
	}
	if !o.Force {
		if paths, err := Dirty(ctx, root); err != nil {
			return Removed{}, err
		} else if len(paths) > 0 {
			return Removed{}, &ErrDirty{Paths: paths}
		}
	}
	_, common, err := dirs(ctx, root)
	if err != nil {
		return Removed{}, err
	}
	var res Removed
	if res.Tip, err = Head(ctx, root, branch); err != nil {
		return Removed{}, err
	}
	res.Target, res.TargetCommit = target(ctx, root, common, o.From)
	args := []string{"--git-dir=" + common, "worktree", "remove"}
	if o.Force {
		args = append(args, "--force")
	}
	// From outside the worktree, which is about to go.
	if _, err := run(ctx, filepath.Dir(common), append(args, "--", root)...); err != nil {
		return Removed{}, err
	}
	// A land record that still holds is checked first, so the output names
	// the landing even where git branch -d would also accept the branch.
	// A squash record proves it by its source; a merge commit
	// has the tip as second parent, so git branch -d judges it.
	if o.Landed != nil && o.Landed.Proves(res.Tip) && o.Landed.Branch != "" {
		if in, err := isAncestorIn(ctx, common, o.Landed.Commit, "refs/heads/"+o.Landed.Branch); err == nil && in {
			res.Proof, res.Landed = ProofLanded, o.Landed
		}
	}
	if res.Proof == "" {
		if _, err := run(ctx, filepath.Dir(common), "--git-dir="+common, "branch", "-d", "--", branch); err == nil {
			res.BranchDeleted, res.Proof = true, ProofMerged
			return res, nil
		}
	}
	if res.Proof == "" && o.BaseCommit != "" && res.TargetCommit != "" {
		if _, err := revParse(ctx, common, o.BaseCommit); err == nil {
			in, err := Integrated(ctx, common, o.BaseCommit, res.Tip, res.TargetCommit)
			if err != nil {
				res.BranchKept = fmt.Sprintf("its integration could not be checked: %v", err)
				return res, nil
			}
			res.Compared, res.DifferingCount = in.Compared, len(in.Differing)
			res.Differing = in.Differing[:min(len(in.Differing), 10)]
			if in.Proven {
				res.Proof = ProofContent
			}
		}
	}
	if res.Proof == "" {
		res.BranchKept = keptReason(res, o)
		return res, nil
	}
	if beforeDelete != nil {
		beforeDelete()
	}
	if err := DeleteBranch(ctx, common, branch, res.Tip); err != nil {
		res.Proof, res.Landed, res.Moved = "", nil, true
		res.BranchKept = "the branch moved while gogol checked it"
		return res, nil
	}
	res.BranchDeleted = true
	return res, nil
}

// beforeDelete is called by tests between the proof and the deletion.
var beforeDelete func()

// keptReason says why an unproven branch is kept.
func keptReason(res Removed, o RemoveOptions) string {
	where := res.Target
	if res.TargetCommit != "" {
		where += " at " + short(res.TargetCommit)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "not merged into %s", where)
	if o.Landed == nil {
		b.WriteString(", not landed")
	} else {
		b.WriteString(", its land record no longer matches it")
	}
	switch {
	case o.BaseCommit == "":
	case res.Compared == 0:
		b.WriteString(", and it has no changes since its base")
	default:
		fmt.Fprintf(&b, ", and %d of the %d paths it changed differ there: %s", res.DifferingCount, res.Compared, list(res.Differing, 10))
		if res.DifferingCount > len(res.Differing) {
			fmt.Fprintf(&b, " (and %d more)", res.DifferingCount-len(res.Differing))
		}
	}
	return b.String()
}

// target is the branch and commit the proofs judge against: the current
// branch of the checkout containing from when it is a checkout of the
// repository of common, not the worktree at root and not on a gogol/
// branch; else the main checkout's HEAD.
func target(ctx context.Context, root, common, from string) (name, commit string) {
	if from != "" {
		if c, err := Checkout(ctx, from); err == nil && samePath(c.CommonDir, common) && !samePath(c.Top, root) &&
			c.Branch != "" && !strings.HasPrefix(c.Branch, BranchPrefix) {
			return c.Branch, c.Head
		}
	}
	name = "HEAD"
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+common, "symbolic-ref", "-q", "--short", "HEAD")
	cmd.Env = gitEnv()
	if out, err := cmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		name = strings.TrimSpace(string(out))
	}
	commit, _ = revParse(ctx, common, "HEAD")
	return name, commit
}
