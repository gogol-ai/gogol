//go:build unix

package engine

import "errors"

// ErrBadDecision wraps errors in the operator's resume decisions (a task
// that does not exist or is not in a state the decision applies to). The
// run is not changed.
var ErrBadDecision = errors.New("invalid decision")

// ErrStaleHead is returned by Resume when the run's journal head is not
// the one Decisions.ExpectHead names: the run changed since the operator
// looked at it, and nothing was written.
var ErrStaleHead = errors.New("run changed")

// ErrRunPruned is matched, with ErrBadDecision, by the refusal to resume a
// pruned run.
var ErrRunPruned = errors.New("run was pruned")
