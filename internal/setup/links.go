//go:build unix

package setup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gogol-ai/gogol/internal/guard"
)

// Nested git repositories are not files, so the tree hash does not cover
// them, while a commit of the whole checkout (git add -A) records each as
// a gitlink: a repository git does not ignore becomes a new one, and a
// submodule checked out at another commit changes its own. links reads
// what such a commit would record, without looking into the repositories.

// links is, by path, the commit a commit of the checkout would record for
// each nested repository, and the one HEAD records there ("" for none).
type links struct {
	would, head map[string]string
}

// noCommit stands for a nested repository without a commit.
const noCommit = "(no commit)"

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s in %s: %w: %s", args[0], dir, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// gitlinks parses "mode ... sha<sep>path" records and keeps the gitlinks.
func gitlinks(out string, shaField int) map[string]string {
	m := map[string]string{}
	for _, rec := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) <= shaField || f[0] != "160000" {
			continue
		}
		m[path] = f[shaField]
	}
	return m
}

func scanLinks(ctx context.Context, root string) (links, error) {
	l := links{would: map[string]string{}}
	tree, err := gitOut(ctx, root, "ls-tree", "-r", "-z", "HEAD")
	if err != nil {
		return l, err
	}
	l.head = gitlinks(tree, 2)
	staged, err := gitOut(ctx, root, "ls-files", "-z", "--stage")
	if err != nil {
		return l, err
	}
	for p, sha := range gitlinks(staged, 1) {
		l.would[p] = sha
	}
	others, err := gitOut(ctx, root, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return l, err
	}
	for _, p := range strings.Split(others, "\x00") {
		// A nested repository is listed as "dir/": git does not look into it.
		if strings.HasSuffix(p, "/") {
			l.would[strings.TrimSuffix(p, "/")] = noCommit
		}
	}
	for p := range l.would {
		dir := filepath.Join(root, filepath.FromSlash(p))
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			// No directory there: a commit drops the entry.
			delete(l.would, p)
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
			// A directory that is not checked out: a commit keeps what
			// the index holds.
			continue
		}
		l.would[p] = noCommit
		if sha, err := gitOut(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil && strings.TrimSpace(sha) != "" {
			l.would[p] = strings.TrimSpace(sha)
		}
	}
	return l, nil
}

// differing lists the nested repositories a commit of the checkout would
// record otherwise than HEAD does.
func (l links) differing() []guard.Change {
	var out []guard.Change
	add := func(what, p, change string) {
		out = append(out, guard.Change{Path: "(" + what + ") " + p, Change: change})
	}
	for p, sha := range l.would {
		switch want, tracked := l.head[p]; {
		case !tracked:
			add("a git repository git does not ignore", p, guard.Created)
		case sha != want:
			add("the commit of submodule", p, guard.Modified)
		}
	}
	for p := range l.head {
		if _, ok := l.would[p]; !ok {
			add("the submodule entry", p, guard.Deleted)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// headOf is the commit the checkout's HEAD names.
func headOf(ctx context.Context, root string) (string, error) {
	out, err := gitOut(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	return strings.TrimSpace(out), err
}

// headMoved is the difference of a checkout whose HEAD is not the commit
// it was made from: every other comparison is made against HEAD, so a
// command that commits what it made would pass them all.
func headMoved(from, to string) guard.Change {
	return guard.Change{Path: "(HEAD, which was " + shortSHA(from) + " and is " + shortSHA(to) + ")", Change: guard.Modified}
}
