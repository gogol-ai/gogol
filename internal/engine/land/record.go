package land

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// findLanded looks for a squash or merge commit of the run in HEAD's
// first-parent history since the base whose tree is the merge of its first
// parent and the branch tip (and, for a merge, whose second parent is the
// tip): a landing that moved the branch and died before its record. "" when
// there is none.
func (l *lander) findLanded() (sha, kind string, err error) {
	ctx, co, tip := l.ctx, l.co, l.tip
	base := l.run.Worktree.BaseCommit
	if in, err := l.repo.IsAncestor(ctx, co.Top, base, co.Head); err != nil || !in {
		return "", "", err
	}
	x, kind, ok, err := l.repo.FindCandidate(ctx, co.Top, base, co.Head, l.run.ID)
	if err != nil || !ok {
		return "", "", err
	}
	p1, err := l.repo.RevParse(ctx, co.Top, x+"^1")
	if err != nil {
		return "", "", nil
	}
	tree, conflicts, err := l.repo.MergeTree(ctx, co.Top, p1, tip)
	if err != nil || len(conflicts) > 0 {
		return "", "", nil
	}
	if t, err := l.repo.RevParse(ctx, co.Top, x+"^{tree}"); err != nil || t != tree {
		return "", "", nil
	}
	if kind == runmodel.LandModeMerge {
		if p2, err := l.repo.RevParse(ctx, co.Top, x+"^2"); err != nil || p2 != tip {
			return "", "", nil
		}
	}
	return x, kind, nil
}

// recordLanding appends the run.landed event; a failure says the run was
// landed but not recorded.
func (l *lander) recordLanding() error {
	ctx, run, req, anchor, res := l.ctx, l.run, l.req, l.anchor, l.res
	p := runmodel.LandedPayload{Mode: nonEmpty(res.Mode, runmodel.LandModeFF), Branch: res.Branch, Checkout: res.Checkout, HeadBefore: res.HeadBefore, Commit: res.Commit,
		BaseCommit: run.Worktree.BaseCommit, LandCommit: res.LandCommit, TreeSHA256: res.TreeSHA256, CurrentTree: res.CurrentTree,
		AcceptedChanges: res.AcceptedChanges, AlreadyContained: res.AlreadyContained}
	if res.LandCommit != "" {
		p.LandCommitNew = &res.LandCommitNew
	}
	if req.AcceptChanges || req.AcceptUnverified {
		p.Reason = req.Reason
	}
	gated := p.Mode != runmodel.LandModeFF
	if gated {
		p.Source, p.SourceSnapshot, p.Candidate = res.Source, res.SourceSnapshot, res.Commit
		if res.GatedCommit != "" && res.GatedCommit != res.Commit {
			p.GatedCommit = res.GatedCommit
		}
		p.AcceptedUnverified = &res.AcceptedUnverified
		if g := res.Gate; g != nil {
			p.Gate = &runmodel.LandedGatePayload{Result: g.Result, Counts: g.Counts, CandidateCounts: g.CandidateCounts, Overridden: res.Overridden,
				JournalHead: g.JournalHead, Sandbox: g.Sandbox, SandboxDisabled: g.SandboxDisabled}
		}
	}
	if anchor != nil {
		p.Anchor = map[string]any{"task": anchor.Task, "attempt": anchor.Attempt}
	}
	if tree, err := l.repo.RevParse(ctx, res.Checkout, res.Commit+"^{tree}"); err == nil {
		p.GitTree = tree
	}
	b, err := json.Marshal(p)
	var detail map[string]any
	if err == nil {
		err = json.Unmarshal(b, &detail)
	}
	if err == nil && gated && p.Gate == nil {
		detail["gate"] = nil // a recovered landing whose gate event was not found
	}
	if err == nil {
		err = l.store.AppendRunEvent(context.WithoutCancel(ctx), run.ID, runmodel.EventLanded, detail, l.clock.Now())
	}
	if err != nil {
		return fmt.Errorf("run %s was landed into %s at %s but not recorded (%v); run gogol land %s to record it",
			run.ID, res.Branch, shortSHA(res.Commit), err, run.ID)
	}
	return nil
}
