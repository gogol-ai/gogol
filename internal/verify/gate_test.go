//go:build unix

package verify_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/verifyenv"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// The gate of a squash or merge landing, driven as
// gogol land drives it: under the run's lock, Gate, the candidate from
// git objects, then RunGate.

// opCommit commits files on main as the operator.
func (f *fixture) opCommit(files map[string]string) {
	f.t.Helper()
	for p, c := range files {
		write(f.t, f.top, p, c)
	}
	git(f.t, f.top, "add", "-A")
	git(f.t, f.top, "commit", "-q", "-m", "op")
}

type gateRun struct {
	out       *verify.GateOutcome
	text      string
	candidate string
	source    string
	kind      string
}

func (f *fixture) gate(req verify.GateRequest, deps func(*verify.Deps)) (*gateRun, error) {
	f.t.Helper()
	ctx := context.Background()
	s := f.store()
	defer s.Close()
	release, err := rundir.Lock(f.state, f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	defer release()
	d := verify.Deps{Store: s, StateDir: f.state, Shell: &shell.Executor{}, Sandbox: probedSandbox(noSandbox), Version: "test"}
	if deps != nil {
		deps(&d)
	}
	d = verifyenv.Fill(d) // a collaborator the test did not name is this machine's
	req.RunID, req.Dir = f.id, f.top
	if req.Mode == "" {
		req.Mode = "squash"
	}
	g, err := verify.Gate(ctx, d, req)
	if err != nil {
		return nil, err
	}
	r := &gateRun{}
	r.source, r.kind = g.Source()
	head := git(f.t, f.top, "rev-parse", "HEAD")
	tree, conflicts, err := worktree.MergeTree(ctx, f.top, head, r.source)
	if err != nil || conflicts != nil {
		f.t.Fatalf("merge: %v %v", conflicts, err)
	}
	if r.candidate, err = worktree.CommitTreeCandidate(ctx, f.top, tree, []string{head}, worktree.CandidateMessage{Run: f.id, Kind: req.Mode}, time.Unix(0, 0)); err != nil {
		f.t.Fatal(err)
	}
	if r.out, err = g.RunGate(ctx, r.candidate, head); err != nil {
		return nil, err
	}
	var b strings.Builder
	r.out.Report.Render(&b)
	r.text = b.String()
	return r, nil
}

func (f *fixture) mustGate(req verify.GateRequest, deps func(*verify.Deps)) *gateRun {
	f.t.Helper()
	r, err := f.gate(req, deps)
	if err != nil {
		f.t.Fatalf("gate: %v", err)
	}
	return r
}

// gateWF is tddWF with a check that fails once a file named broken exists.
const gateWF = tddWF + `      - {name: clean, command: "test ! -e broken"}
`

func TestGatePasses(t *testing.T) {
	t.Parallel()
	f := newFixture(t, gateWF, map[string]string{"README": "r\n"})
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	f.opCommit(map[string]string{"other.txt": "op\n"})
	tip := git(t, f.top, "rev-parse", "refs/heads/"+f.wt.Branch)
	head := git(t, f.top, "rev-parse", "HEAD")
	before := f.dump()
	r := f.mustGate(verify.GateRequest{}, nil)
	if !r.out.Passed || r.out.Overridable || r.kind != verify.SourceBranch || r.source != tip || r.out.Result != runmodel.VerifyVerified {
		t.Fatalf("outcome %+v\n%s", r.out, r.text)
	}
	if r.out.Counts["reproduced"] != 3 || r.out.CandidateCounts["reproduced"] != 3 || r.out.EventHash == "" {
		t.Errorf("counts %v %v %q", r.out.Counts, r.out.CandidateCounts, r.out.EventHash)
	}
	for _, want := range []string{"Candidate: " + r.candidate[:12], "Candidate checks on " + r.candidate[:12] + ":", "checks ran unconfined",
		"; candidate " + r.candidate[:12] + ": 3 reproduced (run succeeded, land gate)"} {
		if !strings.Contains(r.text, want) {
			t.Errorf("report lacks %q:\n%s", want, r.text)
		}
	}
	if f.dump() != before {
		t.Error("the gate changed the run's records")
	}
	if f.worktreeListed() {
		t.Error("temporary worktree left")
	}
	p, ok := f.lastEvent(runmodel.EventVerified)
	src, _ := p["source"].(map[string]any)
	cc, _ := p["candidate_counts"].(map[string]any)
	if !ok || p["target"] != r.candidate || p["target_source"] != "candidate" || src["commit"] != tip || src["kind"] != "branch" ||
		p["head"] != head || p["mode"] != "squash" || p["result"] != "verified" || p["override_applicable"] != false || cc["reproduced"] != float64(3) ||
		p["sandbox"] != "none" {
		t.Errorf("event %v", p)
	}
	s := f.store()
	defer s.Close()
	ev, _, _ := s.LastEvent(context.Background(), f.id, runmodel.EventVerified)
	v, err := runmodel.ParseVerified(ev)
	if err != nil || v.TargetSource != "candidate" || v.Source == nil || v.Source.Kind != "branch" || v.Head != head || v.Mode != "squash" ||
		v.CandidateCounts["reproduced"] != 3 || v.Hash != r.out.EventHash {
		t.Errorf("parsed %+v %v", v, err)
	}
	es, _ := s.ChainEntries(context.Background(), f.id)
	if res := journal.Verify(es); !res.OK() || res.Head != r.out.EventHash {
		t.Errorf("chain after the gate: %+v", res)
	}
	logs, _ := filepath.Glob(filepath.Join(f.state, "verify", f.id, "*", "logs", "candidate.implement.tests.1.stdout.log"))
	if len(logs) != 1 {
		t.Errorf("candidate logs: %v", logs)
	}
}

func TestGateCandidateResults(t *testing.T) {
	t.Parallel()
	ext := realTemp(t)
	flag := filepath.Join(ext, "flag")
	for name, c := range map[string]struct {
		check       string
		kind        string
		overridable bool
	}{
		"diverged": {check: `{name: c, command: "test ! -e broken"}`, kind: verify.KindDiverged, overridable: true},
		"flaky": {check: `{name: c, command: "test ! -e broken || { test -e '` + flag + `' && exit 0; touch '` + flag + `'; exit 1; }"}`,
			kind: verify.KindFlaky, overridable: true},
		"timeout": {check: `{name: c, command: "test ! -e broken || sleep 5", timeout: 1s}`, kind: verify.KindCouldNotRun, overridable: true},
	} {
		t.Run(name, func(t *testing.T) {
			os.Remove(flag)
			f := newFixture(t, `
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - `+c.check+`
`, nil)
			if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
				t.Fatalf("run: %+v", res)
			}
			f.opCommit(map[string]string{"broken": "b\n"})
			r := f.mustGate(verify.GateRequest{}, nil)
			var it verify.Item
			for _, i := range r.out.Report.Items {
				if i.Candidate {
					it = i
				}
			}
			if r.out.Passed || r.out.Overridable != c.overridable || it.Kind != c.kind || r.out.RunResult != runmodel.VerifyVerified {
				t.Fatalf("outcome %+v item %+v\n%s", r.out, it, r.text)
			}
			if len(r.out.Problems) != 1 || !strings.Contains(r.out.Problems[0].Text, "candidate: task implement, check c") ||
				!strings.Contains(r.out.Problems[0].Text, "logs/candidate.implement.c.") {
				t.Errorf("problems %+v", r.out.Problems)
			}
			if p, _ := f.lastEvent(runmodel.EventVerified); p["override_applicable"] != true {
				t.Errorf("event %v", p)
			}
		})
	}
}

