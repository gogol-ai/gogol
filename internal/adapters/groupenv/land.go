//go:build unix

package groupenv

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/hook"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Land is what a group landing does outside its decisions
// (group.LandEnv).
type Land struct{ env *Env }

// Land is the landing's world over e.
func (e *Env) Land() *Land { return &Land{env: e} }

var _ group.LandEnv = (*Land)(nil)

func (l *Land) Group() *group.Group { return l.env.g }

func (l *Land) Say(format string, a ...any) { fmt.Fprintf(l.env.Out, format+"\n", a...) }

func (l *Land) AfterIntent() { hook.At("group:intent:recorded") }

func (l *Land) MemberLanding(member string) (*group.Landing, error) {
	g := l.env.g
	m := g.Member(member)
	runID := g.Run(member)
	st, err := l.env.Members.Read(l.env.Ctx, *m, runID)
	if err != nil {
		return nil, err
	}
	if !st.Exists {
		return nil, fmt.Errorf("run %s is not in the state of %s (looked in %s)", runID, m.Dir, st.StateDir)
	}
	if st.Landed == nil {
		return nil, nil
	}
	rec := st.Landed
	out := &group.Landing{Member: member, RunID: runID, Branch: rec.Branch, HeadBefore: rec.HeadBefore, Commit: rec.Commit, Mode: rec.Mode,
		Contained: rec.AlreadyContained, JournalHead: st.LandedHash, At: rec.At}
	if rec.Gate != nil {
		out.Gate, out.NoSandbox = rec.Gate.Result, rec.Gate.SandboxDisabled
		if rec.Gate.Overridden {
			out.Overrides = append(out.Overrides, "gate_overridden")
		}
	}
	if rec.AcceptedChanges {
		out.Overrides = append(out.Overrides, "accept_changes")
	}
	if rec.AcceptedUnverified {
		out.Overrides = append(out.Overrides, "accept_unverified")
	}
	in := g.OpenIntent()
	if in != nil {
		out.IntentID = in.ID
	}
	// The record is judged only in a journal that continues the recorded
	// one: an event changed anywhere in it leaves nothing to confirm.
	var ev group.Evidence
	if latest := g.LatestResult(member); latest != nil && st.Journal.OK() && st.Journal.Old == 0 {
		_, ev.Journal = st.Journal.Find(latest.JournalHead)
	}
	// Who moved the branch a landing was found in: only a landing
	// operation of this group under the open intent counts, and each wrote
	// its own name with the move. gogol land run by hand writes none.
	if rec.AlreadyContained && in != nil {
		for _, op := range g.Operations {
			if op.Member != member || op.RunID != runID || op.Kind != group.KindLanding || op.Check || ev.Moved {
				continue
			}
			ev.Moved, _ = worktree.MovedBy(context.WithoutCancel(l.env.Ctx), m.Dir, rec.Branch, rec.Commit, worktree.LandAction(runID, landFor(g.ID, in.ID, op.ID)))
		}
	}
	c := group.Conforms(in, *out, st.Events, g.Receipts(member, runID), ev)
	out.Conforms, out.Why = c.Conforms, c.Why
	return out, nil
}

func (l *Land) Reconcile() error { return l.env.Ops().ReconcileAll() }

func (l *Land) Target(member string) (group.Target, error) {
	ctx := context.WithoutCancel(l.env.Ctx)
	m := l.env.g.Member(member)
	branch, err := worktree.CurrentBranch(ctx, m.Dir)
	if err != nil {
		return group.Target{}, fmt.Errorf("the branch checked out in %s cannot be read: %v", m.Dir, err)
	}
	if branch == "" {
		return group.Target{}, fmt.Errorf("%s is on a detached HEAD; a landing goes into a branch", m.Dir)
	}
	head, err := worktree.RevParse(ctx, m.Dir, "HEAD")
	if err != nil {
		return group.Target{}, fmt.Errorf("HEAD of %s cannot be read: %v", m.Dir, err)
	}
	return group.Target{Branch: branch, Head: head}, nil
}

