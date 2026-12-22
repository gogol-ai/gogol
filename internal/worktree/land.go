package worktree

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Landing a run: the operator's checkout is inspected, the run's
// branch tip is fast-forwarded into its current branch, and an integrated
// branch can be proven so before it is force-deleted.

// readConfig is passed to git commands that read a work tree's state: no
// file system monitor or untracked cache deciding which files are seen.
var readConfig = []string{"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false"}

// runc runs git in dir with readConfig and the sanitised environment
// (gitEnv) and returns its standard output, trimmed. A failure carries
// git's own message.
func runc(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, readConfig...), args...)...)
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

// firstCommand is the git subcommand in args, skipping global options.
func firstCommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-c":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return "git"
}

// Checkout inspects the checkout containing dir.
func Checkout(ctx context.Context, dir string) (*CheckoutInfo, error) {
	out, err := runc(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(out) == "" {
		return nil, fmt.Errorf("%s is not inside a git work tree", dir)
	}
	c := &CheckoutInfo{Top: strings.TrimSpace(out)}
	if c.GitDir, c.CommonDir, err = dirs(ctx, c.Top); err != nil {
		return nil, err
	}
	if ref, err := runc(ctx, c.Top, "symbolic-ref", "-q", "HEAD"); err == nil {
		if r := strings.TrimSpace(ref); strings.HasPrefix(r, "refs/heads/") {
			c.Branch = strings.TrimPrefix(r, "refs/heads/")
		}
	}
	head, err := runc(ctx, c.Top, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(head) == "" {
		return nil, fmt.Errorf("HEAD of %s names no commit", c.Top)
	}
	c.Head = strings.TrimSpace(head)
	if c.Tracked, c.Untracked, err = statusAll(ctx, c.Top); err != nil {
		return nil, err
	}
	ops := []struct{ file, name string }{
		{"MERGE_HEAD", "merge"}, {"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"},
		{"rebase-merge", "rebase"}, {"rebase-apply", "rebase"},
	}
	args := []string{"rev-parse"}
	for _, op := range ops {
		args = append(args, "--git-path", op.file)
	}
	paths, err := runc(ctx, c.Top, args...)
	if err != nil {
		return nil, err
	}
	for i, p := range strings.Split(strings.TrimRight(paths, "\n"), "\n") {
		if i >= len(ops) {
			break
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(c.Top, p)
		}
		if _, err := os.Lstat(p); err == nil {
			c.InProgress = ops[i].name
			break
		}
	}
	if v, err := runc(ctx, c.Top, "config", "--bool", "--get", "merge.verifySignatures"); err == nil && strings.TrimSpace(v) == "true" {
		c.VerifySignatures = true
	}
	return c, nil
}

// statusAll lists the changed tracked paths and every untracked, not
// ignored file of the work tree at dir.
func statusAll(ctx context.Context, dir string) (tracked, untracked []string, err error) {
	out, err := runc(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return nil, nil, err
	}
	return parseStatus(out)
}

// parseStatus reads `git status --porcelain=v1 -z` output.
func parseStatus(out string) (tracked, untracked []string, err error) {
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

// SameRepository reports whether the work trees at a and b belong to one
// repository: their common git directories are the same once symbolic
// links are resolved.
func SameRepository(ctx context.Context, a, b string) (bool, error) {
	_, ca, err := dirs(ctx, a)
	if err != nil {
		return false, err
	}
	_, cb, err := dirs(ctx, b)
	if err != nil {
		return false, err
	}
	return samePath(ca, cb), nil
}

// CommonDir is the common git directory of the repository of the work
// tree at dir.
func CommonDir(ctx context.Context, dir string) (string, error) {
	_, c, err := dirs(ctx, dir)
	return c, err
}

// ErrMoved is returned by FastForward when the checkout's branch is not
// where the caller checked it, and by DeleteBranch when the branch moved.
var ErrMoved = errors.New("the branch moved")

// FastForward moves branch, checked out at top at commit from, to commit
// to by fast-forward, updating the index and files: one `git merge
// --ff-only` with hooks off (no post-merge or reference-transaction hook
// runs), no autostash, and the sanitised environment. git refuses before
// writing anything when a local change or an untracked file would be
// overwritten, and moves the branch only from the head it read (a
// compare-and-swap). Afterwards HEAD must be to.
//
// action, when not empty, is recorded as the reflog action of the move
// (LandAction): MovedBy finds it later.
func FastForward(ctx context.Context, top, branch, from, to, action string) error {
	ref, err := runc(ctx, top, "symbolic-ref", "-q", "HEAD")
	if err != nil || strings.TrimSpace(ref) != "refs/heads/"+branch {
		return fmt.Errorf("%w: %s no longer has %s checked out", ErrMoved, top, branch)
	}
	if head, err := runc(ctx, top, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil || strings.TrimSpace(head) != from {
		return fmt.Errorf("%w: %s is no longer at %s", ErrMoved, branch, short(from))
	}
	if beforeMerge != nil {
		beforeMerge()
	}
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, readConfig...),
		"-c", "core.hooksPath="+os.DevNull, "merge", "--ff-only", "--no-autostash", "--no-stat", "-q", to)...)
	cmd.Dir, cmd.Env = top, gitEnv()
	if action != "" {
		cmd.Env = append(cmd.Env, "GIT_REFLOG_ACTION="+action)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git merge: %s", msg)
	}
	head, err := runc(ctx, top, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(head) != to {
		return fmt.Errorf("after the fast-forward HEAD is %s, not %s", short(strings.TrimSpace(head)), short(to))
	}
	return nil
}

// MovedBy reports whether the reflog of branch in dir shows a move to
// commit made with the reflog action: the trace a landing leaves in the
// repository itself, written with the move. A repository that keeps no
// reflog, or has expired the entry, shows none.
func MovedBy(ctx context.Context, dir, branch, commit, action string) (bool, error) {
	out, err := runc(ctx, dir, "log", "-g", "--format=%H %gs", "refs/heads/"+branch, "--")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		if sha, subject, ok := strings.Cut(line, " "); ok && sha == commit && strings.HasPrefix(subject, action+":") {
			return true, nil
		}
	}
	return false, nil
}

// beforeMerge is called by tests just before FastForward runs git merge.
var beforeMerge func()

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// eachChangedPath calls fn with every path whose entry (mode or object)
// differs between the trees of commits a and b, renames as a deletion and
// an addition, streamed from `git diff-tree -r -z --no-renames
// --name-only`: plumbing, which reads no diff configuration.
func eachChangedPath(ctx context.Context, gitDir, a, b string, fn func(string)) error {
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+gitDir, "diff-tree", "-r", "-z", "--no-renames", "--name-only", a, b)
	cmd.Env = gitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r := bufio.NewReader(out)
	for {
		p, err := r.ReadString(0)
		if p = strings.TrimSuffix(p, "\x00"); p != "" {
			fn(p)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			_ = cmd.Wait()
			return err
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git diff-tree: %s", strings.TrimSpace(stderr.String()+" "+err.Error()))
	}
	return nil
}

// ChangedPaths lists the paths whose entry differs between commits a and b
// (eachChangedPath).
func ChangedPaths(ctx context.Context, gitDir, a, b string) ([]string, error) {
	var out []string
	err := eachChangedPath(ctx, gitDir, a, b, func(p string) { out = append(out, p) })
	return out, err
}

// Integration is what Integrated found.
type Integration struct {
	// Proven: every path the branch changed since its base has the tip's
	// mode and object in the target, and it changed at least one.
	Proven bool
	// Compared is the number of paths the branch changed since its base.
	Compared int
	// Differing are those of them whose entry differs in the target.
	Differing []string
}

// Integrated proves by content that the changes of a branch from base to
// tip are in target: with C the paths changed between base and
// tip and D those that differ between tip and target, it is proven iff C
// is not empty and no path is in both. Entries are compared by mode and
// object id, so content, executable bit, symlink target and submodule
// commit all count; a rename needs the old path absent and the new one
// present in target.
func Integrated(ctx context.Context, gitDir, base, tip, target string) (Integration, error) {
	changed := map[string]bool{}
	if err := eachChangedPath(ctx, gitDir, base, tip, func(p string) { changed[p] = true }); err != nil {
		return Integration{}, err
	}
	res := Integration{Compared: len(changed)}
	if err := eachChangedPath(ctx, gitDir, tip, target, func(p string) {
		if changed[p] {
			res.Differing = append(res.Differing, p)
		}
	}); err != nil {
		return Integration{}, err
	}
	res.Proven = res.Compared > 0 && len(res.Differing) == 0
	return res, nil
}

// DeleteBranch deletes branch in the repository of gitDir only if it still
// points at tip, as `git branch -D` would (ref and reflog), without hooks.
// A branch that moved is kept and ErrMoved returned.
func DeleteBranch(ctx context.Context, gitDir, branch, tip string) error {
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+gitDir, "-c", "core.hooksPath="+os.DevNull,
		"update-ref", "-m", "gogol: worktree remove", "-d", "refs/heads/"+branch, tip)
	cmd.Env = gitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", ErrMoved, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// isAncestorIn is IsAncestor in the repository of gitDir.
func isAncestorIn(ctx context.Context, gitDir, sha, ref string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+gitDir, "cat-file", "-e", sha+"^{commit}")
	cmd.Env = gitEnv()
	if cmd.Run() != nil {
		return false, nil
	}
	cmd = exec.CommandContext(ctx, "git", "--git-dir="+gitDir, "merge-base", "--is-ancestor", sha, ref)
	cmd.Env = gitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &ee) && ee.ExitCode() == 1:
		return false, nil
	}
	return false, fmt.Errorf("git merge-base: %s", strings.TrimSpace(stderr.String()+" "+err.Error()))
}

// revParse resolves rev to a full commit hash in the repository of gitDir.
func revParse(ctx context.Context, gitDir, rev string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return "", fmt.Errorf("%s names no commit", rev)
	}
	return strings.TrimSpace(string(out)), nil
}

// RevParse resolves rev in the repository of the work tree at dir.
func RevParse(ctx context.Context, dir, rev string) (string, error) {
	out, err := runc(ctx, dir, "rev-parse", "--verify", "--quiet", rev)
	if err != nil || strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("%s does not resolve", rev)
	}
	return strings.TrimSpace(out), nil
}

// CountCommits is the number of commits in to that are not in from.
func CountCommits(ctx context.Context, dir, from, to string) (int, error) {
	out, err := runc(ctx, dir, "rev-list", "--count", from+".."+to)
	if err != nil {
		return 0, err
	}
	var n int
	_, err = fmt.Sscan(strings.TrimSpace(out), &n)
	return n, err
}

// CurrentBranch is the branch checked out in dir, "" for a detached HEAD.
func CurrentBranch(ctx context.Context, dir string) (string, error) {
	ref, err := runc(ctx, dir, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil {
		// Exit 1 without output is a detached HEAD.
		if _, herr := runc(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD"); herr == nil {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(ref), nil
}
