package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// intentState is what the run's worktree shows about an open intent: at
// the expected tip and clean (the move is still to make), at the
// candidate and clean (the move was made, its record was not), or
// neither.
type intentState int

const (
	intentUnknown intentState = iota
	intentBefore
	intentAfter
)

// observeIntent reads the run's worktree for the open intent of l.
func (lc *laneCoord) observeIntent(ctx context.Context, l runmodel.LaneRecord) (intentState, gitmodel.RunState, error) {
	st, err := lc.repo.ObserveRun(ctx, lc.wt.Root, lc.wt.Branch)
	if err != nil {
		return intentUnknown, st, err
	}
	switch {
	case st.At(lc.wt.Branch, l.MergeInto):
		return intentBefore, st, nil
	case st.At(lc.wt.Branch, l.Candidate):
		return intentAfter, st, nil
	}
	return intentUnknown, st, nil
}

// IntentRefusal is a resume refused because an open intent cannot be
// completed from the state of the run's worktree: what was seen, and the
// commands that put it back at the expected tip.
type IntentRefusal struct {
	Task     string
	Lane     string
	Root     string
	Expected string
	State    gitmodel.RunState
	Restore  []string
}

// Unwrap makes the refusal a bad decision: the resume exits 2.
func (e *IntentRefusal) Unwrap() error { return ErrBadDecision }

func (e *IntentRefusal) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "the merge of lane %s (task %q) is incomplete: the run's worktree %s is at %s, HEAD at %s",
		e.Lane, e.Task, e.Root, short(e.State.BranchTip), short(e.State.Head))
	if len(e.State.Changed) > 0 {
		fmt.Fprintf(&b, ", changed: %s", strings.Join(e.State.Changed, ", "))
	}
	fmt.Fprintf(&b, "; restore it to %s and resume again:", short(e.Expected))
	for _, c := range e.Restore {
		b.WriteString("\n  " + c)
	}
	return b.String()
}

// checkIntent refuses a resume whose open intent cannot be completed.
func (lc *laneCoord) checkIntent(ctx context.Context) error {
	task := lc.intentOpen()
	if task == "" {
		return nil
	}
	l := lc.lanes[task]
	s, st, err := lc.observeIntent(ctx, l)
	if err != nil {
		return err
	}
	if s != intentUnknown {
		return nil
	}
	return &IntentRefusal{Task: task, Lane: gitmodel.LaneName(task, l.Generation), Root: lc.wt.Root, Expected: l.MergeInto,
		State: st, Restore: restoreCommands(lc.wt.Root, l.MergeInto, st.Changed)}
}
