//go:build unix

package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	chain "github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Squash and merge landings with a fake gate: the engine's
// order, refusals and record. The real gate is tested in internal/verify
// and internal/cli.

// guardedWF: one guarded shell task, a run commit and a clean worktree.
const guardedWF = `
  - {id: g, executor: shell, command: "printf 'g\n' > g.txt", writes: ["g.txt"]}
`

type fakeGate struct {
	t          *testing.T
	w          wtRun
	result     land.GateResult
	prepareErr error
	onRun      func()
	prepared   int
	requests   []land.GateRequest
	candidates []string
	sources    []string
}

func gatePassed() land.GateResult {
	return land.GateResult{Passed: true, Result: runmodel.VerifyVerified, RunResult: runmodel.VerifyVerified,
		Counts: map[string]int{"reproduced": 1}, CandidateCounts: map[string]int{"reproduced": 1}, Sandbox: "none",
		CountsText: "run verified (1 reproduced); candidate x: 1 reproduced", Report: "the report\n", JournalHead: strings.Repeat("e", 64)}
}

func failedGate(overridable bool) land.GateResult {
	r := gatePassed()
	r.Passed, r.Overridable, r.Result = false, overridable, runmodel.VerifyMismatch
	r.CandidateCounts = map[string]int{"diverged": 1}
	r.CountsText = "run verified (1 reproduced); candidate x: 1 diverged"
	r.Problems = []land.GateProblem{{Text: "candidate: task g, check t: diverged; logs/candidate.g.t.2.stderr.log", Overridable: true}}
	if !overridable {
		r.RunResult = runmodel.VerifyMismatch
		r.Problems = append(r.Problems, land.GateProblem{Text: "definition command: mismatch"})
	}
	return r
}

func (g *fakeGate) Prepare(ctx context.Context, req land.GateRequest) (land.GateSession, error) {
	g.prepared++
	g.requests = append(g.requests, req)
	if g.prepareErr != nil {
		return nil, g.prepareErr
	}
	root := g.w.wt.Root
	tip := gitOut(g.t, root, "rev-parse", "HEAD")
	src, kind := tip, runmodel.VerifySourceBranch
	if gitOut(g.t, root, "status", "--porcelain") != "" {
		c, _, _, err := worktree.Snapshot(ctx, root, tip, "", "", worktree.SnapshotMessage{Run: req.RunID}, time.Unix(0, 0).UTC(),
			filepath.Join(g.t.TempDir(), "snapshot.index"))
		if err != nil {
			g.t.Fatal(err)
		}
		if c != "" {
			src, kind = c, runmodel.VerifySourceSnapshot
		}
	}
	g.sources = append(g.sources, src)
	return &fakeSession{g: g, src: src, kind: kind}, nil
}

type fakeSession struct {
	g         *fakeGate
	src, kind string
}

func (s *fakeSession) Source() (string, string) { return s.src, s.kind }

func (s *fakeSession) Run(ctx context.Context, candidate, head string) (land.GateResult, error) {
	s.g.candidates = append(s.g.candidates, candidate)
	if s.g.onRun != nil {
		s.g.onRun()
	}
	return s.g.result, nil
}

func (e *env) landReq(req land.Request) (land.Result, error) {
	return e.verifyEngine(noAgent()).Land(context.Background(), req)
}

// gatedRun is a succeeded run of y whose base then moved: the operator
// committed op.txt on main.
func (e *env) gatedRun(t *testing.T, y string) (wtRun, *fakeGate) {
	t.Helper()
	w := e.landedRun(t, y)
	writeIn(t, w.top, "op.txt", "op\n")
	gitOut(t, w.top, "add", "op.txt")
	gitOut(t, w.top, "commit", "-q", "-m", "op")
	return w, &fakeGate{t: t, w: w, result: gatePassed()}
}

