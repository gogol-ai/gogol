//go:build unix

package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// observedRepo is what the lanes read of a repository without git: its run
// worktree is in a fixed state; any other method panics on the nil
// embedded interface.
type observedRepo struct {
	laneRepo
	st worktree.RunState
}

func (r observedRepo) ObserveRun(context.Context, string, string) (worktree.RunState, error) {
	return r.st, nil
}

// The lanes read git through the engine's Repository, so whether an open
// merge intent can be completed is decided without git: at
// the expected tip or at the candidate it can, anywhere else the resume is
// refused with the commands that restore the expected tip.
func TestCheckIntentWithoutGit(t *testing.T) {
	t.Parallel()
	const (
		branch    = "gogol/r"
		expected  = "1111111111111111111111111111111111111111"
		candidate = "2222222222222222222222222222222222222222"
		other     = "3333333333333333333333333333333333333333"
	)
	at := func(sha string) worktree.RunState {
		return worktree.RunState{Branch: branch, BranchTip: sha, Head: sha}
	}
	for _, tc := range []struct {
		name   string
		st     worktree.RunState
		refuse bool
	}{
		{"before the move", at(expected), false},
		{"after the move", at(candidate), false},
		{"moved elsewhere", at(other), true},
		{"changed files", worktree.RunState{Branch: branch, BranchTip: expected, Head: expected, Changed: []string{"a.txt"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lc := &laneCoord{laneDeps: laneDeps{repo: observedRepo{st: tc.st}}, on: true, wt: &runmodel.Worktree{Root: t.TempDir(), Branch: branch},
				lanes: map[string]runmodel.LaneRecord{"a": {TaskID: "a", Generation: 1, State: runmodel.LaneIntended, MergeInto: expected, Candidate: candidate}}}
			err := lc.checkIntent(context.Background())
			var r *IntentRefusal
			if got := errors.As(err, &r); got != tc.refuse {
				t.Fatalf("checkIntent = %v, want refusal %v", err, tc.refuse)
			}
			if tc.refuse && (r.Expected != expected || len(r.Restore) == 0) {
				t.Fatalf("refusal = %+v", r)
			}
		})
	}
}
