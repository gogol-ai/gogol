package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Candidates of a gated landing: the commit `gogol land --squash`
// or `--merge` will land, built from git objects alone (a merged tree and a
// dangling commit), so that nothing of the operator's or the run's changes
// before the gate passed.

var gitVersionRE = regexp.MustCompile(`^git version (\d+)\.(\d+)(?:\.(\d+))?`)

// ParseGitVersion reads the output of `git version`: "git version 2.56.1",
// "git version 2.38.0.windows.1", "git version 2.39.3 (Apple Git-146)".
func ParseGitVersion(out string) (major, minor int, err error) {
	m := gitVersionRE.FindStringSubmatch(strings.TrimSpace(out))
	if m == nil {
		return 0, 0, fmt.Errorf("cannot read the git version from %q", strings.TrimSpace(out))
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	return major, minor, nil
}

// GitVersionAtLeast returns nil when the installed git is at least
// major.minor, else an error wrapping ErrGitTooOld that names both
// versions and what is missing.
func GitVersionAtLeast(ctx context.Context, major, minor int) error {
	cmd := exec.CommandContext(ctx, "git", "version")
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("git version: %v", err)
	}
	return versionAtLeast(string(out), major, minor)
}

func versionAtLeast(out string, major, minor int) error {
	ma, mi, err := ParseGitVersion(out)
	if err != nil {
		return err
	}
	if ma > major || (ma == major && mi >= minor) {
		return nil
	}
	return fmt.Errorf("%w: %s is installed, and landing by squash or merge commit needs git %d.%d or later "+
		"(git merge-tree --write-tree, which merges without a checkout)", ErrGitTooOld, strings.TrimSpace(out), major, minor)
}

// MergeTree merges the commits head and source in the repository of top
// without touching any ref, index or work tree: `git merge-tree
// --write-tree --no-messages -z --name-only`, hooks off, in the sanitised
// environment. It writes only objects. A clean merge gives the merged
// tree; a conflicted one the conflicted paths (each once, in git's order)
// and no error. The merge base is git's; rename detection, merge drivers
// and attributes are the repository's configuration.
func MergeTree(ctx context.Context, top, head, source string) (tree string, conflicts []string, err error) {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, readConfig...),
		"-c", "core.hooksPath="+os.DevNull, "merge-tree", "--write-tree", "--no-messages", "-z", "--name-only", head, source)...)
	cmd.Dir, cmd.Env = top, gitEnv()
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee) && ee.ExitCode() == 1:
	default:
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", nil, fmt.Errorf("git merge-tree: %s", msg)
	}
	fields := strings.Split(stdout.String(), "\x00")
	if len(fields) == 0 || fields[0] == "" {
		return "", nil, fmt.Errorf("git merge-tree wrote no tree")
	}
	tree = fields[0]
	if err == nil {
		return tree, nil, nil
	}
	seen := map[string]bool{}
	for _, p := range fields[1:] {
		if p != "" && !seen[p] {
			seen[p] = true
			conflicts = append(conflicts, p)
		}
	}
	if len(conflicts) == 0 {
		return "", nil, fmt.Errorf("git merge-tree reported a conflict and named no path")
	}
	return tree, conflicts, nil
}

// CommitTreeCandidate makes a commit of tree with parents and msg, with
// gogol's identity and the date at, in the repository of top, without
// moving any ref (no update-ref, no reflog): a dangling commit until a
// fast-forward lands it. The same inputs give the same commit.
func CommitTreeCandidate(ctx context.Context, top, tree string, parents []string, msg CommitMessage, at time.Time) (string, error) {
	args := []string{"commit-tree", "--no-gpg-sign", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return gitc(ctx, top, commitEnv(at), msg.String(), append(args, "-F", "-")...)
}

// CommitterDate is the committer date of commit sha in the repository of
// dir, with its recorded offset.
func CommitterDate(ctx context.Context, dir, sha string) (time.Time, error) {
	out, err := runc(ctx, dir, "show", "-s", "--format=%cI", sha)
	if err != nil {
		return time.Time{}, err
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(out))
	if err != nil {
		return time.Time{}, fmt.Errorf("cannot read the committer date of %s: %v", short(sha), err)
	}
	return t, nil
}

// FindCandidate looks in the first-parent history of head, down to but not
// including base, for the newest candidate commit of run: the
// trace of a landing that moved the branch and died before its record.
func FindCandidate(ctx context.Context, top, base, head, run string) (sha, kind string, ok bool, err error) {
	args := []string{"log", "--first-parent", "-z", "--format=%H%n%B", head}
	if base != "" {
		args = append(args, "^"+base)
	}
	out, err := runc(ctx, top, args...)
	if err != nil {
		return "", "", false, err
	}
	for _, rec := range strings.Split(out, "\x00") {
		id, body, found := strings.Cut(strings.TrimLeft(rec, "\n"), "\n")
		if !found || id == "" {
			continue
		}
		if k, match := IsCandidateCommit(parseTrailers("commit\n\n"+body), run); match {
			return id, k, true, nil
		}
	}
	return "", "", false, nil
}