func (e *env) eventCount(t *testing.T, id string) int {
	t.Helper()
	evs, err := e.store.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

func TestLandSquashBaseMoved(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	head := gitOut(t, w.top, "rev-parse", "main")
	tip := w.head(t)
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	if err != nil {
		t.Fatal(err)
	}
	main := gitOut(t, w.top, "rev-parse", "main")
	if res.Commit != main || res.Candidate != main || res.GatedCommit != main || res.Source != tip || res.Mode != "squash" || res.Commits != 1 {
		t.Fatalf("result %+v", res)
	}
	if got := gitOut(t, w.top, "log", "-1", "--format=%P|%an <%ae>|%B", "main"); !strings.HasPrefix(got, head+"|gogol <gogol@localhost.invalid>|gogol: squash run "+w.id) ||
		!strings.Contains(got, "Gogol-Kind: squash") || !strings.Contains(got, "Gogol-Tree-SHA256: "+res.TreeSHA256) {
		t.Errorf("squash commit: %s", got)
	}
	if gitOut(t, w.top, "show", "main:op.txt") != "op" || gitOut(t, w.top, "show", "main:g.txt") != "g" {
		t.Error("the squash commit lacks the operator's or the run's change")
	}
	if g.prepared != 1 || len(g.candidates) != 1 || g.candidates[0] != main {
		t.Errorf("gate %d %v", g.prepared, g.candidates)
	}
	if st := gitOut(t, w.top, "status", "--porcelain"); st != "" {
		t.Errorf("checkout %q", st)
	}
	p := e.landedPayload(t, w.id)
	gate, _ := p["gate"].(map[string]any)
	if p["mode"] != "squash" || p["commit"] != main || p["candidate"] != main || p["source"] != tip || p["head_before"] != head ||
		p["accepted_unverified"] != false || p["git_tree"] != gitOut(t, w.top, "rev-parse", "main^{tree}") || p["gated_commit"] != nil ||
		gate["result"] != "verified" || gate["overridden"] != false || gate["journal_head"] != strings.Repeat("e", 64) {
		t.Errorf("event %v", p)
	}
	l, err := runmodel.ParseLanded(e.lastEventRecord(t, w.id, runmodel.EventLanded))
	if err != nil || l.Mode != "squash" || l.Source != tip || l.Candidate != main || l.Gate == nil || l.Gate.Overridden {
		t.Errorf("parsed %+v %v", l, err)
	}
	es, err := e.db.ChainEntries(context.Background(), w.id)
	if res := chain.Verify(es); err != nil || !res.OK() {
		t.Errorf("chain after the landing: %+v %v", res, err)
	}
	// Landing twice: already landed, whatever the flag.
	for _, mode := range []string{"", "squash", "merge"} {
		res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: mode, Gate: g})
		if err != nil || !res.AlreadyLanded || res.Mode != "squash" || g.prepared != 1 {
			t.Errorf("%q again: %+v %v", mode, res, err)
		}
	}
}

func (e *env) lastEventRecord(t *testing.T, id, typ string) runmodel.EventRecord {
	t.Helper()
	ev, ok, err := e.store.LastEvent(context.Background(), id, typ)
	if err != nil || !ok {
		t.Fatalf("no %s: %v", typ, err)
	}
	return ev
}

func TestLandMerge(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	head := gitOut(t, w.top, "rev-parse", "main")
	tip := w.head(t)
	runCommit := e.lastAttempt(w.id, "g").CommitSHA
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeMerge, Gate: g})
	if err != nil {
		t.Fatal(err)
	}
	if got := gitOut(t, w.top, "log", "-1", "--format=%P", "main"); got != head+" "+tip || res.Source != tip {
		t.Errorf("parents %s, result %+v", got, res)
	}
	if gitOut(t, w.top, "merge-base", "--is-ancestor", runCommit, "main") != "" {
		t.Error("unreachable")
	}
	if p := e.landedPayload(t, w.id); p["mode"] != "merge" || p["source"] != tip {
		t.Errorf("event %v", p)
	}
}

func TestLandConflictChangesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, guardedWF)
	writeIn(t, w.top, "g.txt", "mine\n")
	gitOut(t, w.top, "add", "g.txt")
	gitOut(t, w.top, "commit", "-q", "-m", "op")
	g := &fakeGate{t: t, w: w, result: gatePassed()}
	before, n := w.snap(t), e.eventCount(t, w.id)
	for _, mode := range []string{"squash", "merge"} {
		_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: mode, Gate: g})
		r := refusedAs(t, err, land.KindConflicts)
		if !strings.Contains(r.Msg, "g.txt") || !strings.Contains(r.Msg, "gogol does not resolve conflicts") {
			t.Errorf("%s", r.Msg)
		}
	}
	if w.snap(t) != before || e.eventCount(t, w.id) != n || len(g.candidates) != 0 {
		t.Errorf("a conflict changed something or ran the gate: %v", g.candidates)
	}
}

func TestLandGateFailureChangesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF) // leftovers: no land commit may be made
	g.result = failedGate(true)
	before, n := w.snap(t), e.eventCount(t, w.id)
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	r := refusedAs(t, err, land.KindGateFailed)
	if !strings.Contains(r.Msg, "the gate did not pass: run verified (1 reproduced); candidate x: 1 diverged") ||
		!strings.Contains(r.Msg, "logs/candidate.g.t.2.stderr.log") || !strings.Contains(r.Msg, "--squash --accept-unverified --reason <text>") {
		t.Errorf("%s", r.Msg)
	}
	if res.Gate == nil || res.Gate.Report != "the report\n" {
		t.Errorf("result %+v", res)
	}
	if w.snap(t) != before || e.eventCount(t, w.id) != n {
		t.Error("a failed gate changed something")
	}
	// Not overridable: the override is refused, naming what it does not cover.
	g.result = failedGate(false)
	_, err = e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g, AcceptUnverified: true, Reason: "x"})
	r = refusedAs(t, err, land.KindGateFailed)
	if !strings.Contains(r.Msg, "definition command: mismatch (not overridable)") || !strings.Contains(r.Msg, "--accept-unverified covers only") {
		t.Errorf("%s", r.Msg)
	}
	if w.snap(t) != before {
		t.Error("a refused override changed something")
	}
}

func TestLandOverride(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	g.result = failedGate(true)
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeMerge, Gate: g,
		AcceptUnverified: true, Reason: "base CI is red"})
	if err != nil || !res.Overridden || !res.AcceptedUnverified {
		t.Fatalf("%+v %v", res, err)
	}
	p := e.landedPayload(t, w.id)
	gate, _ := p["gate"].(map[string]any)
	if p["accepted_unverified"] != true || p["reason"] != "base CI is red" || gate["overridden"] != true || gate["result"] != "mismatch" {
		t.Errorf("event %v", p)
	}
	if msg := gitOut(t, w.top, "log", "-1", "--format=%B", "main"); strings.Contains(msg, "red") {
		t.Errorf("the reason is in the commit: %s", msg)
	}
	// A gate that passes: not overridden, the reason kept.
	e2 := newEnv(t)
	w2, g2 := e2.gatedRun(t, guardedWF)
	if _, err := e2.landReq(land.Request{RunID: w2.id, CheckoutDir: w2.top, Mode: runmodel.LandModeSquash, Gate: g2,
		AcceptUnverified: true, Reason: "x"}); err != nil {
		t.Fatal(err)
	}
	p = e2.landedPayload(t, w2.id)
	if gate, _ := p["gate"].(map[string]any); gate["overridden"] != false || p["reason"] != "x" || p["accepted_unverified"] != true {
		t.Errorf("event %v", p)
	}
}

func TestLandBaseMovedDuringGate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	tip := w.head(t)
	g.onRun = func() {
		writeIn(t, w.top, "during.txt", "op\n")
		gitOut(t, w.top, "add", "during.txt")
		gitOut(t, w.top, "commit", "-q", "-m", "during")
	}
	_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	r := refusedAs(t, err, land.KindBaseMoved)
	if !strings.Contains(r.Msg, "the base moved during verification") || !strings.Contains(r.Msg, "gogol land "+w.id+" --squash again") {
		t.Errorf("%s", r.Msg)
	}
	if gitOut(t, w.top, "log", "-1", "--format=%s", "main") != "during" || w.head(t) != tip ||
		gitOut(t, w.wt.Root, "status", "--porcelain") == "" {
		t.Error("the operator's commit was lost or a land commit was made")
	}
}

func TestLandSquashLeftovers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	tip := w.head(t)
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	if err != nil {
		t.Fatal(err)
	}
	snap := g.sources[0]
	if snap == tip || res.SourceSnapshot != snap {
		t.Fatalf("the gate was not prepared at a snapshot: %v %+v", g.sources, res)
	}
	l := w.head(t)
	if l == tip || res.LandCommit != l || !res.LandCommitNew || res.Source != l ||
		gitOut(t, w.top, "rev-parse", l+"^{tree}") != gitOut(t, w.top, "rev-parse", snap+"^{tree}") {
		t.Errorf("land commit %s, result %+v", l, res)
	}
	if st := gitOut(t, w.wt.Root, "status", "--porcelain"); st != "" {
		t.Errorf("worktree %q", st)
	}
	if gitOut(t, w.top, "show", "main:s.txt") != "s" || gitOut(t, w.top, "log", "-1", "--format=%P", "main") != gitOut(t, w.top, "rev-parse", "main^") {
		t.Error("the squash commit lacks the leftovers")
	}
	p := e.landedPayload(t, w.id)
	if p["source"] != l || p["source_snapshot"] != snap || p["land_commit"] != l {
		t.Errorf("event %v", p)
	}
}