func (l *Land) DepsAsRecorded(member string) error {
	launch := l.env.g.LatestLaunch(member)
	if launch == nil {
		return nil
	}
	_, err := depsAsRecorded(l.env.Ctx, launch.Deps)
	if err == nil || len(launch.Deps) == 0 || launch.Deps[0].Snapshot == "" {
		return err
	}
	// A snapshot cannot be put back: say how to go on.
	g := l.env.g
	if g.OpenIntent() != nil {
		return fmt.Errorf("%v. Under the open landing intent no run is replaced: land %s by hand with gogol land %s in %s, and the group then ends %s",
			err, member, launch.RunID, g.Member(member).Dir, group.LandingOutside)
	}
	return fmt.Errorf("%v. A snapshot cannot be put back: run %s again with: gogol group resume %s --new-run", err, member, g.ID)
}

// landArgs is the member's landing command: bound to the branch and its
// HEAD, to the recorded tree of every dependency, and to the journal head
// of the member's latest result.
func (l *Land) landArgs(member string, req group.LandRequest, t group.Target, check bool) (args []string, deps []group.DepRecord) {
	g := l.env.g
	args = []string{"land", g.Run(member)}
	if check {
		args = append(args, "--check")
	}
	if req.Mode != runmodel.LandModeFF {
		args = append(args, "--"+req.Mode)
	}
	if req.NoSandbox {
		args = append(args, "--no-sandbox")
	}
	args = append(args, "--into", t.Branch+"@"+t.Head)
	if launch := g.LatestLaunch(member); launch != nil {
		deps = launch.Deps
	}
	for _, d := range deps {
		if d.Snapshot != "" {
			args = append(args, "--require-snapshot", d.Snapshot+"="+d.Tree)
			continue
		}
		args = append(args, "--require-tree", d.Dir+"="+d.Tree)
	}
	if head := trustedHead(g, member); head != "" {
		args = append(args, "--expect-head", head)
	}
	return args, deps
}

// trustedHead is the journal head a member's landing is bound to: that of
// the run's latest result recorded while its journal still continued the
// recorded one. The head of a result marked journal_mismatch is the head of
// a journal nobody vouches for, and is never passed on.
func trustedHead(g *group.Group, member string) string {
	run := g.Run(member)
	for i := len(g.Results) - 1; i >= 0; i-- {
		if r := g.Results[i]; r.Member == member && r.RunID == run && !r.Marks.JournalMismatch {
			return r.JournalHead
		}
	}
	// Never trusted: a head that no journal holds, so the landing refuses.
	if g.LatestResult(member) != nil {
		return strings.Repeat("0", 64)
	}
	return ""
}

func childOutcome(started bool, exit int) string {
	switch {
	case started && exit == exitOK:
		return group.ChildOK
	case started && exit == exitRefused:
		return group.ChildRefused
	}
	return group.ChildFailed
}

func (l *Land) Check(member string, req group.LandRequest, t group.Target) (string, error) {
	gc := l.env
	m := *gc.g.Member(member)
	args, deps := l.landArgs(member, req, t, true)
	runID := gc.g.Run(member)
	fmt.Fprintf(gc.Out, "\n== %s: check: gogol %s\n", member, strings.Join(args, " "))
	op, exit, started, err := gc.Ops().RunOp(group.OpSpec{Member: m, Kind: group.KindLanding, Check: true, RunID: runID, Args: args, Deps: deps})
	if err != nil {
		return "", err
	}
	var code *int
	if started {
		code = &exit
	}
	if err := gc.Ops().EndOp(op, code, group.SettleDecision{Action: group.SettleCheckEnded}); err != nil {
		return "", err
	}
	gc.afterLandingOp(m)
	out := childOutcome(started, exit)
	switch {
	case !started:
		fmt.Fprintf(gc.Out, "  %s: the check was not started\n", member)
	case out == group.ChildFailed:
		fmt.Fprintf(gc.Out, "  %s: gogol land --check ended with exit code %d\n", member, exit)
	}
	if out == group.ChildRefused {
		fmt.Fprintf(gc.Out, "  %s cannot be landed by the group as it is. An override is a decision about one member: land it alone with gogol land %s in %s; the group then ends %s.\n",
			member, runID, m.Dir, group.LandingOutside)
	}
	return out, nil
}

