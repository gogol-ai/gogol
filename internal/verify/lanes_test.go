//go:build unix

package verify_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
)

const lanesHeader = "version: v1\nname: v\nexecution: {max_parallel: 2, worktree: true}\ntasks:\n"

// lanesWF: two lanes. a's scope check is lane only; b's base check passes
// only when GOGOL_LANE_BASE is the lane's base at its lane commit and the
// expected run tip (a's candidate, a merging first) on its candidate.
// a's tests check reads a side file once b's work is in its tree.
const lanesWF = `
  - id: a
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/a/**"]
    isolation: worktree
    checks:
      - {name: tests, command: "test -f src/a/a.txt && { test ! -f src/b/b.txt || test -f \"$SIDE\"; }"}
      - {name: scope, command: "test -z \"$(git diff --name-only \"$GOGOL_LANE_BASE\" -- . ':!src/a')\"", lane_only: true}
  - id: b
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/b/**"]
    isolation: worktree
    checks:
      - {name: has, command: "test -f src/b/b.txt"}
      - {name: base, command: "git diff --quiet \"$GOGOL_LANE_BASE\" -- src/a", lane_only: true}
`

func newLanesFixture(t *testing.T, tasks string) *fixture {
	t.Helper()
	f := newFixture(t, "", map[string]string{"README": "r\n", "p.md": "p\n"})
	write(t, f.top, "wf.yaml", lanesHeader+tasks)
	git(t, f.top, "commit", "-qam", "wf")
	return f
}

// orderedLanes is passAgent that orders the merges: a task in after starts
// its work only once the lane of the task it names is merged, so that lane
// merges first however slow the machine is.
type orderedLanes struct {
	passAgent
	state string // the state directory, whose database records the lanes
	after map[string]string
}

func (a orderedLanes) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	if first, ok := a.after[r.TaskID]; ok {
		if err := waitMerged(ctx, a.state, r.RunID, first); err != nil {
			now := time.Now()
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error(), StartedAt: now, FinishedAt: now}, nil
		}
	}
	return a.passAgent.Execute(ctx, r)
}