func TestLandMergeLeftovers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	head := gitOut(t, w.top, "rev-parse", "main")
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeMerge, Gate: g})
	if err != nil {
		t.Fatal(err)
	}
	l := w.head(t)
	if res.GatedCommit == res.Commit || gitOut(t, w.top, "log", "-1", "--format=%P", "main") != head+" "+l ||
		gitOut(t, w.top, "rev-parse", res.GatedCommit+"^{tree}") != gitOut(t, w.top, "rev-parse", "main^{tree}") {
		t.Errorf("result %+v", res)
	}
	if p := e.landedPayload(t, w.id); p["gated_commit"] != res.GatedCommit || p["candidate"] != res.Commit {
		t.Errorf("event %v", p)
	}
}

func TestLandWorktreeChangedByGate(t *testing.T) {
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	tip := w.head(t)
	main := gitOut(t, w.top, "rev-parse", "main")
	g.onRun = func() { writeIn(t, w.wt.Root, "s.txt", "changed by a check\n") }
	_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	if err == nil || errors.Is(err, land.ErrRefused) || !strings.Contains(err.Error(), "the worktree changed while landing") ||
		w.head(t) != tip || gitOut(t, w.top, "rev-parse", "main") != main {
		t.Fatalf("%v", err)
	}
	// Changed between the re-hash and the land commit: the commit is left.
	writeIn(t, w.wt.Root, "s.txt", "s\n")
	g.onRun = nil
	engine.SetLandHook(func(stage string) {
		if stage == "before-commit" {
			writeIn(t, w.wt.Root, "late.txt", "late\n")
		}
	})
	defer engine.SetLandHook(nil)
	_, err = e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	if err == nil || errors.Is(err, land.ErrRefused) || !strings.Contains(err.Error(), "stays on "+w.wt.Branch) ||
		w.head(t) == tip || gitOut(t, w.top, "rev-parse", "main") != main {
		t.Fatalf("%v", err)
	}
}

func TestLandBaseRulePerMode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Gate: g})
	r := refusedAs(t, err, land.KindBaseMoved)
	for _, want := range []string{"gogol land " + w.id + " --squash", "gogol land " + w.id + " --merge", "git merge " + w.wt.Branch, "not verified"} {
		if !strings.Contains(r.Msg, want) {
			t.Errorf("lacks %q: %s", want, r.Msg)
		}
	}
}

func TestLandModesRefuseBranchBehindBase(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	top := plainRepo(t, map[string]string{"a.txt": "a\n"})
	writeIn(t, top, "f.txt", "feature\n")
	gitOut(t, top, "switch", "-q", "-c", "feature")
	gitOut(t, top, "add", "-A")
	gitOut(t, top, "commit", "-q", "-m", "feature")
	id := engine.NewRunID(time.Now())
	base := gitOut(t, top, "rev-parse", "HEAD")
	root := filepath.Join(e.stateDir, "worktrees", id)
	if err := worktree.Create(context.Background(), top, root, worktree.Branch(id), base); err != nil {
		t.Fatal(err)
	}
	root, _ = filepath.EvalSymlinks(root)
	w := wtRun{top: top, id: id, wt: runmodel.Worktree{Root: root, Branch: worktree.Branch(id), BaseCommit: base}}
	if res := e.runWT(t, noAgent(), w, guardedWF); res.Status != runmodel.RunSucceeded {
		t.Fatal(res)
	}
	gitOut(t, top, "switch", "-q", "main")
	g := &fakeGate{t: t, w: w, result: gatePassed()}
	before := w.snap(t)
	for _, mode := range []string{"squash", "merge"} {
		_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: top, Mode: mode, Gate: g})
		if r := refusedAs(t, err, land.KindBaseMoved); !strings.Contains(r.Msg, "commits the run did not make") || w.snap(t) != before || g.prepared != 0 {
			t.Errorf("%s: %s", mode, r.Msg)
		}
	}
}

func TestLandSquashBaseNotMoved(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, guardedWF)
	g := &fakeGate{t: t, w: w, result: gatePassed()}
	base := gitOut(t, w.top, "rev-parse", "main")
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	if err != nil {
		t.Fatal(err)
	}
	if gitOut(t, w.top, "log", "-1", "--format=%P", "main") != base || res.Commits != 1 ||
		gitOut(t, w.top, "rev-parse", "main^{tree}") != gitOut(t, w.top, "rev-parse", w.head(t)+"^{tree}") {
		t.Errorf("result %+v", res)
	}
}

