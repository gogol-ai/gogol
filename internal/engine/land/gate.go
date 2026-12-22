package land

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Gate verifies a squash or merge landing before anything moves. The caller
// sets it to an adapter over verify.Gate:
// the landing keeps the order, refusals and record, verify all
// verification (verify imports engine, so nothing below it can call it).
type Gate interface {
	// Prepare reads, checks and resolves everything up to the target, under
	// the run's lock land holds. A *Refusal is returned as a refusal.
	Prepare(ctx context.Context, req GateRequest) (GateSession, error)
}

// GateRequest is what a landing asks the gate for.
type GateRequest struct {
	RunID    string
	Dir      string // the operator's checkout
	Workflow string // --workflow FILE, "" for the run's committed workflow
	Mode     string
	// NoSandbox: run both parts of the gate unconfined.
	NoSandbox bool
}

// GateSession is a prepared gate.
type GateSession interface {
	// Source is the commit the candidate merges: the snapshot of the run's
	// uncommitted worktree (kind runmodel.VerifySourceSnapshot) or the
	// branch tip.
	Source() (commit, kind string)
	// Run verifies the run at its source, re-runs the candidate checks on
	// candidate (built on head) and appends the gate's run.verified event.
	Run(ctx context.Context, candidate, head string) (GateResult, error)
}

// GateResult is what a gate found.
type GateResult struct {
	// Passed: the run verified and every candidate check passed.
	// Overridable: it did not pass, and every problem is a candidate check
	// that diverged, was flaky or timed out.
	Passed, Overridable bool
	Problems            []GateProblem
	// Result is the overall result, RunResult the run-level one (part A).
	Result, RunResult string
	Counts            map[string]int
	CandidateCounts   map[string]int
	Sandbox           string
	// SandboxDisabled: the gate's checks ran unconfined because the
	// operator gave --no-sandbox.
	SandboxDisabled bool
	// CountsText describes the results and counts in one line.
	CountsText string
	// Report is the verification report, printed on a refusal.
	Report string
	// JournalHead is the hash of the gate's run.verified event, "" if none
	// was appended.
	JournalHead string
}

// GateProblem is an item that kept the gate from passing.
type GateProblem struct {
	Text        string
	Overridable bool
}

// landGated is the gated part of a squash or merge landing: the
// gate is prepared, the candidate built and gated, and only then the land
// commit made and the operator's branch fast-forwarded to the candidate.
func (l *lander) landGated() error {
	g := &gatedLanding{l: l}
	if err := g.prepare(); err != nil {
		return err
	}
	if err := g.buildCandidate(); err != nil {
		return err
	}
	l.at("after-candidate")
	if err := g.runGate(); err != nil {
		return err
	}
	l.at("after-gate")
	if err := g.baseUnmoved(); err != nil {
		return err
	}
	// Trees required outside the run: after the gate, whose checks may have
	// written to them, and before anything is committed or moved. A check
	// stops here.
	if err := l.checkRequiredTrees(); err != nil {
		return err
	}
	if l.req.Check {
		l.res.Checked, l.res.WouldCommit = true, len(l.dirty)
		return nil
	}
	l.at("after-check")
	landed, err := g.landCommit()
	if err != nil {
		return err
	}
	if err := g.moveBranch(landed); err != nil {
		return err
	}

	// 15. The record.
	l.at("before-record")
	err = l.recordLanding()
	l.at("after-record")
	return err
}

// gatedLanding is one gated landing between its steps: what an earlier
// step found and a later one needs.
type gatedLanding struct {
	l *lander
	// sess is the gate as prepared; src is the commit it judges and kind
	// says whether that is the branch tip or a snapshot.
	sess GateSession
	src  string
	kind string
	// tree is the merged tree; msg and at are the candidate's message and
	// date, and gated the candidate the gate judges.
	tree  string
	msg   gitmodel.CandidateMessage
	at    time.Time
	gated string
}

// again is the command that repeats this landing.
func (g *gatedLanding) again() string {
	return fmt.Sprintf("gogol land %s%s", g.l.run.ID, modeFlag(g.l.res.Mode))
}