// waitMerged polls the run's lanes until the task's lane is merged. It
// gives up at once when the lane settles any other way.
func waitMerged(ctx context.Context, state, runID, task string) error {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		st, err := laneState(ctx, state, runID, task)
		if err != nil {
			return err
		}
		if st == runmodel.LaneMerged {
			return nil
		}
		if st.Settled() {
			return fmt.Errorf("the lane of %s settled as %s, not merged", task, st)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the lane of %s was not merged in time", task)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// laneState is the recorded state of the task's lane, or "" while the
// run has none.
func laneState(ctx context.Context, state, runID, task string) (runmodel.LaneState, error) {
	s, err := sqlite.OpenReadOnly(ctx, filepath.Join(state, "state.db"))
	if err != nil {
		return "", err
	}
	defer s.Close()
	ls, err := s.Lanes(ctx, runID)
	if err != nil {
		return "", err
	}
	var st runmodel.LaneState
	for _, l := range ls {
		if l.TaskID == task {
			st = l.State
		}
	}
	return st, nil
}

// ordered is the agent with the merges in the order given: each task's
// lane merges before the next one's work starts.
func (f *fixture) ordered(agent passAgent, order ...string) orderedLanes {
	after := map[string]string{}
	for i := 1; i < len(order); i++ {
		after[order[i]] = order[i-1]
	}
	return orderedLanes{passAgent: agent, state: f.state, after: after}
}

var laneFiles = passAgent{writes: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}

// runLanes runs lanesWF with a merging first, the side file present.
func runLanes(t *testing.T) *fixture {
	t.Helper()
	f := newLanesFixture(t, lanesWF)
	side := filepath.Join(f.ext, "side")
	write(t, f.ext, "side", "ok\n")
	t.Setenv("SIDE", side)
	if res := f.run("", f.ordered(laneFiles, "a", "b")); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	return f
}

func (f *fixture) lanes() map[string]runmodel.LaneRecord {
	f.t.Helper()
	s := f.store()
	defer s.Close()
	ls, err := s.Lanes(context.Background(), f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]runmodel.LaneRecord{}
	for _, l := range ls {
		out[l.TaskID] = l
	}
	return out
}

func item(rep *verify.Report, task, what string) (verify.Item, bool) {
	for _, it := range rep.Items {
		if it.Task == task && it.What == what {
			return it, true
		}
	}
	return verify.Item{}, false
}

// Checks re-run on the merge candidate; Integration
// history checked. An untouched run with two merged lanes verifies: each
// lane's checks re-run at its lane commit with the lane's base, and on its
// candidate with the expected run tip, the lane-only check included.
func TestLanesVerify(t *testing.T) {
	f := runLanes(t)
	ls := f.lanes()
	if ls["a"].MergeInto == ls["b"].MergeInto || ls["b"].MergeInto != ls["a"].Candidate {
		t.Fatalf("a did not merge first: a %+v, b %+v", ls["a"], ls["b"])
	}
	before := f.dump()
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "final tree", "reproduced")
	for _, c := range []struct{ task, what string }{
		{"a", "check tests"}, {"a", "check scope"}, {"b", "check has"}, {"b", "check base"},
		{"a", "merge check tests"}, {"a", "merge check scope"}, {"b", "merge check has"}, {"b", "merge check base"},
		{"a", "candidate " + ls["a"].Candidate[:12]}, {"b", "candidate " + ls["b"].Candidate[:12]},
		{"a", "commit " + f.attempt("a").CommitSHA[:12]}, {"b", "commit " + f.attempt("b").CommitSHA[:12]},
	} {
		if it, ok := item(rep, c.task, c.what); !ok || it.Kind != verify.KindReproduced {
			t.Errorf("%s %s: %+v\n%s", c.task, c.what, it, out)
		}
	}
	for _, task := range []string{"a", "b"} {
		if it, ok := item(rep, task, "boundary"); !ok || it.Kind != verify.KindHeld {
			t.Errorf("%s boundary: %+v\n%s", task, it, out)
		}
	}
	if f.dump() != before {
		t.Error("records changed")
	}
	// The checks of the merge were run with their own logs.
	logs, _ := filepath.Glob(filepath.Join(f.state, "verify", f.id, "*", "logs", "merge.b.base.1.stderr.log"))
	if len(logs) != 1 {
		t.Errorf("merge logs: %v", logs)
	}
	// --task names only that task's rows.
	rep, out = f.verify(verify.Request{Task: "b"})
	wantExit(t, rep, out, 0)
	for _, it := range rep.Items {
		if it.Task != "b" && it.Task != "" {
			t.Errorf("row of another task: %+v", it)
		}
	}
}

// Merge breaks a test. a merges after b, so its
// candidate holds b's work, where a's tests read a side file; with the
// side file gone the check fails on the candidate and still passes at a's
// lane commit.
func TestLaneMergeBreaksATest(t *testing.T) {
	// a merges second: its candidate holds b's work, and its tests read
	// the side file there.
	f := newLanesFixture(t, lanesWF)
	side := filepath.Join(f.ext, "side")
	write(t, f.ext, "side", "ok\n")
	t.Setenv("SIDE", side)
	wf := strings.Replace(lanesWF, `      - {name: base, command: "git diff --quiet \"$GOGOL_LANE_BASE\" -- src/a", lane_only: true}
`, "", 1)
	write(t, f.top, "wf.yaml", lanesHeader+wf)
	git(t, f.top, "commit", "-qam", "wf")
	if res := f.run("", f.ordered(laneFiles, "b", "a")); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	ls := f.lanes()
	if ls["a"].MergeInto != ls["b"].Candidate {
		t.Fatalf("b did not merge first: a %+v, b %+v", ls["a"], ls["b"])
	}
	if err := os.Remove(side); err != nil {
		t.Fatal(err)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "merge check tests", "candidate "+ls["a"].Candidate[:12])
	if it, _ := item(rep, "a", "merge check tests"); it.Kind != verify.KindDiverged || !strings.Contains(it.Detail, ls["a"].Candidate[:12]) {
		t.Errorf("merge check: %+v", it)
	}
	// At a's lane commit, without b's work, the check still passes.
	if it, _ := item(rep, "a", "check tests"); it.Kind != verify.KindReproduced {
		t.Errorf("lane check: %+v", it)
	}
}

// Candidate check row edited.
func TestLaneCandidateCheckRowEdited(t *testing.T) {
	f := runLanes(t)
	f.exec(`UPDATE lanes SET record = json_set(record, '$.checks[0].outcome', 'failed') WHERE run_id = ? AND task_id = 'a'`, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "lane check tests")
	it, _ := item(rep, "a", "lane check tests")
	if it.Kind != verify.KindMismatch || !strings.Contains(it.Recorded, "pass") || !strings.Contains(it.Now, "fail") || it.Count != verify.CountRecord {
		t.Errorf("item: %+v", it)
	}
}

// Check missing from the intent.
func TestLaneCheckMissingFromTheIntent(t *testing.T) {
	f := runLanes(t)
	trusted := strings.Replace(lanesWF, `      - {name: has, command: "test -f src/b/b.txt"}`, `      - {name: has, command: "test -f src/b/b.txt"}
      - {name: lint, command: "true"}`, 1)
	write(t, f.ext, "trusted.yaml", lanesHeader+trusted)
	rep, out := f.verify(verify.Request{Workflow: filepath.Join(f.ext, "trusted.yaml")})
	wantExit(t, rep, out, 1, "lane check lint")
	if it, _ := item(rep, "b", "lane check lint"); it.Kind != verify.KindMismatch || it.Recorded != "absent" {
		t.Errorf("item: %+v", it)
	}
}

// Merge commit rewritten.
func TestLaneMergeCommitRewritten(t *testing.T) {
	f := runLanes(t)
	ls := f.lanes()
	cand := ls["b"].Candidate
	// The same parents, another tree.
	write(t, f.wt.Root, "README", "changed\n")
	git(t, f.wt.Root, "add", "README")
	tree := git(t, f.wt.Root, "write-tree")
	forged := git(t, f.wt.Root, "commit-tree", tree, "-p", ls["b"].MergeInto, "-p", ls["b"].LaneTip, "-m", "forged")
	git(t, f.wt.Root, "reset", "-q", "--hard", forged)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "candidate "+cand[:12], "not in the target's first-parent history")
}