// failingShell runs the shell executor, but from call n on its checks do
// not start.
type failingShell struct {
	mu    sync.Mutex
	calls int
	from  int
}

func (s *failingShell) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	s.mu.Lock()
	s.calls++
	n := s.calls
	s.mu.Unlock()
	if n >= s.from {
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: "the check could not start"}, nil
	}
	return (&shell.Executor{}).Execute(ctx, r)
}

func TestGateCandidateCouldNotStart(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, map[string]string{"README": "r\n"})
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	f.opCommit(map[string]string{"other.txt": "op\n"})
	r := f.mustGate(verify.GateRequest{}, func(d *verify.Deps) { d.Shell = &failingShell{from: 3} })
	if r.out.Passed || r.out.Overridable || r.out.CandidateCounts["could_not_run"] != 2 || r.out.RunResult != runmodel.VerifyVerified {
		t.Fatalf("outcome %+v\n%s", r.out, r.text)
	}
}

func TestGateOrderAndTrustedDefinitions(t *testing.T) {
	t.Parallel()
	// The trusted file lists b before a; the run's own snapshot a before b.
	trusted := `
  - id: b
    executor: shell
    command: "printf 'b\n' > b.txt"
    writes: ["b.txt"]
    checks:
      - {name: cb, command: "test -s b.txt && echo trusted-ran"}
  - id: a
    executor: shell
    command: "printf 'a\n' > a.txt"
    writes: ["a.txt"]
    checks:
      - {name: ca, command: "test -s a.txt"}
`
	f := newFixture(t, trusted, nil)
	snapshot := `
  - id: a
    executor: shell
    command: "printf 'a\n' > a.txt"
    writes: ["a.txt"]
    checks:
      - {name: ca, command: "test -s a.txt"}
  - id: b
    executor: shell
    command: "printf 'b\n' > b.txt"
    writes: ["b.txt"]
    checks:
      - {name: cb, command: "true"}
`
	if res := f.run(snapshot, nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	f.opCommit(map[string]string{"other.txt": "op\n"})
	var order []string
	r := f.mustGate(verify.GateRequest{}, func(d *verify.Deps) {
		d.Hook = func(stage, task, check string) {
			if stage == "check" {
				order = append(order, task)
			}
		}
	})
	if len(order) < 2 || !slices.Equal(order[len(order)-2:], []string{"b", "a"}) {
		t.Errorf("candidate order %v", order)
	}
	if r.out.Passed || r.out.Overridable || r.out.RunResult != runmodel.VerifyMismatch {
		t.Errorf("a definition mismatch passed or is overridable: %+v", r.out)
	}
	found := false
	for _, p := range r.out.Problems {
		found = found || (strings.Contains(p.Text, "definition") && !p.Overridable)
	}
	if !found {
		t.Errorf("problems %+v", r.out.Problems)
	}
	logs, _ := filepath.Glob(filepath.Join(f.state, "verify", f.id, "*", "logs", "candidate.b.cb.1.stdout.log"))
	if len(logs) != 1 {
		t.Fatalf("logs %v", logs)
	}
	if data, _ := os.ReadFile(logs[0]); !strings.Contains(string(data), "trusted-ran") {
		t.Errorf("the candidate check did not run the trusted command: %q", data)
	}
}

func TestGateBrokenChain(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, map[string]string{"README": "r\n"})
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	f.opCommit(map[string]string{"other.txt": "op\n"})
	f.exec(`UPDATE execution_events SET payload = replace(payload, '"attempt":1', '"attempt":1,"x":1') WHERE run_id = ? AND type = 'task.succeeded'`, f.id)
	n := len(strings.Split(f.dumpEvents(), "\n"))
	r := f.mustGate(verify.GateRequest{}, nil)
	if r.out.Passed || r.out.Overridable || r.out.EventHash != "" {
		t.Fatalf("outcome %+v", r.out)
	}
	if !strings.Contains(r.out.Problems[0].Text, "the journal's chain is broken") {
		t.Errorf("problems %+v", r.out.Problems)
	}
	if len(strings.Split(f.dumpEvents(), "\n")) != n {
		t.Error("an event was appended to a broken journal")
	}
}

