//go:build unix

package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The earlier-attempts block and the failure notes, end to end
// through the engine with scripted agents.

const histHeader = "--- gogol: earlier attempts of this task ---\n"

func wantHas(t *testing.T, block string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(block, w) {
			t.Errorf("block lacks %q:\n%s", w, block)
		}
	}
}

func notesOf(e *env, id, task string) string {
	return filepath.Join(e.stateDir, "runs", id, "artifacts", task, "notes")
}

// Scenario "Rollback task after a review fail", with "Reviewer", "Patch
// readable by the next attempt" and "Review reason in the notes": attempt 3
// gets the reviewer's reason for attempt 2 and the summary of attempt 2's
// rollback; no block holds a line of a patch; reviewers get no block.
func TestHistoryRollbackAfterReviewFail(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rw := newWTRun(t, e, map[string]string{"a.go": "package a\n", "README.md": "readme\n"})
	dir := rw.wt.Root
	agent := &reviewAgent{}
	var mu sync.Mutex
	patchSeen := map[int]bool{}
	failureNote := map[int]string{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		mu.Lock()
		_, err := os.Stat(filepath.Join(r.NotesDir, "rollback", "attempt-1.patch"))
		patchSeen[r.Attempt] = err == nil
		b, _ := os.ReadFile(filepath.Join(r.NotesDir, "failure", "attempt-2.txt"))
		failureNote[r.Attempt] = string(b)
		mu.Unlock()
		switch r.Iteration {
		case 1:
			writeIn(t, dir, "junk.go", "package a // JUNKLINE1\n")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"fail","reason":"go test could not be run"}`}}
		case 2:
			writeIn(t, dir, "README.md", "readme PATCHLINE2\n")
			writeIn(t, dir, "report.go", "package a // PATCHLINE2\n")
		default:
			writeIn(t, dir, "good.go", "package a // good\n")
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass","reason":"implemented"}`}}
	}
	agent.review = func(_ context.Context, r executor.Request) executor.Result {
		if r.Iteration == 2 {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"fail","reason":"Handle errNoState as zero matches"}`}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	id, res := e.runInWT(t, agent, `
  - {id: implement, `+agentTask+`, `+reviewSpec+`, max_iterations: 3, rollback: task_start, checks: [{name: build, command: "true"}, {name: tests, command: "true"}]}
`, rw)
	if res.Status != runmodel.RunSucceeded || len(agent.works) != 3 {
		t.Fatalf("res = %+v, works = %d", res, len(agent.works))
	}
	if agent.works[0].Agent.History != "" {
		t.Errorf("first attempt got a block:\n%s", agent.works[0].Agent.History)
	}
	h2, h3 := agent.works[1].Agent.History, agent.works[2].Agent.History
	wantHas(t, h2, histHeader, "## attempt 1 (iteration 1): succeeded, class unmet\n", "verdict: fail: go test could not be run\n",
		"rollback: before this attempt the tree was put back to the task start (attempt 1); the changes of attempt 1 were undone: 1 paths (restored 0, removed 1), patch ",
		"  created junk.go\n", "rollback/attempt-1.patch")
	wantHas(t, h3, histHeader, "## attempt 2 (iteration 2): succeeded, class unmet\n", "verdict: pass\n",
		"review: fail: Handle errNoState as zero matches\n", "check build: passed\n", "check tests: passed\n",
		"rolled back before attempt 3\n", "## attempt 1 (iteration 1)",
		"the changes of attempt 2 were undone: 2 paths (restored 1, removed 1), patch ",
		"  modified README.md\n", "  created report.go\n", "rollback/attempt-2.patch",
		filepath.Join("artifacts", "implement", "notes")+" holds")
	if strings.Index(h3, "## attempt 2") > strings.Index(h3, "## attempt 1") {
		t.Error("entries are not newest first")
	}
	for i, h := range []string{h2, h3} {
		if strings.Contains(h, "JUNKLINE") || strings.Contains(h, "PATCHLINE") {
			t.Errorf("block %d holds a line of a patch:\n%s", i+2, h)
		}
	}
	if !patchSeen[2] {
		t.Error("attempt 2 could not read rollback/attempt-1.patch")
	}
	if !strings.Contains(failureNote[3], "review: fail: Handle errNoState as zero matches\n") {
		t.Errorf("attempt 3 found failure/attempt-2.txt = %q", failureNote[3])
	}
	for _, r := range agent.reviews {
		if r.Agent.History != "" {
			t.Errorf("reviewer of attempt %d got a block", r.Attempt)
		}
	}
	if _, err := os.Stat(filepath.Join(notesOf(e, id, "implement"), "failure", "attempt-3.txt")); !os.IsNotExist(err) {
		t.Errorf("a succeeded attempt has a failure note: %v", err)
	}
}

// Scenarios "Plain loop without a follow-up prompt", "First attempt",
// "Task without a follow-up prompt" and "Next iteration reads the failure".
func TestHistoryPlainLoop(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_iterations: 3, checks: [{name: tests, command: 'echo "FAIL TestParse in $GOGOL_ITERATION"; test "$GOGOL_ITERATION" -ge 3'}]}
`)
	agent := &sessionAgent{}
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded || len(agent.reqs) != 3 {
		t.Fatalf("res = %+v, %d attempts", res, len(agent.reqs))
	}
	if got := agent.continued(); !sameStrings(got, []string{"", "", ""}) {
		t.Fatalf("continued = %q", got)
	}
	if agent.reqs[0].Agent.History != "" {
		t.Errorf("first attempt got a block:\n%s", agent.reqs[0].Agent.History)
	}
	wantHas(t, agent.reqs[1].Agent.History, histHeader, "## attempt 1 (iteration 1)", "check tests: failed (exit code 1)\n$ ", "FAIL TestParse in 1\n")
	h3 := agent.reqs[2].Agent.History
	wantHas(t, h3, "## attempt 2 (iteration 2)", "## attempt 1 (iteration 1)", "FAIL TestParse in 2\n")
	if strings.Contains(h3, "FAIL TestParse in 1") {
		t.Errorf("an older attempt has its output:\n%s", h3)
	}
	for _, p := range []string{"checks/attempt-1.txt", "failure/attempt-1.txt", "failure/attempt-2.txt"} {
		if _, err := os.Stat(filepath.Join(notesOf(e, id, "a"), p)); err != nil {
			t.Errorf("notes %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(notesOf(e, id, "a"), "failure", "attempt-3.txt")); !os.IsNotExist(err) {
		t.Errorf("success wrote a failure note: %v", err)
	}
}

// Scenario "Continued session": a continued session gets the feedback and
// no block; scenario "No session id": without a session to continue, the
// block.
func TestHistoryContinuedSession(t *testing.T) {
	t.Parallel()
	for _, noSession := range []bool{false, true} {
		e := newEnv(t)
		w := parseWF(t, `
  - {id: a, `+followTask+`, max_iterations: 3, checks: [{name: t, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`)
		agent := &sessionAgent{noSession: noSession}
		if _, res, _ := e.runVerify(t, agent, w); res.Status != runmodel.RunSucceeded || len(agent.reqs) != 2 {
			t.Fatalf("res = %+v", res)
		}
		r := agent.reqs[1]
		switch {
		case !noSession && (r.Agent.ContinueSession != "s1" || r.Agent.Feedback == "" || r.Agent.History != ""):
			t.Errorf("continued: session %q, feedback %q, history %q", r.Agent.ContinueSession, r.Agent.Feedback, r.Agent.History)
		case noSession && (r.Agent.ContinueSession != "" || !strings.Contains(r.Agent.History, "check t: failed")):
			t.Errorf("no session: session %q, history %q", r.Agent.ContinueSession, r.Agent.History)
		}
	}
}

// Scenario "Operator retry": the granted attempt gets the last failure.
func TestHistoryOperatorRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_iterations: 2, checks: [{name: t, command: "true"}]}
`)
	agent := &sessionAgent{reply: func(r executor.Request) executor.Result {
		if r.Attempt <= 2 {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"fail","reason":"cannot find the parser"}`}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}}
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	if res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	wantHas(t, agent.reqs[2].Agent.History, "## attempt 2 (iteration 2): succeeded, class unmet\nverdict: fail: cannot find the parser\n", "## attempt 1")
}

