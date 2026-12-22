package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Identity is the author and committer of every run commit.
const (
	IdentityName  = "gogol"
	IdentityEmail = "gogol@localhost.invalid"
)

// commitConfig is passed to every git command of a commit: no hooks, no
// signing, no file system monitor or untracked cache deciding which files
// are seen, no identity from configuration needed, and objects and refs
// synced before the commit is used (git before 2.36 ignores core.fsync).
// The repository's other configuration (filters, attributes, autocrlf)
// applies on purpose: the commit is one of that repository.
var commitConfig = []string{
	"-c", "core.hooksPath=" + os.DevNull,
	"-c", "commit.gpgSign=false",
	"-c", "core.fsmonitor=false",
	"-c", "core.untrackedCache=false",
	"-c", "user.useConfigOnly=false",
	"-c", "core.fsync=committed",
}

// commitEnv is gogol's environment without variables that would point git
// at another repository, index or object store, plus gogol's identity.
func commitEnv(at time.Time) []string {
	env := gitEnv()
	date := fmt.Sprintf("@%d %s", at.Unix(), at.Format("-0700"))
	return append(env,
		"GIT_AUTHOR_NAME="+IdentityName, "GIT_AUTHOR_EMAIL="+IdentityEmail, "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME="+IdentityName, "GIT_COMMITTER_EMAIL="+IdentityEmail, "GIT_COMMITTER_DATE="+date)
}

// gitEnv is gogol's environment without variables that would point git at
// another repository, index or object store, or give it an identity or a
// date, and with terminal prompts off.
func gitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
			"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE", "GIT_TERMINAL_PROMPT":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0")
}

// gitc runs one git command of a commit in root.
func gitc(ctx context.Context, root string, env []string, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, commitConfig...), args...)...)
	cmd.Dir, cmd.Env = root, env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Commit commits the tree of the worktree at root on branch, which must be
// checked out there, with gogol's identity and msg. It returns
// the commit that holds the tree and whether Commit made it: when the tree
// equals that of the branch's head, no commit is made and the head is
// returned. Every tracked and untracked, not ignored file is compared by
// content (the index is rebuilt from HEAD without stat data first, which
// also drops whatever was staged). The branch is moved only if it still
// points where it pointed when Commit read it. at is the commit's date.
// Commit is Prepare followed by Publish.
func Commit(ctx context.Context, root, branch string, msg CommitMessage, at time.Time) (sha string, made bool, err error) {
	p, err := Prepare(ctx, root, branch, msg, at)
	if err != nil {
		return "", false, err
	}
	if err := Publish(ctx, root, branch, p, msg.Reflog()); err != nil {
		var pe *PublishError
		if errors.As(err, &pe) {
			return "", false, fmt.Errorf("branch %s moved while gogol committed: %w", branch, err)
		}
		return "", false, err
	}
	return p.Commit, !p.Unchanged, nil
}

// Prepare makes the commit of the worktree at root's tree on branch, as
// Commit does, without moving the branch. For a tree equal to that of the
// branch's head no commit is made: the result is Unchanged and its Commit
// is the head.
func Prepare(ctx context.Context, root, branch string, msg CommitMessage, at time.Time) (Prepared, error) {
	if err := Verify(ctx, root, branch); err != nil {
		return Prepared{}, err
	}
	env := commitEnv(at)
	old, err := gitc(ctx, root, env, "", "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil || old == "" {
		return Prepared{}, fmt.Errorf("branch %s names no commit", branch)
	}
	if _, err := gitc(ctx, root, env, "", "read-tree", old); err != nil {
		return Prepared{}, err
	}
	if _, err := gitc(ctx, root, env, "", "add", "-A", "--", ":/"); err != nil {
		return Prepared{}, err
	}
	tree, err := gitc(ctx, root, env, "", "write-tree")
	if err != nil {
		return Prepared{}, err
	}
	oldTree, err := gitc(ctx, root, env, "", "rev-parse", "--verify", old+"^{tree}")
	if err != nil {
		return Prepared{}, err
	}
	if tree == oldTree {
		return Prepared{Parent: old, Commit: old, Tree: tree, Unchanged: true}, nil
	}
	sha, err := gitc(ctx, root, env, msg.String(), "commit-tree", "--no-gpg-sign", tree, "-p", old, "-F", "-")
	if err != nil {
		return Prepared{}, err
	}
	return Prepared{Parent: old, Commit: sha, Tree: tree}, nil
}

