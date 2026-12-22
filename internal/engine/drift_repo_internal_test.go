//go:build unix

package engine

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// driftRepo is the tree a drift reads without git: the run's tree hashes
// as an empty directory, its branch is at tip, and its tree differs from
// any commit at diff.
type driftRepo struct {
	tip  string
	diff []string
}

func (r driftRepo) Scan(context.Context, string, string) (*guard.Snapshot, error) {
	return &guard.Snapshot{}, nil
}
func (r driftRepo) Excluder(workDir, stateDir string) func(string) bool {
	return guard.Excluder(workDir, stateDir)
}
func (r driftRepo) Head(context.Context, string, string) (string, error) { return r.tip, nil }
func (r driftRepo) Prefix(context.Context, string) (string, error)       { return "", nil }
func (r driftRepo) TreeDiff(context.Context, string, string, string, *guard.Snapshot, func(string) bool) ([]string, error) {
	return r.diff, nil
}

// The drift of a halted run is decided through the engine's Repository,
// without git: the same tree and tip is no drift; a moved branch names the
// paths that differ and the move.
func TestDriftChangedWithoutGit(t *testing.T) {
	t.Parallel()
	const tip, moved = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	empty := (&guard.Snapshot{}).Hash()
	run := runmodel.RunRecord{ID: "r", WorkDir: t.TempDir(), RunCommits: true,
		Worktree:     &runmodel.Worktree{Root: t.TempDir(), Branch: "gogol/r"},
		ExpectedTree: &runmodel.ExpectedTree{TreeSHA256: empty, Tip: tip}}
	ctx := context.Background()

	d := &driftReader{repo: driftRepo{tip: tip}, stateDir: t.TempDir()}
	if changed, _, err := d.driftChanged(ctx, run); err != nil || changed != nil {
		t.Fatalf("unchanged run: changed %v, err %v", changed, err)
	}

	d.repo = driftRepo{tip: moved, diff: []string{"a.txt"}}
	changed, cur, err := d.driftChanged(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Tip != moved || !slices.Contains(changed, "a.txt") ||
		!slices.ContainsFunc(changed, func(c string) bool { return strings.Contains(c, "moved from") }) {
		t.Fatalf("moved branch: changed %v, current %+v", changed, cur)
	}
}