func (f *fixture) dumpEvents() string {
	f.t.Helper()
	rows, err := f.sqlDB().Query(`SELECT type FROM execution_events WHERE run_id = ? ORDER BY seq`, f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

func TestGateSnapshotSource(t *testing.T) {
	t.Parallel()
	f := leftoverRun(t)
	f.opCommit(map[string]string{"other.txt": "op\n"})
	r := f.mustGate(verify.GateRequest{}, nil)
	if r.kind != verify.SourceSnapshot || !r.out.Passed {
		t.Fatalf("%s %+v\n%s", r.kind, r.out, r.text)
	}
	p, _ := f.lastEvent(runmodel.EventVerified)
	src, _ := p["source"].(map[string]any)
	if src["kind"] != "snapshot" || src["commit"] != r.source || snapshotOf(t, p)["commit"] != r.source {
		t.Errorf("event %v", p)
	}
}

func TestGateUnavailable(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	_, err := f.gate(verify.GateRequest{Workflow: filepath.Join(f.ext, "missing.yaml")}, nil)
	var refusal *verify.Error
	if err == nil || !errors.As(err, &refusal) {
		t.Errorf("err %v", err)
	}
}

// The target of a squash-landed run whose branch is gone is the landing's
// source.
func TestVerifySquashLandedRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, map[string]string{"README": "r\n"})
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	f.opCommit(map[string]string{"other.txt": "op\n"})
	ctx := context.Background()
	tip := git(t, f.top, "rev-parse", "refs/heads/"+f.wt.Branch)
	head := git(t, f.top, "rev-parse", "HEAD")
	tree, _, err := worktree.MergeTree(ctx, f.top, head, tip)
	if err != nil {
		t.Fatal(err)
	}
	squash, err := worktree.CommitTreeCandidate(ctx, f.top, tree, []string{head}, worktree.CandidateMessage{Run: f.id, Kind: "squash"}, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	git(t, f.top, "merge", "-q", "--ff-only", squash)
	s := f.store()
	if err := s.AppendRunEvent(ctx, f.id, runmodel.EventLanded, map[string]any{"mode": "squash", "branch": "main", "commit": squash,
		"candidate": squash, "source": tip, "head_before": head}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	git(t, f.top, "worktree", "remove", "--force", f.wt.Root)
	git(t, f.top, "branch", "-D", f.wt.Branch)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "landed commit "+tip[:12])
	if strings.Contains(out, squash[:12]) {
		t.Errorf("the squash commit was judged:\n%s", out)
	}
	git(t, f.top, "reflog", "expire", "--expire=now", "--all")
	git(t, f.top, "gc", "-q", "--prune=now")
	_, _, err = f.verifyWith(ctx, verify.Request{}, nil)
	var refusal *verify.Error
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Msg, "the landing's source commit") || !strings.Contains(refusal.Msg, "--at COMMIT") {
		t.Errorf("err %v", err)
	}
}