// Scenario "Retry within the iteration": the retry of a stalled attempt
// lists it and the attempt that failed iteration 1.
func TestHistoryRetryWithinIteration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_iterations: 2, max_attempts: 2, checks: [{name: t, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`)
	agent := &sessionAgent{reply: func(r executor.Request) executor.Result {
		if r.Attempt == 2 {
			return executor.Result{Outcome: executor.OutcomeTimeout, ErrorClass: executor.ClassStalled, Error: "stalled: no output for 10m"}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}}
	_, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded || len(agent.reqs) != 3 {
		t.Fatalf("res = %+v, %d attempts", res, len(agent.reqs))
	}
	wantHas(t, agent.reqs[2].Agent.History, "## attempt 2 (iteration 2): timeout, class stalled\n", "error: stalled: no output for 10m\n",
		"## attempt 1 (iteration 1): succeeded, class unmet\n", "check t: failed (exit code 1)\n")
}

// A crash during the rollback before attempt 2, completed on resume: the
// next attempt, which starts without a rollback of its own, is told what
// the recovered rollback undid.
func TestHistoryRecoveredRollback(t *testing.T) {
	e := newEnv(t)
	rw := newWTRun(t, e, rbFiles)
	dir := rw.wt.Root
	var stopped atomic.Bool
	engine.SetRollbackHook(func(s string) bool {
		if s == "restored" && !stopped.Swap(true) {
			e.store.set(func(runmodel.Transition) bool { return true })
			return true
		}
		return false
	})
	t.Cleanup(func() { engine.SetRollbackHook(nil) })
	var mu sync.Mutex
	hist := map[int]string{}
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		mu.Lock()
		hist[r.Attempt] = r.Agent.History
		mu.Unlock()
		if r.Iteration <= 1 {
			debris(r.WorkDir)
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: failVerdict}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	id := rw.id
	if _, err := e.verifyEngine(agent).RunIn(context.Background(), id, parseWF(t, rbLoop), dir, &rw.wt); err == nil {
		t.Fatal("expected an orchestration error")
	}
	e.store.set(nil)
	if res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if atts := e.attempts(id, "fix"); len(atts) != 3 || atts[2].RollbackFrom != 0 {
		t.Fatalf("attempts = %+v", atts)
	}
	wantHas(t, hist[3], "## attempt 2 (iteration 2): infra_error\n", "## attempt 1 (iteration 1)", "rolled back before attempt 2\n",
		"rollback: before attempt 2, whose work never ran, the tree was put back to the task start (attempt 1), completed by recovery after a crash; the changes of attempt 1 were undone: 5 paths (restored 3, removed 2)",
		"  created c.txt\n")
	if _, err := os.Stat(filepath.Join(notesOf(e, id, "fix"), "failure", "attempt-2.txt")); err != nil {
		t.Errorf("no failure note for the attempt ended by recovery: %v", err)
	}
}

// Scenario "Shell task": iteration 2 of a shell loop reads why iteration 1
// failed; a shell task gets no block (it has no prompt).
func TestHistoryShellFailureNote(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - id: s
    executor: shell
    command: 'if [ "$GOGOL_ITERATION" -ge 2 ]; then grep -q "check fixed: failed (exit code 1)" "$GOGOL_ARTIFACT_DIR/failure/attempt-1.txt"; fi'
    max_iterations: 2
    checks: [{name: fixed, command: 'test "$GOGOL_ITERATION" -ge 2'}]
`)
	id, res, _ := e.runVerify(t, nil, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, attempts %+v", res, e.attempts(id, "s"))
	}
}