func TestLandGateUnavailable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	g.prepareErr = &land.Refusal{Kind: land.KindGateUnavailable, Msg: "no trusted workflow; give --workflow FILE"}
	before := w.snap(t)
	_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	if r := refusedAs(t, err, land.KindGateUnavailable); !strings.Contains(r.Msg, "--workflow") || w.snap(t) != before {
		t.Errorf("%s", r.Msg)
	}
}

func TestLandTreeChangedSquash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	writeIn(t, w.wt.Root, "s.txt", "edited\n")
	_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	r := refusedAs(t, err, land.KindTreeChanged)
	if g.prepared != 0 || !strings.Contains(r.Msg, "cannot be combined with --squash") {
		t.Errorf("%d %s", g.prepared, r.Msg)
	}
}

// Recovery.
func crashAt(t *testing.T, at string, land func()) {
	t.Helper()
	engine.SetLandHook(func(stage string) {
		if stage == at {
			panic("crash")
		}
	})
	defer engine.SetLandHook(nil)
	func() {
		defer func() { recover() }()
		land()
	}()
}

func TestLandRecoveryAfterCandidate(t *testing.T) {
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	main := gitOut(t, w.top, "rev-parse", "main")
	req := land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g}
	var first land.Result
	crashAt(t, "after-candidate", func() { first, _ = e.landReq(req) })
	if gitOut(t, w.top, "rev-parse", "main") != main || len(g.candidates) != 0 {
		t.Fatal("moved before the gate")
	}
	res, err := e.landReq(req)
	if err != nil || len(g.candidates) != 1 || res.Commit != g.candidates[0] {
		t.Fatalf("%+v %v %v", res, err, g.candidates)
	}
	_ = first
}

func TestLandRecoveryAfterLandCommit(t *testing.T) {
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	req := land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g}
	crashAt(t, "before-fast-forward", func() { e.landReq(req) })
	l := w.head(t)
	if gitOut(t, w.wt.Root, "status", "--porcelain") != "" || len(g.candidates) != 1 {
		t.Fatal("no land commit")
	}
	res, err := e.landReq(req)
	if err != nil || w.head(t) != l || res.LandCommit != l || res.LandCommitNew || len(g.candidates) != 2 || g.candidates[0] != g.candidates[1] ||
		res.Commit != g.candidates[0] {
		t.Fatalf("%+v %v %v", res, err, g.candidates)
	}
}

func TestLandRecoveryAfterFastForward(t *testing.T) {
	for _, mode := range []string{"squash", "merge"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			w, g := e.gatedRun(t, landWF)
			req := land.Request{RunID: w.id, CheckoutDir: w.top, Mode: mode, Gate: g}
			crashAt(t, "before-record", func() { e.landReq(req) })
			main := gitOut(t, w.top, "rev-parse", "main")
			if main != g.candidates[0] && mode == "squash" {
				t.Fatal("the fast-forward did not happen")
			}
			res, err := e.landReq(req)
			if err != nil || !res.AlreadyContained || res.Mode != mode || res.Commit != main || len(g.candidates) != 1 ||
				gitOut(t, w.top, "rev-parse", "main") != main {
				t.Fatalf("%+v %v", res, err)
			}
			p := e.landedPayload(t, w.id)
			if p["mode"] != mode || p["already_contained"] != true || p["commit"] != main || p["land_commit"] != w.head(t) {
				t.Errorf("event %v", p)
			}
			// An ff request finds it too.
			if res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top}); err != nil || !res.AlreadyLanded || res.Mode != mode {
				t.Errorf("%+v %v", res, err)
			}
		})
	}
}

func TestLandModeUsage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	for _, req := range []land.Request{
		{RunID: w.id, CheckoutDir: w.top, Mode: "rebase"},
		{RunID: w.id, CheckoutDir: w.top, Mode: "squash", AcceptChanges: true, Reason: "x", Gate: g},
		{RunID: w.id, CheckoutDir: w.top, AcceptUnverified: true, Reason: "x"},
		{RunID: w.id, CheckoutDir: w.top, NoSandbox: true, Gate: g},
	} {
		if _, err := e.landReq(req); err == nil || errors.Is(err, land.ErrRefused) {
			t.Errorf("%+v: %v", req, err)
		}
	}
	if _, err := os.Stat(filepath.Join(w.wt.Root, "g.txt")); err != nil {
		t.Error(err)
	}
	if g.prepared != 0 {
		t.Errorf("the gate was prepared %d times", g.prepared)
	}
}
