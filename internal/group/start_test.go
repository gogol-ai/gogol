package group_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/group"
)

// startRepo is git in memory, by a member's directory.
type startRepo map[string]struct {
	source    gitmodel.WorktreeSource
	common    string
	committed bool
	err       error
}

func (r startRepo) Inspect(_ context.Context, dir string) (*gitmodel.WorktreeSource, error) {
	s := r[dir].source
	s.Top = dir
	return &s, r[dir].err
}
func (r startRepo) CommonDir(_ context.Context, dir string) (string, error) {
	return r[dir].common, nil
}
func (r startRepo) RevParse(_ context.Context, dir, rev string) (string, error) {
	if r[dir].committed && rev == "HEAD:wf.yaml" {
		return "abc", nil
	}
	return "", errors.New("no such path")
}

// Every member is checked, whatever is wrong with the ones before it.
func TestCheckStart(t *testing.T) {
	t.Parallel()
	repo := startRepo{
		"/ok":    {common: "/ok/.git", committed: true},
		"/none":  {err: errors.New("not a repository")},
		"/dirty": {source: gitmodel.WorktreeSource{Head: "0123456789", Tracked: []string{"f"}}, common: "/dirty/.git", committed: true},
		"/same":  {common: "/ok/.git", committed: true},
		"/warn":  {source: gitmodel.WorktreeSource{Untracked: []string{"u"}, Submodules: true}, common: "/warn/.git"},
	}
	var members []group.Member
	for _, id := range []string{"ok", "none", "dirty", "same", "warn"} {
		members = append(members, group.Member{ID: id, Dir: "/" + id, Workflow: "/" + id + "/wf.yaml"})
	}
	warnings, problems := group.CheckStart(context.Background(), repo, members)
	has := func(got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("got %q, want %d", got, len(want))
		}
		for _, w := range want {
			if !slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, w) }) {
				t.Errorf("no %q in %q", w, got)
			}
		}
	}
	has(problems, "member none: a run in a worktree needs a git repository", "member dirty: tracked files of /dirty have uncommitted changes (f); the worktree is made from HEAD (0123456)",
		"members ok and same are in the same repository (/ok/.git)")
	has(warnings, "member warn: untracked files are not in the worktree: u", "member warn: the repository has submodules", "member warn: the workflow file /warn/wf.yaml is not committed at HEAD")
}