// Publish is the last step of a run commit: it moves branch from p.Parent
// to p.Commit with a compare-and-swap, and is safe to repeat. The branch
// must exist and the worktree's HEAD must name it, whatever its head;
// then a head at p.Commit is published already, and a head at p.Parent
// with p.Commit present is moved. Anything else git confirms (another
// head, a missing branch, a detached HEAD or HEAD on another branch, a
// missing commit) is a *PublishError; a state git cannot confirm, ctx
// ended included, is a plain error, to be retried. For an Unchanged p
// only a head at p.Parent is accepted. reflog is the branch's reflog
// entry.
func Publish(ctx context.Context, root, branch string, p Prepared, reflog string) error {
	env := gitEnv()
	perr := &PublishError{Reason: ErrBranchMoved, Branch: branch, Parent: p.Parent, Commit: p.Commit}
	// Only what git confirms decides the attempt: a state that cannot be
	// read is an error, which leaves the judgement pending for a resume.
	st, err := readBranch(ctx, root, env, branch)
	if err != nil {
		return fmt.Errorf("publish %s on %s: %w", shortSHA(p.Commit), branch, err)
	}
	perr.Head, perr.HEAD = st.head, st.HEAD
	if st.head == "" || st.HEAD != branch {
		return perr
	}
	if st.head == p.Commit {
		return nil
	}
	exists, err := commitExists(ctx, root, env, p.Commit)
	if err != nil {
		return fmt.Errorf("publish %s on %s: %w", shortSHA(p.Commit), branch, err)
	}
	if !exists {
		perr.Reason = ErrCommitMissing
		return perr
	}
	if st.head != p.Parent {
		return perr
	}
	if beforeUpdateRef != nil {
		beforeUpdateRef()
	}
	if _, uerr := gitc(ctx, root, env, "", "update-ref", "-m", reflog, "refs/heads/"+branch, p.Commit, p.Parent); uerr != nil {
		// What the branch names now decides what the failure was: done at
		// P, branch_moved when it is confirmed elsewhere or gone, or HEAD
		// no longer names it. Still at O with HEAD on it (a lock, a full
		// disk) or unreadable, it is an error to retry.
		now, rerr := readBranch(ctx, root, env, branch)
		switch {
		case rerr != nil:
		case now.head == p.Commit:
			return nil
		case now.head != p.Parent || now.HEAD != branch:
			perr.Head, perr.HEAD = now.head, now.HEAD
			return perr
		}
		return fmt.Errorf("publish %s on %s: %w", shortSHA(p.Commit), branch, uerr)
	}
	return nil
}

// branchState is what git confirms about a branch and the worktree's HEAD:
// head is the branch's commit, "" when the branch does not exist; HEAD is
// the branch HEAD names, "detached" when it names none.
type branchState struct{ head, HEAD string }

// readBranch reads the branch and HEAD of the worktree at root, failing
// when git cannot say: an absent branch or a detached HEAD is only
// reported when git answers so.
func readBranch(ctx context.Context, root string, env []string, branch string) (branchState, error) {
	var st branchState
	ref := "refs/heads/" + branch
	// for-each-ref succeeds with no line for an absent ref.
	out, code, err := gitx(ctx, root, env, "", "for-each-ref", "--format=%(refname) %(objectname)", ref)
	if err != nil || code != 0 {
		return st, gitFailure("read branch "+branch, out, code, err)
	}
	for _, line := range strings.Split(out, "\n") {
		if name, sha, ok := strings.Cut(line, " "); ok && name == ref {
			st.head = sha
		}
	}
	// symbolic-ref --quiet exits 1, saying nothing, when HEAD is detached.
	out, code, err = gitx(ctx, root, env, "", "symbolic-ref", "--quiet", "HEAD")
	switch {
	case err == nil && code == 0:
		st.HEAD = strings.TrimPrefix(strings.TrimSpace(out), "refs/heads/")
	case err == nil && code == 1 && strings.TrimSpace(out) == "":
		st.HEAD = "detached"
	default:
		return st, gitFailure("read HEAD", out, code, err)
	}
	return st, nil
}