// Scenario "Link planted by the task": gogol writes nothing through a link
// the task put in place of failure/, and the attempt's outcome stands.
func TestHistoryFailureNoteRefusesLink(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	other := t.TempDir()
	w := parseWF(t, `
  - {id: s, executor: shell, command: 'rm -rf "$GOGOL_ARTIFACT_DIR/failure"; ln -s `+other+` "$GOGOL_ARTIFACT_DIR/failure"; exit 3'}
`)
	id, res, _ := e.runVerify(t, nil, w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	if a := e.lastAttempt(id, "s"); a.Outcome != executor.OutcomeFailed || a.ExitCode == nil || *a.ExitCode != 3 {
		t.Fatalf("attempt = %+v", a)
	}
	if ents, _ := os.ReadDir(other); len(ents) != 0 {
		t.Errorf("gogol wrote through the link: %v", ents)
	}
}

// Scenario "Prompt artifact" (its evidence half): an attempt with a block
// has the tree hash of the same tree reached without one, and no journal
// event holds the block.
func TestHistoryLeavesEvidenceAlone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	work := func(blocked *atomic.Bool) engine.Executor {
		return fakeExec(func(_ context.Context, r executor.Request) executor.Result {
			if r.Agent.History != "" {
				blocked.Store(true)
			}
			if r.TaskID == "fix" && r.Attempt == 1 {
				writeIn(t, r.WorkDir, "junk.txt", "junk\n")
				return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: failVerdict}}
			}
			writeIn(t, r.WorkDir, "d.txt", "done\n")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
		})
	}
	// With a block: iteration 1 fails and is rolled back, iteration 2
	// writes d.txt. Without: one attempt writes d.txt.
	var withBlock, without atomic.Bool
	a := newWTRun(t, e, rbFiles)
	if res := e.runWT(t, work(&withBlock), a, rbLoop); res.Status != runmodel.RunSucceeded {
		t.Fatalf("with block: %+v", res)
	}
	b := newWTRun(t, e, rbFiles)
	if res := e.runWT(t, work(&without), b, strings.Replace(rbLoop, "id: fix", "id: once", 1)); res.Status != runmodel.RunSucceeded {
		t.Fatalf("without block: %+v", res)
	}
	if !withBlock.Load() || without.Load() {
		t.Fatalf("blocks: with %v, without %v", withBlock.Load(), without.Load())
	}
	ta, tb := e.lastAttempt(a.id, "fix"), e.lastAttempt(b.id, "once")
	if ta.TreeSHA256 == "" || ta.TreeSHA256 != tb.TreeSHA256 || ta.CommitSHA == "" || tb.CommitSHA == "" {
		t.Fatalf("anchors: %q (%s) vs %q (%s)", ta.TreeSHA256, ta.CommitSHA, tb.TreeSHA256, tb.CommitSHA)
	}
	if gitOut(t, a.wt.Root, "rev-parse", ta.CommitSHA+"^{tree}") != gitOut(t, b.wt.Root, "rev-parse", tb.CommitSHA+"^{tree}") {
		t.Error("the run commits hold different trees")
	}
	evs, err := e.db.Events(context.Background(), a.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if strings.Contains(ev.Payload, "earlier attempts") || strings.Contains(ev.Payload, "gogol: ") {
			t.Errorf("event %s holds the block: %s", ev.Type, ev.Payload)
		}
	}
	// The start event says what it said before blocks existed.
	running := e.events(a.id, "fix", "task.running")
	if len(running) != 2 || running[1] != `{"attempt":2,"from":"retry_waiting","iteration":2,"rollback_from":1,"to":"running"}` {
		t.Errorf("task.running events: %v", running)
	}
}