// prepare is step 9, the gate's preparation: everything read, the journal
// checked, the trusted workflow resolved, the target (the source) prepared.
func (g *gatedLanding) prepare() error {
	l := g.l
	ctx, req, run, res, tip, dirty := l.ctx, l.req, l.run, &l.res, l.tip, l.dirty
	sess, err := req.Gate.Prepare(ctx, GateRequest{RunID: run.ID, Dir: req.CheckoutDir, Workflow: req.Workflow, Mode: res.Mode,
		NoSandbox: req.NoSandbox})
	if err != nil {
		return err
	}
	src, kind := sess.Source()
	switch {
	case len(dirty) > 0 && kind != runmodel.VerifySourceSnapshot:
		return refuse(KindGateUnavailable, "the run's worktree has uncommitted changes (%s), but its final tree was committed, so the gate cannot judge them; "+
			"move them away or land by hand", gitmodel.List(dirty, 10))
	case len(dirty) == 0 && src != tip:
		return refuse(KindGateUnavailable, "the gate's source %s is not the branch tip %s", shortSHA(src), shortSHA(tip))
	}
	res.Source = src
	if kind == runmodel.VerifySourceSnapshot {
		res.SourceSnapshot = src
	}
	g.sess, g.src, g.kind = sess, src, kind
	return nil
}

// buildCandidate is step 10, the candidate: merged tree, conflicts, the
// gated commit, and the untracked files the fast-forward would overwrite.
func (g *gatedLanding) buildCandidate() error {
	l, src, kind := g.l, g.src, g.kind
	ctx, run, co, res, anchor := l.ctx, l.run, l.co, &l.res, l.anchor
	tree, conflicts, err := l.repo.MergeTree(ctx, co.Top, co.Head, src)
	if err != nil {
		return fmt.Errorf("merge %s and the run's source %s: %w", co.Branch, shortSHA(src), err)
	}
	if len(conflicts) > 0 {
		return conflictRefusal(run, co, src, kind, conflicts)
	}
	headDate, err := l.repo.CommitterDate(ctx, co.Top, co.Head)
	if err != nil {
		return err
	}
	msg := gitmodel.CandidateMessage{Run: run.ID, Kind: res.Mode, TreeSHA256: anchor.Tree}
	at := gitmodel.CandidateDate(anchor.At.UTC(), headDate)
	parents := []string{co.Head}
	if res.Mode == runmodel.LandModeMerge {
		parents = append(parents, src)
	}
	gated, err := l.repo.CommitTreeCandidate(ctx, co.Top, tree, parents, msg, at)
	if err != nil {
		return fmt.Errorf("build the candidate: %w", err)
	}
	res.GatedCommit, res.GitTree = gated, tree
	g.tree, g.msg, g.at, g.gated = tree, msg, at, gated
	return l.checkOverwrite(gated, nil)
}

// runGate is step 11, the gate: a candidate that does not pass is refused
// unless the operator accepted it and the gate can be overridden.
func (g *gatedLanding) runGate() error {
	l := g.l
	req, run, res := l.req, l.run, &l.res
	gr, err := g.sess.Run(l.ctx, g.gated, l.co.Head)
	if err != nil {
		return err
	}
	res.Gate = &gr
	res.AcceptedUnverified = req.AcceptUnverified
	if !gr.Passed {
		if !req.AcceptUnverified || !gr.Overridable {
			return gateRefusal(run, res.Mode, gr, req.AcceptUnverified)
		}
		res.Overridden = true
	}
	return nil
}

// baseUnmoved is step 12: the operator's checkout, unchanged during the
// gate.
func (g *gatedLanding) baseUnmoved() error {
	l := g.l
	co := l.co
	now, err := l.repo.Checkout(l.ctx, co.Top)
	if err != nil {
		return fmt.Errorf("re-read %s: %w", co.Top, err)
	}
	if l.checkoutChanged(now) {
		return refuse(KindBaseMoved, "the base moved during verification: %s was at %s when the candidate was built and is now %s at %s%s; "+
			"nothing was landed or committed: run %s again",
			co.Branch, shortSHA(co.Head), nonEmpty(now.Branch, "detached HEAD"), shortSHA(now.Head), dirtyNote(now.Tracked), g.again())
	}
	return nil
}