// Lane commit outside the candidate.
func TestLaneCommitOutsideTheCandidate(t *testing.T) {
	f := runLanes(t)
	other := f.attempt("b").CommitSHA
	f.exec(`UPDATE task_attempts SET commit_sha = ? WHERE run_id = ? AND task_id = 'a'`, other, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "commit "+other[:12], "not in the history of the lane's tip")
}

// Fast case. One lane: its candidate is its tip, its
// checks re-run there with the lane's base.
func TestLaneFastCase(t *testing.T) {
	f := newLanesFixture(t, `
  - id: a
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/a/**"]
    isolation: worktree
    checks:
      - {name: base, command: "test \"$GOGOL_LANE_BASE\" = \"$BASE\""}
`)
	t.Setenv("BASE", git(t, f.top, "rev-parse", "HEAD"))
	if res := f.run("", laneFiles); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	l := f.lanes()["a"]
	if l.Candidate != l.LaneTip || l.MergeInto != l.Base {
		t.Fatalf("not the fast case: %+v", l)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0)
	for _, what := range []string{"candidate " + l.Candidate[:12], "merge check base", "check base"} {
		if it, ok := item(rep, "a", what); !ok || it.Kind != verify.KindReproduced {
			t.Errorf("%s: %+v\n%s", what, it, out)
		}
	}

	// Fast case rewritten.
	forged := git(t, f.wt.Root, "commit-tree", l.Candidate+"^{tree}", "-p", l.Base, "-m", "forged")
	git(t, f.wt.Root, "reset", "-q", "--hard", forged)
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "candidate "+l.Candidate[:12], "not in the target's first-parent history")
}

// A fast-forward of a run with merged lanes lands the tree
// the last merge judged.
func TestLaneRunLandsFastForward(t *testing.T) {
	f := runLanes(t)
	tip := git(t, f.top, "rev-parse", "refs/heads/"+f.wt.Branch)
	s := f.store()
	eng := newEngine(s, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, f.state, nil)
	res, err := eng.Land(context.Background(), land.Request{RunID: f.id, CheckoutDir: f.top})
	s.Close()
	if err != nil {
		t.Fatalf("land: %v", err)
	}
	if got := git(t, f.top, "rev-parse", "HEAD"); got != tip {
		t.Errorf("HEAD %s, want the run's tip %s (%+v)", got, tip, res)
	}
}

// Lane-only check skipped. A squash and a merge landing pass,
// re-running every other check of the lanes on the candidate and listing
// the lane-only one.
func TestLaneRunGate(t *testing.T) {
	f := runLanes(t)
	f.opCommit(map[string]string{"other.txt": "op\n"})
	for _, mode := range []string{"squash", "merge"} {
		r := f.mustGate(verify.GateRequest{Mode: mode}, nil)
		if !r.out.Passed || r.out.Result != runmodel.VerifyVerified {
			t.Fatalf("%s: outcome %+v\n%s", mode, r.out, r.text)
		}
		var skipped, ran []string
		for _, it := range r.out.Report.Items {
			if !it.Candidate {
				continue
			}
			if it.Detail == "lane only, not re-run here" {
				skipped = append(skipped, it.Task+" "+it.What)
			} else if it.Kind == verify.KindReproduced {
				ran = append(ran, it.Task+" "+it.What)
			}
		}
		if strings.Join(skipped, ",") != "a check scope,b check base" || strings.Join(ran, ",") != "a check tests,b check has" {
			t.Errorf("%s: skipped %v, ran %v\n%s", mode, skipped, ran, r.text)
		}
		if !strings.Contains(r.text, "lane only, not re-run here") {
			t.Errorf("%s: report lacks the lane-only check:\n%s", mode, r.text)
		}
	}
}

