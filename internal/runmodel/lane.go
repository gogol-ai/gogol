package runmodel

import "time"

// Lanes: a task with isolation: worktree works in a linked
// worktree of its own, a lane, which is merged into the run's branch under
// evidence. Every step of a lane is recorded before the next one changes
// git, and recovery only completes a recorded step.

// LaneState is the recorded state of a lane.
type LaneState string

const (
	// LaneReserved: the generation, branch and path are recorded and
	// nothing may exist in git yet.
	LaneReserved LaneState = "reserved"
	// LaneActive: the lane exists and the task's attempts work in it.
	LaneActive LaneState = "active"
	// LaneReady: an attempt passed all of its evidence and its lane commit
	// was made; the lane waits for its integration.
	LaneReady LaneState = "ready"
	// LaneIntended: the candidate's checks reproduced and the intent holds
	// the evidence; nothing in git has moved, or the move did not end on a
	// known state (MoveFailed).
	LaneIntended LaneState = "intended"
	// LaneMerged: the run's branch, index and files are the candidate.
	LaneMerged LaneState = "merged"
	// LaneConflict: the merge had conflicts, or the run's tree changed
	// before the move (Abandoned names the reason).
	LaneConflict LaneState = "conflict"
	// LaneUnverified: the candidate's checks did not reproduce.
	LaneUnverified LaneState = "unverified"
)

// Settled reports whether nothing is left to do for the lane.
func (s LaneState) Settled() bool {
	return s == LaneMerged || s == LaneConflict || s == LaneUnverified
}

// Events of lanes and of the run's tree.
const (
	EventLaneReserved   = "lane.reserved"
	EventLaneCreated    = "lane.created"
	EventLaneReady      = "lane.ready"
	EventLaneIntent     = "lane.merge_intent"
	EventLaneMoveFailed = "lane.move_failed"
	EventLaneMerged     = "lane.merged"
	EventLaneConflict   = "lane.conflict"
	EventLaneUnverified = "lane.unverified"
	EventTreeExpected   = "run.tree_expected"
	EventHalted         = "run.halted"
	EventHaltCleared    = "run.halt_cleared"
)

// Reasons of a halt.
const (
	HaltMergeConflict  = "merge_conflict"
	HaltRunTreeChanged = "run tree changed"
)

// LaneCheck is the result of one of the task's checks re-run on a merge
// candidate.
type LaneCheck struct {
	Name     string `json:"name"`
	Outcome  string `json:"outcome"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

// ConflictPath is a conflicting path and the tasks whose merged work
// changed it since the lane's base.
type ConflictPath struct {
	Path  string   `json:"path"`
	Tasks []string `json:"tasks,omitempty"`
}

// LaneMoveFailure is what was seen when a move did not end on a known
// state: the intent stays open.
type LaneMoveFailure struct {
	Branch  string   `json:"branch"`
	Head    string   `json:"head"`
	Changed []string `json:"changed,omitempty"`
	Error   string   `json:"error"`
}

// LaneRecord is the stored state of one generation of a task's lane.
type LaneRecord struct {
	RunID      string    `json:"-"`
	TaskID     string    `json:"-"`
	Generation int       `json:"-"`
	State      LaneState `json:"-"`
	// Path and Branch of the lane; ExpectedTip the run's tip when it was
	// reserved; Base the commit the lane was made at (the leftover commit
	// when one was made, else ExpectedTip).
	Path        string `json:"path"`
	Branch      string `json:"branch"`
	ExpectedTip string `json:"expected_tip"`
	Leftover    string `json:"leftover,omitempty"`
	Base        string `json:"base,omitempty"`
	// The integration: the attempt whose lane commit is integrated, its
	// tip, the run tip it is merged into, the candidate, its tree hash and
	// the candidate's check results.
	Attempt    int         `json:"attempt,omitempty"`
	LaneTip    string      `json:"lane_tip,omitempty"`
	MergeInto  string      `json:"merge_into,omitempty"`
	Candidate  string      `json:"candidate,omitempty"`
	TreeSHA256 string      `json:"tree_sha256,omitempty"`
	Checks     []LaneCheck `json:"checks,omitempty"`
	// ReadySeq orders ready lanes: the journal sequence of lane.ready.
	ReadySeq int64 `json:"ready_seq,omitempty"`
	// Abandoned is the reason an intent was closed without a merge.
	Abandoned  string           `json:"abandoned,omitempty"`
	Conflicts  []ConflictPath   `json:"conflicts,omitempty"`
	MoveFailed *LaneMoveFailure `json:"move_failed,omitempty"`
}

// IntentOpen reports whether the lane holds an intent that is not closed.
func (l LaneRecord) IntentOpen() bool { return l.State == LaneIntended }

// Halt is a stored halt of a run: it keeps its first cause.
type Halt struct {
	Reason string    `json:"reason"`
	Task   string    `json:"task"`
	At     time.Time `json:"at"`
	// Judged: the halt of a completion from a judgement whose run tree
	// changed after the judgement, with up to ten of the
	// changed paths.
	Judged bool     `json:"judged,omitempty"`
	Paths  []string `json:"paths,omitempty"`
}

// ExpectedTree is the tree the run's worktree must hash to while lanes
// hold it, and the run's tip it belongs with.
type ExpectedTree struct {
	TreeSHA256 string `json:"tree_sha256"`
	Tip        string `json:"tip"`
}

// StepEvent is an event of a lane step.
type StepEvent struct {
	TaskID string
	Type   string
	Detail map[string]any
}

// LaneStep is one recorded step of a lane, applied atomically: the lane's
// row, the run's expected tree and halt, the events, and a transition of
// the task, all in one transaction.
type LaneStep struct {
	RunID string
	At    time.Time
	// Lane is stored (inserted or replaced by run, task and generation).
	Lane *LaneRecord
	// Transition, when set, is applied in the same transaction; its event
	// comes first. With Lane set it may be Running -> Running: the lane's
	// attempt finishes and the task waits for its integration.
	Transition *Transition
	// Events are appended after the transition's event, in order.
	Events []StepEvent
	// Tree replaces the run's expected tree, with a run.tree_expected event.
	Tree *ExpectedTree
	// Halt is stored with a run.halted event when the run has no halt; a
	// stored halt keeps its first cause and Halt is then ignored.
	Halt *Halt
	// ClearHalt removes the stored halt with a run.halt_cleared event.
	ClearHalt bool
}

// IntentDetail is the payload of lane.merge_intent: every field of the
// integration, so that the journal alone can be checked against the lane's
// row.
func IntentDetail(l LaneRecord) map[string]any {
	checks := make([]map[string]any, 0, len(l.Checks))
	for _, c := range l.Checks {
		m := map[string]any{"name": c.Name, "outcome": c.Outcome}
		if c.ExitCode != nil {
			m["exit_code"] = *c.ExitCode
		}
		checks = append(checks, m)
	}
	return map[string]any{
		"generation":  l.Generation,
		"attempt":     l.Attempt,
		"branch":      l.Branch,
		"base":        l.Base,
		"lane_tip":    l.LaneTip,
		"merge_into":  l.MergeInto,
		"candidate":   l.Candidate,
		"tree_sha256": l.TreeSHA256,
		"checks":      checks,
	}
}
