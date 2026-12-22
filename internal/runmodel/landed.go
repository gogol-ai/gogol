package runmodel

import (
	"encoding/json"
	"time"
)

// LandedPayload is the run.landed event's payload.
type LandedPayload struct {
	Mode             string         `json:"mode"`
	Branch           string         `json:"branch"`
	Checkout         string         `json:"checkout"`
	HeadBefore       string         `json:"head_before"`
	Commit           string         `json:"commit"`
	BaseCommit       string         `json:"base_commit"`
	LandCommit       string         `json:"land_commit,omitempty"`
	LandCommitNew    *bool          `json:"land_commit_new,omitempty"`
	GitTree          string         `json:"git_tree"`
	TreeSHA256       string         `json:"tree_sha256,omitempty"`
	Anchor           map[string]any `json:"anchor,omitempty"`
	CurrentTree      string         `json:"current_tree_sha256"`
	AcceptedChanges  bool           `json:"accepted_changes"`
	Reason           string         `json:"reason,omitempty"`
	AlreadyContained bool           `json:"already_contained"`
	// A squash or merge landing.
	Source             string             `json:"source,omitempty"`
	SourceSnapshot     string             `json:"source_snapshot,omitempty"`
	Candidate          string             `json:"candidate,omitempty"`
	GatedCommit        string             `json:"gated_commit,omitempty"`
	AcceptedUnverified *bool              `json:"accepted_unverified,omitempty"`
	Gate               *LandedGatePayload `json:"gate,omitempty"`
}

// LandedGatePayload is the gate of a squash or merge landing as recorded.
type LandedGatePayload struct {
	Result          string         `json:"result"`
	Counts          map[string]int `json:"counts"`
	CandidateCounts map[string]int `json:"candidate_counts"`
	Overridden      bool           `json:"overridden"`
	// JournalHead is the hash of the gate's run.verified event.
	JournalHead string `json:"journal_head"`
	// Sandbox is the sandbox the gate's checks ran under ("none" when
	// unconfined); SandboxDisabled: the operator gave --no-sandbox. Absent in
	// records of older binaries.
	Sandbox         string `json:"sandbox,omitempty"`
	SandboxDisabled bool   `json:"sandbox_disabled,omitempty"`
}

// Landed is a run's landing as recorded, for status and worktree remove.
type Landed struct {
	Branch           string
	Commit           string
	LandCommit       string
	AlreadyContained bool
	At               time.Time
	// Mode is LandModeFF (also for records of older binaries),
	// LandModeSquash or LandModeMerge; Source and Candidate are a squash
	// or merge landing's, Gate its gate, nil if none was
	// recorded.
	Mode      string
	Source    string
	Candidate string
	Gate      *LandedGate
	// HeadBefore is the commit the branch was at when the landing was
	// recorded; AcceptedChanges and AcceptedUnverified the overrides it
	// was made with.
	HeadBefore         string
	AcceptedChanges    bool
	AcceptedUnverified bool
}

// LandedGate is the gate of a squash or merge landing as recorded.
type LandedGate struct {
	Result     string
	Overridden bool
	// Sandbox and SandboxDisabled as recorded; "" and false in
	// records of older binaries.
	Sandbox         string
	SandboxDisabled bool
}

// ParseLanded reads a run.landed event.
func ParseLanded(ev EventRecord) (Landed, error) {
	var p LandedPayload
	if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
		return Landed{}, err
	}
	l := Landed{Branch: p.Branch, Commit: p.Commit, LandCommit: p.LandCommit, AlreadyContained: p.AlreadyContained, At: ev.At,
		Mode: p.Mode, Source: p.Source, Candidate: p.Candidate,
		HeadBefore: p.HeadBefore, AcceptedChanges: p.AcceptedChanges, AcceptedUnverified: p.AcceptedUnverified != nil && *p.AcceptedUnverified}
	if l.Mode == "" {
		l.Mode = LandModeFF
	}
	if p.Gate != nil {
		l.Gate = &LandedGate{Result: p.Gate.Result, Overridden: p.Gate.Overridden, Sandbox: p.Gate.Sandbox,
			SandboxDisabled: p.Gate.SandboxDisabled}
	}
	return l, nil
}