// landCommit is step 13: the land commit, only now; for --merge the landed
// commit then has it as second parent, with the gated tree. It returns the
// commit the branch is to be moved to.
func (g *gatedLanding) landCommit() (landed string, err error) {
	l, src, tree := g.l, g.src, g.tree
	ctx, run, co, res, tip, dirty, anchor := l.ctx, l.run, l.co, &l.res, l.tip, l.dirty, l.anchor
	wt := run.Worktree
	source := src
	if len(dirty) > 0 {
		lc, err := l.tree.CommitLeftovers(ctx, run, runtree.Words{Doing: "landing", Undone: "landed", NotMoved: co.Branch + " was not moved", Again: g.again()},
			co.CommonDir, runtree.Verified{Tip: tip, Source: src, Tree: res.CurrentTree, AnchorTree: anchor.Tree})
		if lc.SHA != "" {
			res.LandCommit, res.LandCommitNew, res.LandPaths = lc.SHA, lc.Made, lc.Paths
		}
		if err != nil {
			return "", err
		}
		source = lc.SHA
	} else {
		// Made by an earlier land that died before the fast-forward.
		l.noteLandCommit()
	}
	res.Source = source
	landed = g.gated
	if res.Mode == runmodel.LandModeMerge && source != src {
		if landed, err = l.repo.CommitTreeCandidate(ctx, co.Top, tree, []string{co.Head, source}, g.msg, g.at); err != nil {
			return "", fmt.Errorf("the land commit %s stays on %s; build the merge commit: %w", shortSHA(source), wt.Branch, err)
		}
		if t, err := l.repo.RevParse(ctx, co.Top, landed+"^{tree}"); err != nil || t != tree {
			return "", fmt.Errorf("the land commit %s stays on %s; the merge commit's tree is not the gated tree", shortSHA(source), wt.Branch)
		}
	}
	res.Candidate = landed
	return landed, nil
}

// moveBranch is step 14: the fast-forward to the candidate.
func (g *gatedLanding) moveBranch(landed string) error {
	l := g.l
	if err := l.fastForward(landed); err != nil {
		return err
	}
	if head, err := l.repo.RevParse(l.ctx, l.co.Top, "HEAD"); err != nil || head != landed {
		return fmt.Errorf("after the fast-forward HEAD is %s, not %s; run %s again", shortSHA(head), shortSHA(landed), g.again())
	}
	return nil
}

// gateRefusal says why the gate did not pass, and the way on.
func gateRefusal(run runmodel.RunRecord, mode string, gr GateResult, accepted bool) error {
	var b strings.Builder
	fmt.Fprintf(&b, "the gate did not pass: %s\n", gr.CountsText)
	var blocking []string
	for _, p := range gr.Problems {
		note := ""
		if !p.Overridable {
			note = " (not overridable)"
			blocking = append(blocking, p.Text)
		}
		fmt.Fprintf(&b, "  %s%s\n", p.Text, note)
	}
	if gr.JournalHead == "" {
		b.WriteString("  (the gate's verification was not recorded)\n")
	}
	switch {
	case gr.Overridable:
		fmt.Fprintf(&b, "Nothing was landed or committed. Only candidate checks failed: to land anyway, with the reason recorded in the journal: gogol land %s --%s --accept-unverified --reason <text>",
			run.ID, mode)
	case accepted:
		fmt.Fprintf(&b, "Nothing was landed or committed. --accept-unverified covers only candidate checks that diverged, were flaky or timed out, not: %s\n"+
			"Fix the cause, then run gogol land %s --%s again", strings.Join(blocking, "; "), run.ID, mode)
	default:
		fmt.Fprintf(&b, "Nothing was landed or committed. Fix the cause, then run gogol land %s --%s again", run.ID, mode)
	}
	return refuse(KindGateFailed, "%s", b.String())
}

// lastGate is the last gate event of the run that judged commit (or a
// commit with its tree), for the record of a recovered landing; nil when
// there is none.
func (l *lander) lastGate(commit string) *GateResult {
	ctx, co := l.ctx, l.co
	evs, err := l.store.Events(ctx, l.run.ID)
	if err != nil {
		return nil
	}
	tree, _ := l.repo.RevParse(ctx, co.Top, commit+"^{tree}")
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Type != runmodel.EventVerified {
			continue
		}
		v, err := runmodel.ParseVerified(evs[i])
		if err != nil || v.TargetSource != "candidate" {
			continue
		}
		if v.Target != commit {
			if t, err := l.repo.RevParse(ctx, co.Top, v.Target+"^{tree}"); err != nil || t != tree {
				continue
			}
		}
		return &GateResult{Passed: v.Result == runmodel.VerifyVerified, Result: v.Result, Counts: v.Counts, CandidateCounts: v.CandidateCounts,
			Sandbox: v.Sandbox, SandboxDisabled: v.SandboxDisabled, JournalHead: evs[i].Hash}
	}
	return nil
}
