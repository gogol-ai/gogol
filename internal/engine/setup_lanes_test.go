package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/setup"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// The setup of lanes and of their merge candidates, on real git.

// laneSetup is a lane workflow whose setup runs a script outside every
// checkout: the script appends "<for> <lane task>" to calls and then runs
// body, which a test rewrites as an operator fixes a cause.
type laneSetup struct {
	t             *testing.T
	script, calls string
	command       string
}

func newLaneSetup(t *testing.T, body string) *laneSetup {
	t.Helper()
	s := &laneSetup{t: t, calls: filepath.Join(t.TempDir(), "calls")}
	s.command, s.script = setupScript(t, "")
	s.body(body)
	return s
}

func (s *laneSetup) body(body string) {
	s.t.Helper()
	rewrite(s.t, s.script, "echo \"$GOGOL_SETUP_FOR $GOGOL_LANE_TASK\" >> "+s.calls+"\n"+body)
}

// ran is how many times the setup's command started for the kind and task.
func (s *laneSetup) ran(kind, task string) int {
	b, _ := os.ReadFile(s.calls)
	return strings.Count(string(b), kind+" "+task+"\n")
}

func (s *laneSetup) wf(n int, execution, tasks string) *workflow.Workflow {
	s.t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution:\n  worktree: true\n  max_parallel: " + string(rune('0'+n)) +
		"\n  setup: {command: \"" + s.command + "\"}\n" + execution + "tasks:\n" + tasks))
	if err != nil {
		s.t.Fatal(err)
	}
	return w
}

// prepares makes deps/who, which names the checkout it was made in.
const prepares = "mkdir -p deps && echo \"$GOGOL_SETUP_FOR $GOGOL_LANE_TASK\" > deps/who\n"

// setupLanes are two lane tasks whose check passes only in a checkout
// prepared for the task itself, in its lane and on its candidate.
const setupLanes = `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: prepared, command: "grep -q ' a$' deps/who"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/b/**"], isolation: worktree, checks: [{name: prepared, command: "grep -q ' b$' deps/who"}]}
  - {id: final, executor: shell, command: "test -f src/a/a.txt && test -f src/b/b.txt && grep -q '^run $' deps/who", depends_on: [a, b]}
`

func twoLaneAgent() *laneAgent {
	return &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}
}

// of returns the setups of one checkout kind and lane task.
func setupsOf(recs []engine.SetupRecord, kind, task string) []engine.SetupRecord {
	var out []engine.SetupRecord
	for _, r := range recs {
		if r.For == kind && r.LaneTask == task {
			out = append(out, r)
		}
	}
	return out
}

// "New lane prepared" and "Candidate prepared": each lane is set
// up before its agent, each candidate before its checks, with the lane
// task in the environment; a check that needs what only the setup makes
// passes in the lane and on the candidate.
func TestLanesAndCandidatesPrepared(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	s := newLaneSetup(t, prepares)
	agent := twoLaneAgent()
	res := e.runLanes(t, agent, w, s.wf(2, "", setupLanes))
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s, states %v, events %v", res.Status, e.taskStates(t, w.id), e.eventTypes(t, w.id))
	}
	recs := e.setups(t, w.id)
	if len(recs) != 5 || len(setupsOf(recs, workflow.SetupForRun, "")) != 1 {
		t.Fatalf("setups = %+v", recs)
	}
	lanes := e.lanes(t, w.id)
	for _, task := range []string{"a", "b"} {
		l := setupsOf(recs, workflow.SetupForLane, task)
		if len(l) != 1 || !l[0].OK() || l[0].Generation != 1 || l[0].BaseTree == "" || l[0].BaseCommit != lanes[task].Base ||
			l[0].Checkout != lanes[task].Path || l[0].Manifest == "" {
			t.Errorf("lane setup of %s = %+v", task, l)
		}
		c := setupsOf(recs, workflow.SetupForCandidate, task)
		if len(c) != 1 || !c[0].OK() || c[0].Generation != 1 || c[0].Candidate != lanes[task].Candidate || c[0].Manifest != "" {
			t.Errorf("candidate setup of %s = %+v (lane %+v)", task, c, lanes[task])
		}
		if s.ran("lane", task) != 1 || s.ran("candidate", task) != 1 {
			t.Errorf("setup ran for %s: lane %d, candidate %d", task, s.ran("lane", task), s.ran("candidate", task))
		}
		// The lane's setup ended before the agent started there.
		runs := agent.of(task)
		if len(runs) != 1 || !l[0].At.Add(l[0].Duration()).Before(runs[0].end) {
			t.Errorf("attempts of %s: %+v", task, runs)
		}
		if a := e.lastAttempt(w.id, task); a.N != 1 {
			t.Errorf("task %s took %d attempts", task, a.N)
		}
	}
	// What the setups made is in no commit of the run.
	if out := gitOut(t, w.wt.Root, "ls-tree", "-r", "--name-only", "HEAD"); strings.Contains(out, "deps") {
		t.Errorf("the run's branch holds %s", out)
	}
}