func (l *Land) Land(member string, req group.LandRequest, t group.Target) (string, error) {
	gc := l.env
	in := gc.g.OpenIntent()
	if in == nil {
		return "", errors.New("no landing intent is open")
	}
	intent := in.ID
	m := *gc.g.Member(member)
	args, deps := l.landArgs(member, req, t, false)
	fmt.Fprintf(gc.Out, "\n== %s: gogol %s\n", member, strings.Join(args, " "))
	op, exit, started, err := gc.Ops().RunOp(group.OpSpec{Member: m, Kind: group.KindLanding, RunID: gc.g.Run(member), Args: args, Deps: deps, Intent: intent})
	if err != nil {
		return "", err
	}
	var code *int
	if started {
		code = &exit
	}
	if err := gc.Ops().EndOp(op, code, group.SettleDecision{Action: group.SettleRecoverLanding}); err != nil {
		return "", err
	}
	out := childOutcome(started, exit)
	switch {
	case !started:
		fmt.Fprintf(gc.Out, "  %s: gogol land was not started\n", member)
	case out == group.ChildFailed:
		fmt.Fprintf(gc.Out, "  %s: gogol land ended with exit code %d\n", member, exit)
	}
	ended := map[string]string{group.ChildOK: group.LandingMade, group.ChildRefused: group.LandingRefused, group.ChildFailed: group.LandingFailed}[out]
	if !started {
		// Never started: nothing was changed.
		out, ended = group.ChildRefused, group.LandingRefused
	}
	if err := gc.Tx(func(tx *sqlite.GroupTx) error { return tx.LandingEnded(intent, member, ended) }); err != nil {
		return "", err
	}
	gc.afterLandingOp(m)
	return out, nil
}

func (l *Land) RecordLanding(landing group.Landing) error {
	return l.env.Tx(func(tx *sqlite.GroupTx) error {
		if err := tx.PutLanding(landing); err != nil {
			return err
		}
		if in := l.env.g.OpenIntent(); in != nil {
			if im := in.Member(landing.Member); im != nil && im.RunID == landing.RunID && im.Started && im.Ended == "" {
				if err := tx.LandingEnded(in.ID, landing.Member, group.LandingMade); err != nil {
					return err
				}
			}
			return tx.SetLanding(group.LandingPartial)
		}
		return nil
	})
}

func (l *Land) RecordChecked(results map[string]string, passed bool) error {
	return l.env.Tx(func(tx *sqlite.GroupTx) error {
		return tx.Event(group.EventLandingChecked, "", map[string]any{"passed": passed, "results": results})
	})
}

func (l *Land) RecordIntent(in group.Intent) error {
	return l.env.Tx(func(tx *sqlite.GroupTx) error {
		_, err := tx.AddIntent(in)
		return err
	})
}

func (l *Land) SetExpectedHead(member, head string) error {
	in := l.env.g.OpenIntent()
	if in == nil {
		return errors.New("no landing intent is open")
	}
	return l.env.Tx(func(tx *sqlite.GroupTx) error { return tx.SetExpectedHead(in.ID, member, head) })
}

func (l *Land) Abandon(why string) error {
	in := l.env.g.OpenIntent()
	if in == nil {
		return nil
	}
	return l.env.Tx(func(tx *sqlite.GroupTx) error {
		if err := tx.SetIntentState(in.ID, group.IntentAbandoned, group.EventLandingAbandoned, map[string]any{"why": why}); err != nil {
			return err
		}
		return tx.SetLanding("")
	})
}

func (l *Land) RecordStop(landed, notLanded []string) error {
	return l.env.Tx(func(tx *sqlite.GroupTx) error {
		if err := tx.Event(group.EventLandingStopped, "", map[string]any{"landed": landed, "not_landed": notLanded}); err != nil {
			return err
		}
		return tx.SetLanding(group.LandingPartial)
	})
}

func (l *Land) Finish(state string) error {
	typ := group.LandedEvent(state)
	return l.env.Tx(func(tx *sqlite.GroupTx) error {
		if in := l.env.g.OpenIntent(); in != nil {
			if err := tx.SetIntentState(in.ID, group.IntentClosed, typ, nil); err != nil {
				return err
			}
		} else if err := tx.Event(typ, "", map[string]any{}); err != nil {
			return err
		}
		return tx.SetLanding(state)
	})
}

// afterLandingOp records the member's result after a landing command of
// the group or its check: a gate and a landing append to the member's
// journal. A failure is only reported: the next command reconciles.
func (e *Env) afterLandingOp(m group.Member) {
	if err := e.Ops().ReconcileWith(m, true, false); err != nil {
		fmt.Fprintf(e.Err, "gogol: member %s: its result after the command was not recorded: %v\n", m.ID, err)
	}
}