// A merge check that changes the candidate's tree does
// not judge the candidate, and the next check runs on the candidate again.
func TestLaneMergeCheckChangingTheTree(t *testing.T) {
	t.Parallel()
	f := newLanesFixture(t, `
  - id: a
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/a/**"]
    isolation: worktree
    checks:
      - {name: writes, command: "case \"$PWD\" in */verify/*) echo x > src/a/a.txt;; esac; true"}
      - {name: has, command: "grep -qx a src/a/a.txt"}
`)
	if res := f.run("", laneFiles); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	l := f.lanes()["a"]
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "the check changed the candidate's tree (src/a/a.txt)")
	var changed int
	for _, it := range rep.Items {
		if it.Task == "a" && it.What == "merge check writes" && it.Kind == verify.KindMismatch && strings.Contains(it.Detail, l.Candidate[:12]) {
			changed++
		}
	}
	if changed != 1 {
		t.Errorf("rows for the changed tree: %d\n%s", changed, out)
	}
	// has ran on the candidate as merged, not on the changed tree.
	if it, _ := item(rep, "a", "merge check has"); it.Kind != verify.KindReproduced {
		t.Errorf("merge check has: %+v\n%s", it, out)
	}
}

// The integration's events form one chain: a missing
// lane.created, a lane.ready of another generation and candidate checks
// out of the trusted order are mismatches.
func TestLaneRecordChain(t *testing.T) {
	for _, c := range []struct {
		name, sql, want string
	}{
		{"no lane.created", `UPDATE execution_events SET type = 'lane.created.x' WHERE run_id = ? AND task_id = 'a' AND type = 'lane.created'`, "lane lane.created"},
		{"ready of another generation", `UPDATE execution_events SET payload = json_set(payload, '$.generation', 2) WHERE run_id = ? AND task_id = 'a' AND type = 'lane.ready'`, "lane generation"},
		{"checks out of order", `UPDATE execution_events SET payload = json_set(payload, '$.checks', json_array(json_extract(payload, '$.checks[1]'), json_extract(payload, '$.checks[0]'))) WHERE run_id = ? AND task_id = 'a' AND type = 'lane.merge_intent'`, "lane checks"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := runLanes(t)
			f.exec(c.sql, f.id)
			f.rechain()
			rep, out := f.verify(verify.Request{})
			wantExit(t, rep, out, 1)
			if it, ok := item(rep, "a", c.want); !ok || it.Kind != verify.KindMismatch {
				t.Errorf("no %q mismatch:\n%s", c.want, out)
			}
		})
	}
}

// A lane whose agent changed nothing is integrated as
// the lane's tip, which is the run's tip: verify accepts it as the first
// lane, after a merge, and before one.
func TestLaneNoOp(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		order []string
		noop  []string
	}{
		// a, first, changes nothing; c after both merges changes nothing.
		"first": {[]string{"a", "b"}, []string{"a", "c"}},
		// a, after b's merge, gets a merge commit with b's tree.
		"after merge": {[]string{"b", "a"}, []string{"c"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLanesFixture(t, `
  - id: a
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/a/**"]
    isolation: worktree
    checks: [{name: ok, command: "true"}]
  - id: b
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/b/**"]
    isolation: worktree
    checks: [{name: has, command: "test -f src/b/b.txt"}]
  - id: c
    executor: agent
    runner: fake
    prompt: p.md
    depends_on: [a, b]
    writes: ["src/c/**"]
    isolation: worktree
    checks: [{name: ok, command: "true"}]
`)
			agent := passAgent{writes: map[string]map[string]string{"b": {"src/b/b.txt": "b\n"}}}
			if res := f.run("", f.ordered(agent, c.order...)); res.Status != runmodel.RunSucceeded {
				t.Fatalf("run: %+v", res)
			}
			ls := f.lanes()
			for _, task := range c.noop {
				if l := ls[task]; l.Candidate != l.MergeInto || l.Candidate != l.LaneTip {
					t.Fatalf("%s: not a no-op integration: %+v", task, l)
				}
			}
			rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
			wantExit(t, rep, out, 0, "reproduced")
		})
	}
}