// "Setup fails in a lane" and "Retry in the same generation":
// the attempt fails with setup_failed before its agent, other lanes go
// on, nothing is retried by itself and nothing is counted; the operator's
// retry runs the setup again in the same lane.
func TestLaneSetupFailsThenRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	broken := filepath.Join(t.TempDir(), "broken")
	rewrite(t, broken, "")
	s := newLaneSetup(t, "if [ \"$GOGOL_SETUP_FOR $GOGOL_LANE_TASK\" = \"lane a\" ] && [ -f "+broken+" ]; then echo no registry >&2; exit 1; fi\n"+prepares)
	agent := twoLaneAgent()
	// Two agent runs fit: b, and a once. The failed setup must use none.
	wf := s.wf(2, "  max_agent_runs: 2\n", setupLanes)
	res := e.runLanes(t, agent, w, wf)
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunFailed || st["a"] != runmodel.Failed || st["b"] != runmodel.Succeeded || st["final"] != runmodel.Blocked {
		t.Fatalf("status %s, states %v, events %v", res.Status, st, e.eventTypes(t, w.id))
	}
	a := e.lastAttempt(w.id, "a")
	if a.N != 1 || a.Outcome != executor.OutcomeFailed || a.ErrorClass != executor.ClassSetupFailed || !a.NotStarted || a.PGID != 0 ||
		!strings.Contains(a.Error, "status 1") || !strings.Contains(a.Error, "lane-a.1.stderr.log") {
		t.Fatalf("attempt = %+v", a)
	}
	if len(agent.of("a")) != 0 || s.ran("lane", "a") != 1 {
		t.Fatalf("agent ran %d times, setup %d", len(agent.of("a")), s.ran("lane", "a"))
	}
	if l := e.lanes(t, w.id)["a"]; l.State != runmodel.LaneActive || l.Generation != 1 {
		t.Fatalf("lane = %+v", l)
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt != nil {
		t.Fatalf("halted: %+v", run.Halt)
	}
	snap := *wf
	if b, err := engine.LoadBudget(context.Background(), e.db, w.id, &snap); err != nil || b.AgentRuns() != 1 || b.Reserved() != 0 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
	// A plain resume does not run it again: a missing tool does not appear
	// by itself.
	if res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{}); err == nil && res.Status == runmodel.RunSucceeded {
		t.Fatalf("plain resume: %+v", res)
	}
	if s.ran("lane", "a") != 1 {
		t.Fatalf("the setup ran again by itself: %d", s.ran("lane", "a"))
	}

	os.Remove(broken)
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v %v; states %v; events %v", res, err, e.taskStates(t, w.id), e.eventTypes(t, w.id))
	}
	ls := setupsOf(e.setups(t, w.id), workflow.SetupForLane, "a")
	if len(ls) != 2 || ls[0].Result != setup.Failed || !ls[1].OK() || ls[1].Generation != 1 || ls[1].BaseTree != ls[0].BaseTree {
		t.Fatalf("lane setups = %+v", ls)
	}
	if l := e.lanes(t, w.id)["a"]; l.Generation != 1 || l.State != runmodel.LaneMerged {
		t.Errorf("lane = %+v", l)
	}
	if len(agent.of("a")) != 1 {
		t.Errorf("agent ran %d times", len(agent.of("a")))
	}
	if b, err := engine.LoadBudget(context.Background(), e.db, w.id, &snap); err != nil || b.AgentRuns() != 2 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
}

