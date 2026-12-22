package runmodel

import (
	"encoding/json"
	"time"
)

// EventVerified is the journal event of a verification: the
// only record gogol verify writes into a run.
const EventVerified = "run.verified"

// Results of a verification, as the run.verified event records them.
const (
	VerifyVerified     = "verified"
	VerifyMismatch     = "mismatch"
	VerifyUnverifiable = "unverifiable"
)

// The commit of a run a verification before a landing or a push judges: the
// tip of the run's branch, or a snapshot of its uncommitted worktree. They
// are also target sources of the run.verified event.
const (
	VerifySourceBranch   = "branch"
	VerifySourceSnapshot = "snapshot"
)

// VerifyCountKeys are the counts of a run.verified event, in the order
// status shows them.
var VerifyCountKeys = []string{
	"reproduced", "diverged", "recorded_fail_now_passes", "exit_code_differs", "flaky", "could_not_run",
	"violations", "unattributed", "tree_mismatches", "record_mismatches", "definition_mismatches",
}

// Verified is a run's last verification as recorded, for status.
type Verified struct {
	Result string
	Target string
	// TargetSource is "at", "snapshot", "branch", "landed" or "candidate"
	// (the gate of a squash or merge landing); "" in events of
	// older binaries.
	TargetSource string
	Task         string
	Counts       map[string]int
	At           time.Time
	// Snapshot is the judged snapshot of the run's worktree when
	// TargetSource is "snapshot", else nil.
	Snapshot *VerifiedSnapshot
	// For a landing's gate (TargetSource "candidate"): the
	// commit the candidate merged and whether it was a snapshot or the
	// branch tip, the operator's HEAD it was built on, the mode, the
	// candidate checks' counts and whether an override could apply.
	Source             *VerifiedSource
	Head               string
	Mode               string
	CandidateCounts    map[string]int
	OverrideApplicable bool
	// Sandbox is the sandbox the checks ran under ("none" when unconfined,
	// "" when no check could run or in events without a target);
	// SandboxDisabled: the operator gave --no-sandbox.
	Sandbox         string
	SandboxDisabled bool
	// Hash is the event's chain hash.
	Hash string
}

// VerifiedSource is the source of a gate's candidate.
type VerifiedSource struct {
	Commit string `json:"commit"`
	Kind   string `json:"kind"`
}

// VerifiedSnapshot is the snapshot of an uncommitted final tree a
// verification judged.
type VerifiedSnapshot struct {
	Commit           string `json:"commit"`
	Parent           string `json:"parent"`
	GitTree          string `json:"git_tree"`
	UncommittedPaths int    `json:"uncommitted_paths"`
}

// ParseVerified reads a run.verified event.
func ParseVerified(ev EventRecord) (Verified, error) {
	var p struct {
		Result       string            `json:"result"`
		Target       string            `json:"target"`
		TargetSource string            `json:"target_source"`
		Task         string            `json:"task"`
		Counts       map[string]int    `json:"counts"`
		Snapshot     *VerifiedSnapshot `json:"snapshot"`
		Source       *VerifiedSource   `json:"source"`
		Head         string            `json:"head"`
		Mode         string            `json:"mode"`
		Candidate    map[string]int    `json:"candidate_counts"`
		Override     bool              `json:"override_applicable"`
		Sandbox      string            `json:"sandbox"`
		Disabled     bool              `json:"sandbox_disabled"`
	}
	if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
		return Verified{}, err
	}
	return Verified{Result: p.Result, Target: p.Target, TargetSource: p.TargetSource, Task: p.Task, Counts: p.Counts,
		At: ev.At, Snapshot: p.Snapshot, Source: p.Source, Head: p.Head, Mode: p.Mode, CandidateCounts: p.Candidate,
		OverrideApplicable: p.Override, Sandbox: p.Sandbox, SandboxDisabled: p.Disabled, Hash: ev.Hash}, nil
}
