package engine

import (
	"fmt"
	"time"
)

// PrunedResumeError is the refusal to resume a pruned run,
// matching ErrBadDecision and ErrRunPruned: nothing is changed.
func PrunedResumeError(runID string, at time.Time) error {
	return &prunedResumeError{fmt.Sprintf("%v: run %s: its guard copies were pruned %s (gogol prune); a retry, review or rollback needs the task-start copies they held, so the run cannot be resumed: start a new run",
		ErrBadDecision, runID, at.Local().Format("2006-01-02 15:04:05"))}
}

type prunedResumeError struct{ msg string }

func (e *prunedResumeError) Error() string { return e.msg }

func (e *prunedResumeError) Is(target error) bool {
	return target == ErrBadDecision || target == ErrRunPruned
}