// "Retry after a setup that changed the lane": the setup is
// refused on a lane that is not as it was made, naming the file and the
// lane's base commit; restored, it runs.
func TestLaneSetupRefusedOnChangedLane(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	s := newLaneSetup(t, "if [ \"$GOGOL_SETUP_FOR\" = lane ]; then echo '{\"v\":2}' > package-lock.json; fi\n"+prepares)
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := s.wf(2, "", `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	if res := e.runLanes(t, agent, w, wf); res.Status != runmodel.RunFailed {
		t.Fatalf("status %s", res.Status)
	}
	if a := e.lastAttempt(w.id, "a"); a.ErrorClass != executor.ClassSetupFailed || !strings.Contains(a.Error, "package-lock.json") {
		t.Fatalf("attempt = %+v", a)
	}
	l := e.lanes(t, w.id)["a"]
	s.body(prepares)

	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("retry on the changed lane: %+v %v", res, err)
	}
	a := e.lastAttempt(w.id, "a")
	if a.N != 2 || a.ErrorClass != executor.ClassSetupFailed || !a.NotStarted ||
		!strings.Contains(a.Error, "package-lock.json") || !strings.Contains(a.Error, l.Base[:7]) {
		t.Fatalf("attempt = %+v (lane base %s)", a, l.Base)
	}
	if s.ran("lane", "a") != 1 || len(agent.of("a")) != 0 {
		t.Fatalf("the refused setup ran (%d) or the agent did (%d)", s.ran("lane", "a"), len(agent.of("a")))
	}
	ls := setupsOf(e.setups(t, w.id), workflow.SetupForLane, "a")
	if len(ls) != 2 || ls[1].Result != setup.Refused || len(ls[1].Refused) != 1 || ls[1].Refused[0] != "package-lock.json" {
		t.Fatalf("lane setups = %+v", ls)
	}

	gitOut(t, l.Path, "checkout", l.Base, "--", "package-lock.json")
	res, err = e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry on the restored lane: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if got := e.lanes(t, w.id)["a"]; got.Generation != 1 || got.State != runmodel.LaneMerged {
		t.Errorf("lane = %+v", got)
	}
}

// "Lane already prepared": a second attempt in the generation
// does not run the setup again.
func TestPreparedLaneNotSetUpAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	s := newLaneSetup(t, prepares)
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n", "a.txt": "rewritten\n"}}}
	wf := s.wf(2, "", `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "test -f deps/who"}]}
