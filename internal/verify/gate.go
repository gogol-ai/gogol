//go:build unix

package verify

import (
	"context"
	"fmt"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The gate of a squash or merge landing: the run verified as
// gogol verify does at its default target (part A), then the trusted
// checks of every succeeded task re-run on the candidate the landing will
// fast-forward to (part B), in one temporary worktree, with one
// run.verified event. gogol land holds the run's lock; the gate never
// takes it.

// Sources of a gate: the branch tip, or the snapshot of the run's
// uncommitted worktree.
const (
	SourceBranch   = "branch"
	SourceSnapshot = "snapshot"
)

// GateRequest is what land asks the gate for.
type GateRequest struct {
	RunID string
	// Dir is the operator's checkout, where git runs.
	Dir      string
	Workflow string // --workflow FILE
	Mode     string // "squash" or "merge", recorded in the event
	// NoSandbox (--no-sandbox) runs both parts of the gate unconfined.
	NoSandbox bool
	// ExpectHead (--expect-head of gogol push): the journal must
	// hold this head, as for gogol verify. "" for a landing's gate.
	ExpectHead string
}

type gateInfo struct {
	candidate, head, mode string
}

// GateSession is a prepared gate: the run's records read, its journal
// checked, the trusted workflow resolved, definitions and records
// compared and the target (the source of the candidate) prepared.
type GateSession struct {
	v    *verifier
	mode string
}

// Gate prepares the gate of run req.RunID for a caller that holds the
// run's lock: what session does, at the default target,
// with no --at or --task. An *Error is a refusal; nothing is recorded
// until RunGate or RunLevel.
func Gate(ctx context.Context, d Deps, req GateRequest) (*GateSession, error) {
	d.complete()
	run, err := getRun(ctx, d, req.RunID)
	if err != nil {
		return nil, err
	}
	if run.Worktree == nil {
		return nil, refusef("run %s did not run in a worktree", run.ID)
	}
	v, err := session(ctx, d, Request{RunID: req.RunID, Dir: req.Dir, Workflow: req.Workflow, NoSandbox: req.NoSandbox,
		ExpectHead: req.ExpectHead}, run)
	if err != nil {
		return nil, err
	}
	if v.targetSource != "branch" && v.targetSource != "snapshot" {
		return nil, refusef("the run's branch %s is gone", run.Worktree.Branch)
	}
	return &GateSession{v: v, mode: req.Mode}, nil
}

// Source is the commit the candidate merges and what it is: the snapshot
// of the run's uncommitted worktree, or the branch tip.
func (g *GateSession) Source() (commit, kind string) {
	if g.v.snapshot != nil {
		return g.v.target, SourceSnapshot
	}
	return g.v.target, SourceBranch
}

// GateOutcome is what a gate found.
type GateOutcome struct {
	Report *Report
	// Passed: the run's verification is verified and every candidate check
	// is neutral. Overridable: it did not pass, and every problem is a
	// candidate check that diverged, was flaky or timed out.
	Passed, Overridable bool
	Problems            []Problem
	// RunResult is part A's result; Result the overall one.
	RunResult, Result string
	Counts            map[string]int
	CandidateCounts   map[string]int
	Sandbox           string // the mechanism, or "none"
	// SandboxDisabled: the operator gave --no-sandbox.
	SandboxDisabled bool
	// EventHash is the hash of the gate's run.verified event, "" if none
	// was appended (a broken journal, or one that changed meanwhile).
	EventHash string
}

// RunGate verifies the run at its source and re-runs the candidate checks
// on candidate, built on the operator's head; then appends run.verified.
// ErrInterrupted means nothing was recorded.
func (g *GateSession) RunGate(ctx context.Context, candidate, head string) (*GateOutcome, error) {
	v := g.v
	v.gate = &gateInfo{candidate: candidate, head: head, mode: g.mode}
	v.rep.Candidate = short12(candidate)
	v.rep.Header = append(v.rep.Header, fmt.Sprintf("Candidate: %s (%s of HEAD %s and the source %s)", short12(candidate), g.mode, short12(head), short12(v.target)))
	if err := v.recompute(ctx); err != nil {
		return nil, err
	}
	if err := v.record(ctx); err != nil {
		return nil, err
	}
	passed, overridable, problems := v.rep.GateVerdict()
	return &GateOutcome{Report: v.rep, Passed: passed, Overridable: overridable, Problems: problems,
		RunResult: v.rep.RunResult(), Result: v.rep.Result(), Counts: v.rep.Counts(), CandidateCounts: v.rep.CandidateCounts(),
		Sandbox: v.sandboxName, SandboxDisabled: v.sandboxDisabled, EventHash: v.rep.EventHash}, nil
}

// RunOutcome is what the run-level verification of a prepared session
// found.
type RunOutcome struct {
	Report *Report
	// Result is the verification's result; Counts its counts.
	Result          string
	Counts          map[string]int
	Sandbox         string // the mechanism, or "none"
	SandboxDisabled bool
	// EventHash is the hash of the appended run.verified event, "" if none
	// was appended.
	EventHash string
}

// RunLevel verifies the run at the session's target, the branch tip or the
// snapshot of its uncommitted worktree, as gogol verify does at its default
// target, and appends an ordinary run.verified event (target_source branch
// or snapshot, no mode): RunGate without the candidate, for
// gogol push, which holds the run's lock. ErrInterrupted means nothing was
// recorded.
func (g *GateSession) RunLevel(ctx context.Context) (*RunOutcome, error) {
	v := g.v
	if err := v.recompute(ctx); err != nil {
		return nil, err
	}
	if err := v.record(ctx); err != nil {
		return nil, err
	}
	return &RunOutcome{Report: v.rep, Result: v.rep.Result(), Counts: v.rep.Counts(), Sandbox: v.sandboxName,
		SandboxDisabled: v.sandboxDisabled, EventHash: v.rep.EventHash}, nil
}

// checkCandidate re-runs, on the candidate, the trusted checks of every
// succeeded task that has them, in the trusted workflow's dependency
// order: each task's checks on a clean checkout of the
// candidate, through the same re-run path, expectation and confinement as
// the run's own re-runs. Tasks approved without check rows are skipped,
// and lane-only checks are listed, not re-run.
func (v *verifier) checkCandidate(ctx context.Context) error {
	dec := map[string]Decision{}
	for _, d := range v.decisions {
		dec[d.Task] = d
	}
	for _, id := range TopoOrder(v.trusted) {
		d, ok := dec[id]
		if !ok || v.p.States[id] != runmodel.Succeeded {
			continue
		}
		t, _ := v.trusted.Task(id)
		if len(t.Checks) == 0 {
			continue
		}
		a, ok := v.p.attempt(id, d.Attempt)
		if !ok {
			continue
		}
		rows := v.p.Checks[a.ID]
		if (d.Approved && len(rows) == 0) || d.Adopted {
			continue
		}
		if err := v.clean(ctx, v.gate.candidate); err != nil {
			return fmt.Errorf("check out the candidate %s: %w", short12(v.gate.candidate), err)
		}
		for _, c := range t.Checks {
			if c.LaneOnly {
				// It measures a lane's change from its base: a
				// landing has no lane.
				v.rep.Add(Item{Task: id, What: "check " + c.Name, Kind: KindNote, Candidate: true, Detail: "lane only, not re-run here"})
				continue
			}
			if err := v.rerun(ctx, t, a, rows, c, v.gate.candidate, rerunAs{candidate: true}); err != nil {
				return err
			}
		}
	}
	return nil
}

// TopoOrder is the tasks of w in dependency order, ties broken by their
// order in the file: at each step the first task in the file whose
// dependencies are all placed.
func TopoOrder(w *workflow.Workflow) []string {
	placed := map[string]bool{}
	var out []string
	for len(out) < len(w.Tasks) {
		next := -1
		for i, t := range w.Tasks {
			if placed[t.ID] {
				continue
			}
			ready := true
			for _, dep := range t.DependsOn {
				if _, ok := w.Task(dep); ok && !placed[dep] {
					ready = false
					break
				}
			}
			if ready {
				next = i
				break
			}
		}
		if next < 0 { // a cycle: validation forbids it; keep file order
			for _, t := range w.Tasks {
				if !placed[t.ID] {
					placed[t.ID] = true
					out = append(out, t.ID)
				}
			}
			break
		}
		placed[w.Tasks[next].ID] = true
		out = append(out, w.Tasks[next].ID)
	}
	return out
}