// commitExists reports whether sha names a commit object, failing when
// git cannot say. cat-file --batch-check answers "<sha> missing" for an
// absent object.
func commitExists(ctx context.Context, root string, env []string, sha string) (bool, error) {
	out, code, err := gitx(ctx, root, env, sha+"\n", "cat-file", "--batch-check")
	if err != nil || code != 0 {
		return false, gitFailure("look up commit "+shortSHA(sha), out, code, err)
	}
	fields := strings.Fields(out)
	switch {
	case len(fields) == 2 && fields[1] == "missing":
		return false, nil
	case len(fields) == 3 && fields[0] == sha:
		return fields[1] == "commit", nil
	}
	return false, gitFailure("look up commit "+shortSHA(sha), out, code, nil)
}

// gitx runs git as gitc does and returns its stdout, which alone is
// parsed, and its exit status; stderr is only kept for a failure's
// message. err is set when git did not run to an exit of its own: it
// could not start, or ctx ended.
func gitx(ctx context.Context, root string, env []string, stdin string, args ...string) (string, int, error) {
	if err := ctx.Err(); err != nil {
		return "", -1, err
	}
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, commitConfig...), args...)...)
	cmd.Dir, cmd.Env = root, env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cerr := ctx.Err(); cerr != nil {
		return "", -1, cerr
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return "", -1, err
	}
	code := cmd.ProcessState.ExitCode()
	if code != 0 {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", code, fmt.Errorf("git exited %d: %s", code, msg)
		}
	}
	return strings.TrimSpace(stdout.String()), code, nil
}

// gitFailure is the error of a git command whose answer decides nothing.
func gitFailure(what, out string, code int, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s: git exited %d: %s", what, code, out)
}

// beforeUpdateRef is called by tests between the commit and the branch
// update.
var beforeUpdateRef func()

// Head returns the commit branch names in the repository of root.
func Head(ctx context.Context, root, branch string) (string, error) {
	out, err := run(ctx, root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil || strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("branch %s names no commit", branch)
	}
	return strings.TrimSpace(out), nil
}

// HeadTrailers returns the trailers of the commit ref names: the "Key:
// value" lines of the last paragraph of its message, read from `git
// cat-file commit` without git's configurable trailer parsing.
func HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error) {
	out, err := run(ctx, root, "cat-file", "commit", ref)
	if err != nil {
		return nil, err
	}
	return parseTrailers(out), nil
}

// parseTrailers reads the trailers of a raw commit object.
func parseTrailers(raw string) map[string]string {
	_, body, ok := strings.Cut(raw, "\n\n")
	out := map[string]string{}
	if !ok {
		return out
	}
	paras := strings.Split(strings.TrimRight(body, "\n"), "\n\n")
	if len(paras) < 2 {
		return out // a subject alone has no trailers
	}
	last := paras[len(paras)-1]
	for _, line := range strings.Split(last, "\n") {
		k, v, ok := strings.Cut(line, ": ")
		if !ok || k == "" || strings.ContainsAny(k, " \t") {
			return map[string]string{} // not a trailer block
		}
		out[k] = strings.TrimSpace(v)
	}
	return out
}

// IsAncestor reports whether commit sha is contained in ref (is ref or one
// of its ancestors). An unknown sha is not contained.
func IsAncestor(ctx context.Context, root, sha, ref string) (bool, error) {
	if _, err := run(ctx, root, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return false, nil
	}
	cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", sha, ref)
	cmd.Dir = root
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