`)
	if res := e.runLanes(t, agent, w, wf); res.Status != runmodel.RunFailed {
		t.Fatalf("status %s", res.Status)
	}
	if a := e.lastAttempt(w.id, "a"); a.ErrorClass != executor.ClassViolation {
		t.Fatalf("class %s", a.ErrorClass)
	}
	l := e.lanes(t, w.id)["a"]
	gitOut(t, l.Path, "checkout", "HEAD", "--", "a.txt")
	agent.mu.Lock()
	agent.files["a"] = map[string]string{"src/a/a.txt": "a\n"}
	agent.mu.Unlock()
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if s.ran("lane", "a") != 1 || len(agent.of("a")) != 2 {
		t.Errorf("setup ran %d times for %d attempts", s.ran("lane", "a"), len(agent.of("a")))
	}
}

// A new generation of a lane, made after a conflict, is a new checkout: it
// is set up anew.
func TestNewGenerationSetUpAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{".gitignore": "deps/\n", "src/shared.txt": "base\n"})
	s := newLaneSetup(t, prepares)
	agent := &laneAgent{pause: 200 * time.Millisecond, files: map[string]map[string]string{
		"a": {"src/shared.txt": "a\n"}, "b": {"src/shared.txt": "b\n"}, "c": {"other/c.txt": "c\n"}}}
	wf := s.wf(2, "", conflicting)
	if res := e.runLanes(t, agent, w, wf); res.Status != runmodel.RunFailed {
		t.Fatalf("status %s; events %v", res.Status, e.eventTypes(t, w.id))
	}
	conflicted := "b"
	if e.lanes(t, w.id)["b"].State == runmodel.LaneMerged {
		conflicted = "a"
	}
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{conflicted}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	ls := setupsOf(e.setups(t, w.id), workflow.SetupForLane, conflicted)
	l := e.lanes(t, w.id)[conflicted]
	if len(ls) != 2 || !ls[0].OK() || !ls[1].OK() || ls[0].Generation != 1 || ls[1].Generation != 2 ||
		ls[1].BaseCommit != l.Base || ls[1].Checkout != l.Path || ls[0].Manifest == ls[1].Manifest {
		t.Fatalf("lane setups = %+v (lane %+v)", ls, l)
	}
}

// A reservation interrupted before its lane was recorded is completed by
// the resume, and the lane is set up.
func TestCompletedReservationSetUp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	s := newLaneSetup(t, prepares)
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := s.wf(2, "", `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: prepared, command: "grep -q ' a$' deps/who"}]}
`)
	if _, err := e.crashEngine(t, agent, runmodel.EventLaneCreated, "").RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	if l := e.lanes(t, w.id)["a"]; l.State != runmodel.LaneReserved || s.ran("lane", "a") != 0 {
		t.Fatalf("lane %+v, setup ran %d", l, s.ran("lane", "a"))
	}
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if ls := setupsOf(e.setups(t, w.id), workflow.SetupForLane, "a"); len(ls) != 1 || !ls[0].OK() || s.ran("lane", "a") != 1 || s.ran("run", "") != 1 {
		t.Fatalf("lane setups = %+v; run setup ran %d", ls, s.ran("run", ""))
	}
}

// "Setup fails on the candidate": the task fails with
// merge_unverified naming the setup, nothing moves, and the run does not
// halt; so does a setup that changes the candidate's tree.
func TestCandidateSetupFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, fail, word string }{
		{"exit 1", "echo no registry >&2; exit 1", "status 1"},
		{"changed", "echo x > a.txt", "a.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			w := newWTRun(t, e, setupFiles)
			s := newLaneSetup(t, "if [ \"$GOGOL_SETUP_FOR\" = candidate ]; then "+tc.fail+"; fi\n"+prepares)
			agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
			checkCmd, checked := counted(t)
			wf := s.wf(2, "", `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "`+checkCmd+`"}]}
  - {id: other, executor: shell, command: "true"}