func TestGateVerdict(t *testing.T) {
	t.Parallel()
	cand := func(kind string, c verify.Contribution, timeout bool) verify.Item {
		return verify.Item{Task: "t", What: "check c", Kind: kind, Contrib: c, Candidate: true, Timeout: timeout}
	}
	own := func(what, kind string, c verify.Contribution) verify.Item {
		return verify.Item{What: what, Kind: kind, Contrib: c}
	}
	ok := cand(verify.KindReproduced, verify.Neutral, false)
	for name, c := range map[string]struct {
		items               []verify.Item
		passed, overridable bool
	}{
		"clean":              {items: []verify.Item{own("final tree", verify.KindReproduced, verify.Neutral), ok}, passed: true},
		"neutral candidates": {items: []verify.Item{cand(verify.KindFailNowPasses, verify.Neutral, false), cand(verify.KindExitDiffers, verify.Neutral, false)}, passed: true},
		"diverged":           {items: []verify.Item{ok, cand(verify.KindDiverged, verify.Mismatch, false)}, overridable: true},
		"flaky":              {items: []verify.Item{cand(verify.KindFlaky, verify.Unverifiable, false)}, overridable: true},
		"timeout":            {items: []verify.Item{cand(verify.KindCouldNotRun, verify.Unverifiable, true)}, overridable: true},
		"could not start":    {items: []verify.Item{cand(verify.KindCouldNotRun, verify.Unverifiable, false)}},
		"chain break":        {items: []verify.Item{own("journal", verify.KindMismatch, verify.Mismatch), ok}},
		"definition":         {items: []verify.Item{own("definition command", verify.KindMismatch, verify.Mismatch), cand(verify.KindDiverged, verify.Mismatch, false)}},
		"record":             {items: []verify.Item{own("record", verify.KindMismatch, verify.Mismatch)}},
		"commit":             {items: []verify.Item{own("commit abc", verify.KindMismatch, verify.Mismatch)}},
		"boundary":           {items: []verify.Item{own("boundary", verify.KindViolation, verify.Mismatch)}},
		"unattributed":       {items: []verify.Item{own("boundary", verify.KindUnattributed, verify.Unverifiable), cand(verify.KindDiverged, verify.Mismatch, false)}},
		"own flaky":          {items: []verify.Item{own("check c", verify.KindFlaky, verify.Unverifiable)}},
	} {
		r := &verify.Report{Items: c.items}
		passed, overridable, problems := r.GateVerdict()
		if passed != c.passed || overridable != c.overridable || (passed && len(problems) > 0) || (!passed && len(problems) == 0) {
			t.Errorf("%s: passed %v overridable %v problems %v", name, passed, overridable, problems)
		}
	}
}
