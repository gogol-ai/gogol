//go:build unix

package verify

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// record is step 8: the run.verified event, when the journal check passed
// and the journal did not change while verifying (D13).
func (v *verifier) record(ctx context.Context) error {
	if !v.journalOK {
		v.rep.Note("nothing was recorded: verify does not extend a journal it found broken or rewritten")
		return nil
	}
	wctx := context.WithoutCancel(ctx)
	now, err := v.d.Store.ChainEntries(wctx, v.run.ID)
	if err != nil {
		return refusef("re-read the journal: %v", err)
	}
	if changed(v.p.Entries, now) {
		v.rep.Add(Item{What: "journal", Kind: KindMismatch, Detail: "the journal changed while verifying; nothing was recorded",
			Contrib: Mismatch, Count: CountRecord})
		return nil
	}
	if v.d.Hook != nil {
		v.d.Hook("append", "", "")
	}
	counts := v.rep.Counts()
	detail := map[string]any{
		"result":            v.rep.Result(),
		"workflow_source":   v.source,
		"definitions_match": v.defsMatch,
		"journal_head":      v.journalHead,
		"counts":            counts,
		"version":           v.d.Version,
	}
	if v.target != "" {
		detail["target"], detail["target_source"] = v.target, v.targetSource
		detail["sandbox"] = v.sandboxName
		if v.sandboxDisabled {
			detail["sandbox_disabled"] = true
		}
	}
	if sn := v.snapshot; sn != nil {
		detail["snapshot"] = map[string]any{"commit": sn.commit, "parent": sn.parent, "git_tree": sn.tree, "uncommitted_paths": len(sn.paths)}
	}
	if v.req.Task != "" {
		detail["task"] = v.req.Task
	}
	if v.expectMatched {
		detail["expect_head"] = "matched"
	}
	if rel, err := filepath.Rel(v.d.StateDir, v.dir); err == nil {
		detail["logs"] = filepath.ToSlash(rel)
	}
	if g := v.gate; g != nil {
		kind := SourceBranch
		if v.snapshot != nil {
			kind = SourceSnapshot
		}
		detail["target"], detail["target_source"] = g.candidate, "candidate"
		detail["source"] = map[string]any{"commit": v.target, "kind": kind}
		detail["head"], detail["mode"] = g.head, g.mode
		detail["candidate_counts"] = v.rep.CandidateCounts()
		_, overridable, _ := v.rep.GateVerdict()
		detail["override_applicable"] = overridable
	}
	if err := v.d.Store.AppendRunEvent(wctx, v.run.ID, runmodel.EventVerified, detail, v.d.Now()); err != nil {
		return fmt.Errorf("record the verification: %w", err)
	}
	v.rep.Appended = true
	if es, err := v.d.Store.ChainEntries(wctx, v.run.ID); err == nil && len(es) > 0 && es[len(es)-1].Hash != nil {
		v.rep.EventHash = *es[len(es)-1].Hash
	}
	return nil
}

// changed reports whether the journal gained, lost or changed an event
// since it was read.
func changed(before, now []journal.Entry) bool {
	if len(before) != len(now) {
		return true
	}
	if len(now) == 0 {
		return false
	}
	a, b := before[len(before)-1], now[len(now)-1]
	return a.Seq != b.Seq || (a.Hash == nil) != (b.Hash == nil) || (a.Hash != nil && *a.Hash != *b.Hash)
}

// judgedCommit checks a judged success's commit against its judgement: a new
// commit is the judgement's P with the judgement's O
// as its only parent; an unchanged tree records O itself.
func (v *verifier) judgedCommit(ctx context.Context, d Decision, a runmodel.AttemptRecord, bad func(count, detail string)) error {
	if a.Judgement == "" || d.Approved || d.Accepted {
		return nil
	}
	j, err := rules.ParseJudgement(a.Judgement)
	if err != nil || !j.Anchor.Publishes() {
		return nil // judgementsVsEvents reports an unreadable judgement
	}
	c := a.CommitSHA
	if !a.CommitNew {
		if c != j.Anchor.Parent {
			bad(CountTree, fmt.Sprintf("the tree was unchanged, so the commit must be the judgement's parent %s", short12(j.Anchor.Parent)))
		}
		return nil
	}
	if c != j.Anchor.Commit {
		bad(CountTree, fmt.Sprintf("the judgement prepared commit %s, not this one", short12(j.Anchor.Commit)))
		return nil
	}
	parents, err := v.git.Parents(ctx, v.top, c)
	if err != nil {
		return err
	}
	if len(parents) != 1 || parents[0] != j.Anchor.Parent {
		bad(CountTree, fmt.Sprintf("its parents are %s, the judgement's expected parent is %s", shortList(parents), short12(j.Anchor.Parent)))
	}
	return nil
}

func shortList(shas []string) string {
	if len(shas) == 0 {
		return "none"
	}
	out := make([]string, len(shas))
	for i, s := range shas {
		out[i] = short12(s)
	}
	return strings.Join(out, ", ")
}