// A no-op integration takes its place in the merge
// order. Here a merges, then n changes nothing, then b merges; n's records
// are rewritten to place it at b's candidate, after b: the journal's order
// a, n, b is not the history's a, b, n.
func TestLaneNoOpOrder(t *testing.T) {
	t.Parallel()
	f := newLanesFixture(t, `
  - id: a
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/a/**"]
    isolation: worktree
    checks: [{name: ok, command: "true"}]
  - id: n
    executor: agent
    runner: fake
    prompt: p.md
    depends_on: [a]
    writes: ["src/n/**"]
    isolation: worktree
    checks: [{name: ok, command: "true"}]
  - id: b
    executor: agent
    runner: fake
    prompt: p.md
    depends_on: [n]
    writes: ["src/b/**"]
    isolation: worktree
    checks: [{name: ok, command: "true"}]
`)
	agent := passAgent{writes: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}
	if res := f.run("", agent); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	ls := f.lanes()
	if l := ls["n"]; l.Candidate != l.MergeInto || l.Candidate != ls["a"].Candidate {
		t.Fatalf("n is not a no-op after a: %+v", l)
	}
	later := ls["b"].Candidate
	for _, k := range []string{"base", "lane_tip", "merge_into", "candidate"} {
		f.exec(`UPDATE execution_events SET payload = json_set(payload, '$.`+k+`', ?) WHERE run_id = ? AND task_id = 'n' AND type LIKE 'lane.%' AND json_extract(payload, '$.`+k+`') IS NOT NULL`, later, f.id)
	}
	f.rechain()
	rep, out := f.verify(verify.Request{Task: "b"})
	found := false
	for _, it := range rep.Items {
		if it.Task == "b" && strings.Contains(it.Detail, "not in the target's first-parent history in the order the journal records them") {
			found = true
		}
	}
	if !found {
		t.Errorf("b's merge after n's is not out of order:\n%s", out)
	}
}

// The candidate's tree is the merge of the run's tip and
// the lane's tip, made again: a candidate with the right parents and a
// file of its own, recorded in the journal and the lane as if gogol had
// made it, is a mismatch.
func TestLaneCandidateIsNotTheMerge(t *testing.T) {
	f := runLanes(t)
	l := f.lanes()["b"]
	git(t, f.wt.Root, "read-tree", l.Candidate)
	write(t, f.wt.Root, "extra.txt", "x\n")
	git(t, f.wt.Root, "update-index", "--add", "extra.txt")
	tree := git(t, f.wt.Root, "write-tree")
	forged := git(t, f.wt.Root, "commit-tree", tree, "-p", l.MergeInto, "-p", l.LaneTip, "-m", "forged")
	git(t, f.wt.Root, "reset", "-q", "--hard", forged)
	for _, typ := range []string{"lane.merge_intent", "lane.merged"} {
		f.exec(`UPDATE execution_events SET payload = json_set(payload, '$.candidate', ?) WHERE run_id = ? AND task_id = 'b' AND type = ?`, forged, f.id, typ)
	}
	f.exec(`UPDATE lanes SET record = json_set(record, '$.candidate', ?) WHERE run_id = ? AND task_id = 'b'`, forged, f.id)
	f.rechain()
	rep, out := f.verify(verify.Request{Task: "b"})
	found := false
	for _, it := range rep.Items {
		if it.Task == "b" && strings.Contains(it.Detail, "is not the merge of the expected run tip") {
			found = true
		}
	}
	if !found || exitOf(rep) == 0 {
		t.Errorf("the forged merge is not caught:\n%s", out)
	}
}

// The lane's tip descends from the lane's base, also
// when the candidate is a merge commit.
func TestLaneTipNotFromItsBase(t *testing.T) {
	f := runLanes(t)
	l := f.lanes()["b"]
	// A base the lane's tip does not descend from: a commit of its own.
	other := git(t, f.wt.Root, "commit-tree", l.MergeInto+"^{tree}", "-m", "elsewhere")
	for _, typ := range []string{"lane.created", "lane.merge_intent"} {
		f.exec(`UPDATE execution_events SET payload = json_set(payload, '$.base', ?) WHERE run_id = ? AND task_id = 'b' AND type = ?`, other, f.id, typ)
	}
	f.exec(`UPDATE lanes SET record = json_set(record, '$.base', ?) WHERE run_id = ? AND task_id = 'b'`, other, f.id)
	f.rechain()
	rep, out := f.verify(verify.Request{Task: "b"})
	found := false
	for _, it := range rep.Items {
		if it.Task == "b" && strings.Contains(it.Detail, "does not descend from the lane's base") {
			found = true
		}
	}
	if !found {
		t.Errorf("a lane tip outside its base's history is not caught:\n%s", out)
	}
}