`)
			tip := w.head(t)
			res := e.runLanes(t, agent, w, wf)
			st := e.taskStates(t, w.id)
			if res.Status != runmodel.RunFailed || st["a"] != runmodel.Failed || st["other"] != runmodel.Succeeded {
				t.Fatalf("status %s, states %v, events %v", res.Status, st, e.eventTypes(t, w.id))
			}
			if a := e.lastAttempt(w.id, "a"); a.ErrorClass != executor.ClassMergeUnverified {
				t.Errorf("class %s", a.ErrorClass)
			}
			l := e.lanes(t, w.id)["a"]
			if l.State != runmodel.LaneUnverified || l.Abandoned != "the candidate's setup failed" || len(l.Checks) != 0 {
				t.Errorf("lane = %+v", l)
			}
			p := e.payload(t, w.id, "a", runmodel.EventLaneUnverified)
			if why, _ := p["setup"].(string); !strings.Contains(why, "setup: ") || !strings.Contains(why, tc.word) {
				t.Errorf("lane.unverified = %v", p)
			}
			if why, _ := e.payload(t, w.id, "a", "task.failed")["reason"].(string); !strings.Contains(why, "the candidate's setup") {
				t.Errorf("task.failed reason = %q", why)
			}
			// No check ran on the candidate that was not prepared.
			if got := lines(t, checked); strings.Join(got, " ") != "lane" {
				t.Errorf("checks ran: %v", got)
			}
			c := setupsOf(e.setups(t, w.id), workflow.SetupForCandidate, "a")
			if len(c) != 1 || c[0].OK() || c[0].Candidate != l.Candidate {
				t.Errorf("candidate setups = %+v", c)
			}
			run, _ := e.db.GetRun(context.Background(), w.id)
			if run.Halt != nil {
				t.Errorf("halted: %+v", run.Halt)
			}
			if w.head(t) != tip {
				t.Error("the run's branch moved")
			}
		})
	}
}

// A lane in its setup holds a reservation it gives back when the setup
// fails. A second lane the budget has no room for waits for that instead
// of being refused: with one agent run allowed and the first lane's setup
// failing, the second lane's agent runs.
func TestBudgetWaitsForALaneInItsSetup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	// The first lane's setup fails only after the second task was looked at.
	s := newLaneSetup(t, "if [ \"$GOGOL_SETUP_FOR $GOGOL_LANE_TASK\" = \"lane a\" ]; then sleep 1; echo no registry >&2; exit 1; fi\n"+prepares)
	agent := twoLaneAgent()
	wf := s.wf(2, "  max_agent_runs: 1\n", setupLanes)
	res := e.runLanes(t, agent, w, wf)
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunFailed || st["a"] != runmodel.Failed || st["b"] != runmodel.Succeeded {
		t.Fatalf("status %s, states %v, events %v", res.Status, st, e.eventTypes(t, w.id))
	}
	if a := e.lastAttempt(w.id, "a"); a.ErrorClass != executor.ClassSetupFailed {
		t.Errorf("attempt of a = %+v", a)
	}
	if len(agent.of("a")) != 0 || len(agent.of("b")) != 1 {
		t.Errorf("agent runs: a %d, b %d", len(agent.of("a")), len(agent.of("b")))
	}
	snap := *wf
	if b, err := engine.LoadBudget(context.Background(), e.db, w.id, &snap); err != nil || b.AgentRuns() != 1 || b.Reserved() != 0 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
}

// The other way round: the first lane's setup succeeds, so its reservation
// stays, and the task that waited for it is refused for the budget then.
func TestBudgetRefusesOnceTheLaneIsPrepared(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	s := newLaneSetup(t, "if [ \"$GOGOL_SETUP_FOR $GOGOL_LANE_TASK\" = \"lane a\" ]; then sleep 1; fi\n"+prepares)
	agent := twoLaneAgent()
	res := e.runLanes(t, agent, w, s.wf(2, "  max_agent_runs: 1\n", setupLanes))
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunFailed || st["a"] != runmodel.Succeeded || st["b"] != runmodel.Failed {
		t.Fatalf("status %s, states %v, events %v", res.Status, st, e.eventTypes(t, w.id))
	}
	if len(agent.of("a")) != 1 || len(agent.of("b")) != 0 || s.ran("lane", "b") != 0 {
		t.Errorf("agent runs: a %d, b %d; b's setup ran %d times", len(agent.of("a")), len(agent.of("b")), s.ran("lane", "b"))
	}
}

// A run cancelled while a lane's setup runs: the attempt ends cancelled
// with the setup's class, so it uses no agent run and no spend, and the
// resumed run has the whole budget.
func TestCancelledLaneSetupUsesNoBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	started, hang := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "hang")
	rewrite(t, hang, "")
	s := newLaneSetup(t, "if [ \"$GOGOL_SETUP_FOR\" = lane ] && [ -f "+hang+" ]; then : > "+started+"; sleep 60; fi\n"+prepares)
	agent := twoLaneAgent()
	// Two agent runs: one for each task, none to spare.
	wf := s.wf(1, "  max_agent_runs: 2\n", setupLanes)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for i := 0; i < 600; i++ {
			if _, err := os.Stat(started); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
	}()
	res, err := e.verifyEngine(agent).RunIn(ctx, w.id, wf, w.wt.Root, &w.wt)
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res = %+v, %v; states %v", res, err, e.taskStates(t, w.id))
	}
	a := e.lastAttempt(w.id, "a")
	if a.Outcome != executor.OutcomeCancelled || a.ErrorClass != executor.ClassSetupFailed || !a.NotStarted {
		t.Fatalf("attempt = %+v", a)
	}
	snap := *wf
	if b, err := engine.LoadBudget(context.Background(), e.db, w.id, &snap); err != nil || b.AgentRuns() != 0 || b.Reserved() != 0 || b.Spent() != 0 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
	os.Remove(hang)
	res, err = e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; states %v; events %v", res, err, e.taskStates(t, w.id), e.eventTypes(t, w.id))
	}
	if len(agent.of("a")) != 1 || len(agent.of("b")) != 1 {
		t.Errorf("agent runs: a %d, b %d", len(agent.of("a")), len(agent.of("b")))
	}
}
