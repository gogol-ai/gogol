package group

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/gitmodel"
)

// StartRepo is what the checks before a group's start ask of git.
type StartRepo interface {
	Inspect(ctx context.Context, dir string) (*gitmodel.WorktreeSource, error)
	CommonDir(ctx context.Context, dir string) (string, error)
	RevParse(ctx context.Context, dir, rev string) (string, error)
}

// CheckStart decides whether a group of members may start, before anything
// is created: every member's directory must be in a git work tree with a
// commit and no uncommitted change to a tracked file, and no two members in
// one repository. problems are the refusals; warnings name what the
// members' runs will not have, and stop nothing.
func CheckStart(ctx context.Context, repo StartRepo, members []Member) (warnings, problems []string) {
	warn := func(format string, a ...any) { warnings = append(warnings, fmt.Sprintf(format, a...)) }
	refuse := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	repos := map[string]string{}
	for _, m := range members {
		info, err := repo.Inspect(ctx, m.Dir)
		if err != nil {
			refuse("member %s: a run in a worktree needs a git repository with a commit: %v", m.ID, err)
			continue
		}
		if len(info.Tracked) > 0 {
			refuse("member %s: tracked files of %s have uncommitted changes (%s); the worktree is made from HEAD (%s) and would not have them: commit or stash them first",
				m.ID, m.Dir, gitmodel.List(info.Tracked, 10), short(info.Head))
		}
		if len(info.Untracked) > 0 {
			warn("member %s: untracked files are not in the worktree: %s", m.ID, gitmodel.List(info.Untracked, 10))
		}
		if info.Submodules {
			warn("member %s: the repository has submodules; they are not initialised in the worktree", m.ID)
		}
		common, err := repo.CommonDir(ctx, m.Dir)
		if err != nil {
			refuse("member %s: %v", m.ID, err)
			continue
		}
		common = realPath(common)
		if other, dup := repos[common]; dup {
			refuse("members %s and %s are in the same repository (%s); a group has one member per repository", other, m.ID, common)
		} else {
			repos[common] = m.ID
		}
		committed := false
		if rel, err := filepath.Rel(realPath(info.Top), realPath(m.Workflow)); err == nil && filepath.IsLocal(rel) {
			_, err := repo.RevParse(ctx, info.Top, "HEAD:"+filepath.ToSlash(rel))
			committed = err == nil
		}
		if !committed {
			warn("member %s: the workflow file %s is not committed at HEAD; a squash or merge landing reads the workflow from the run's base commit", m.ID, m.Workflow)
		}
	}
	return warnings, problems
}

// realPath is p with its symbolic links resolved, p itself when it cannot
// be.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}
