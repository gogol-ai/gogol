//go:build unix

package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflowfile"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Deciding assumptions.

// file builds a decisions file for the task's attempt: "id" accepts,
// "id=answer" rejects.
func file(task string, attempt int, decisions ...string) engine.DecisionsFile {
	f := engine.DecisionsFile{Path: task + ".yaml", Task: task, Attempt: attempt}
	for _, d := range decisions {
		id, answer, rejected := strings.Cut(d, "=")
		f.Decisions = append(f.Decisions, runmodel.AssumptionDecision{ID: id, Accept: !rejected, Answer: answer})
	}
	return f
}

func files(fs ...engine.DecisionsFile) engine.Decisions { return engine.Decisions{Assumptions: fs} }

func (e *env) rowStates(runID, task string) string {
	var out []string
	for _, r := range e.assumptions(runID, task) {
		out = append(out, r.ID+":"+string(r.State))
	}
	return strings.Join(out, " ")
}

// exec1 changes the state database as something outside gogol would.
func exec1(t *testing.T, e *env, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(e.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

// forgetJudgements makes a run's attempts look as a binary before
// judgements left them: no judgement stored.
func forgetJudgements(t *testing.T, e *env, id string) {
	t.Helper()
	exec1(t, e, "UPDATE task_attempts SET judgement = NULL WHERE run_id = '"+id+"'")
}

func repo(t *testing.T) string {
	t.Helper()
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	gitIn(t, dir, "commit", "-qm", "init")
	return dir
}

// refused runs a resume that must change nothing.
func (e *env) refused(t *testing.T, agent engine.Executor, id string, d engine.Decisions, want ...string) {
	t.Helper()
	before, states := e.eventCount(t, id), e.states(id)
	run, _ := e.db.GetRun(context.Background(), id)
	_, err := e.resume(t, agent, id, d)
	if !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("err = %v, want a refused decision", err)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("refusal lacks %q:\n%v", w, err)
		}
	}
	if after := e.eventCount(t, id); after != before {
		t.Errorf("events = %d, want %d: a refusal wrote to the journal", after, before)
	}
	for task, s := range states {
		if got := e.states(id)[task]; got != s {
			t.Errorf("task %s = %s, was %s", task, got, s)
		}
	}
	if r, _ := e.db.GetRun(context.Background(), id); r.Status != run.Status {
		t.Errorf("run status = %s, was %s", r.Status, run.Status)
	}
}

// A task under the setting is never approved, whatever it waits for.
func TestApprovalRefusedUnderAssumptionApproval(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		reply := map[string]string{"agent": `{"verdict":"human"}`, "noverdict": "done", "review": passWith(),
			"assumed": passWith("Store timestamps in UTC")}[r.TaskID]
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}
	agent.review = reviewReply(`{"verdict":"human","reason":"unsure"}`)
	w := parseWF(t, `
  - {id: agent, `+underApproval+`}
  - {id: noverdict, `+underApproval+`}
  - {id: review, `+underApproval+`, `+reviewSpec+`}
  - {id: assumed, `+underApproval+`}
`)
	id, res, _ := runWFIn(t, e, agent, w, dir)
	if res.Status != runmodel.RunNeedsHuman || len(res.Waiting) != 4 {
		t.Fatalf("res = %+v", res)
	}
	for task, waits := range map[string]string{"agent": "a person, as its agent asked", "noverdict": "a person, as its agent gave no verdict",
		"review": "a person, as its review did not decide", "assumed": "a decision on its assumptions"} {
		e.refused(t, agent, id, engine.Decisions{Approve: []string{task}},
			"--approve "+task+": the task is under assumption approval and cannot be approved (it waits for "+waits+")", "--retry "+task, "--reject "+task)
		e.refused(t, agent, id, engine.Decisions{Approve: []string{task}, AcceptChanges: []string{task}, Reason: "formatter"},
			"cannot be approved")
	}
	// Only the wait for assumptions is offered the decisions file.
	_, err := e.resume(t, agent, id, engine.Decisions{Approve: []string{"assumed"}})
	if !strings.Contains(err.Error(), "--assumption-decisions FILE") {
		t.Errorf("err = %v", err)
	}
	if _, err := e.resume(t, agent, id, engine.Decisions{Approve: []string{"agent"}}); strings.Contains(err.Error(), "--assumption-decisions") {
		t.Errorf("err = %v", err)
	}
	// A decisions file is for a wait for assumptions only.
	e.refused(t, agent, id, files(file("agent", 1, "a1.1")), "task agent", "waits for a person, as its agent asked, not for a decision on assumptions")
}

// A wait stored before causes existed, of a task outside the setting, is
// approved as before.
func TestApprovalOfAWaitWithoutCause(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`}
`)
	agent := byTask(map[string]string{"a": `{"verdict":"human"}`})
	id, _ := runIn(t, e, e.verifyEngine(agent), w, dir)
	exec1(t, e, `UPDATE task_attempts SET wait_cause = NULL`)
	if a := e.lastAttempt(id, "a"); a.WaitCause != "" {
		t.Fatalf("cause = %q", a.WaitCause)
	}
	res, err := e.resume(t, agent, id, engine.Decisions{Approve: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

const waitingWF = `
  - {id: api, ` + underApproval + `, checks: [{name: tests, command: "test ! -e broken"}], outputs: {result: {schema: {type: object}}}}
  - {id: use, executor: shell, depends_on: [api], inputs: {plan: api.result}, command: 'cat "$GOGOL_INPUT_PLAN" > got.json'}
`

// waiting starts a run whose task api waits for a decision on two
// assumptions. Later attempts of api reply with replies[attempt].
func (e *env) waiting(t *testing.T, replies map[int]string) (id, dir string, agent *sessionAgent) {
	t.Helper()
	dir = repo(t)
	agent = &sessionAgent{reply: func(r executor.Request) executor.Result {
		reply, ok := replies[r.Attempt]
		if !ok {
			reply = `{"verdict":"pass","result":{"attempt":1},"assumptions":[{"decision":"Store timestamps in UTC","reason":"r","impact":"i"},{"decision":"Return 200 with an empty list","reason":"r","impact":"i"}]}`
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}}
	id, res := runIn(t, e, e.verifyEngine(agent), parseWF(t, waitingWF), dir)
	if res.Status != runmodel.RunNeedsHuman || e.rowStates(id, "api") != "a1.1:open a1.2:open" {
		t.Fatalf("res = %+v rows %s", res, e.rowStates(id, "api"))
	}
	return id, dir, agent
}

// Every refusal of the first validation changes nothing.
func TestAssumptionDecisionsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _, agent := e.waiting(t, nil)
	e.refused(t, agent, id, files(file("api", 2, "a1.1", "a1.2")), "the file decides attempt 2, but the task waits with attempt 1")
	e.refused(t, agent, id, files(file("api", 1, "a1.1", "a1.3")), "a1.3 is not an assumption of attempt 1 that waits for a decision (those are a1.1, a1.2)")
	e.refused(t, agent, id, files(file("api", 1, "a1.1")), "every assumption of attempt 1 needs a decision; none given for a1.2")
	e.refused(t, agent, id, files(file("nosuch", 1, "a1.1")), "--assumption-decisions nosuch: no such task")
	e.refused(t, agent, id, files(file("use", 1, "a1.1")), "--assumption-decisions use: task is pending, not needs_human")
	e.refused(t, agent, id, files(file("api", 1, "a1.1", "a1.2"), file("api", 1, "a1.1", "a1.2")), "task api given to --assumption-decisions twice")
	d := files(file("api", 1, "a1.1", "a1.2"))
	d.Retry = []string{"api"}
	e.refused(t, agent, id, d, "task api given more than one decision (--retry and --assumption-decisions)")
	// The decisions block would be over its bound.
	long := strings.Repeat("x", engine.MaxAnswerBytes)
	big := engine.DecisionsFile{Path: "api.yaml", Task: "api", Attempt: 1}
	for _, aid := range []string{"a1.1", "a1.2"} {
		big.Decisions = append(big.Decisions, runmodel.AssumptionDecision{ID: aid, Answer: long})
	}
	if _, err := e.resume(t, agent, id, files(big)); err != nil && errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("two answers at their bound fit the block: %v", err)
	}
}

func TestAssumptionDecisionsRefusedOverTheBlockBound(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	long := strings.Repeat("x", runmodel.MaxAssumptionField)
	var decisions []string
	for i := 0; i < runmodel.MaxAssumptions; i++ {
		decisions = append(decisions, long)
	}
	agent := byTask(map[string]string{"api": passWith(decisions...)})
	id, _ := runIn(t, e, e.verifyEngine(agent), parseWF(t, "\n  - {id: api, "+underApproval+"}\n"), dir)
	f := engine.DecisionsFile{Path: "api.yaml", Task: "api", Attempt: 1}
	for _, r := range e.assumptions(id, "api") {
		f.Decisions = append(f.Decisions, runmodel.AssumptionDecision{ID: r.ID, Accept: true})
	}
	e.refused(t, agent, id, files(f), "the task's operator decisions would take", "more than the 32768 a later attempt is given", "--retry api", "--reject api")
}

// A second file that is wrong leaves the first unapplied; a tree changed by
// something else refuses with both hashes and the path.
func TestAssumptionDecisionsRefusedWhole(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	w := parseWF(t, `
  - {id: one, `+underApproval+`}
  - {id: two, `+underApproval+`}
`)
	agent := byTask(map[string]string{"one": passWith("x"), "two": passWith("y")})
	id, _ := runIn(t, e, e.verifyEngine(agent), w, dir)
	e.refused(t, agent, id, files(file("one", 1, "a1.1"), file("two", 1, "a1.9")), "two.yaml (task two)", "a1.9 is not an assumption")
	if e.rowStates(id, "one") != "a1.1:open" {
		t.Fatalf("rows of one = %s", e.rowStates(id, "one"))
	}

	judged := e.lastAttempt(id, "one").TreeSHA256
	writeIn(t, dir, "a.go", "package a // edited by another task\n")
	e.refused(t, agent, id, files(file("one", 1, "a1.1"), file("two", 1, "a1.1")),
		"--assumption-decisions one.yaml (task one) refused: the tree changed since its evidence was given",
		"anchor: tree "+judged+" (attempt 1)", "now:    tree "+treeHash(t, e, dir), "changed paths (1): a.go", "--retry one")
	if e.rowStates(id, "one") != "a1.1:open" || e.rowStates(id, "two") != "a1.1:open" {
		t.Fatalf("rows = %s / %s", e.rowStates(id, "one"), e.rowStates(id, "two"))
	}
}

// All accepted: the task succeeds by the waiting attempt, nothing runs
// again, and its dependent starts with the outputs captured while it waited.
func TestAssumptionsAccepted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, dir, agent := e.waiting(t, nil)
	judged := e.lastAttempt(id, "api").TreeSHA256
	d := files(file("api", 1, "a1.1", "a1.2"))
	d.Reason = "both are what we want"
	res, err := e.resume(t, agent, id, d)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if len(agent.reqs) != 1 || len(e.attempts(id, "api")) != 1 {
		t.Fatalf("the task ran again: %d requests, %d attempts", len(agent.reqs), len(e.attempts(id, "api")))
	}
	if e.rowStates(id, "api") != "a1.1:accepted a1.2:accepted" {
		t.Fatalf("rows = %s", e.rowStates(id, "api"))
	}
	got, err := os.ReadFile(filepath.Join(dir, "got.json"))
	if err != nil || strings.TrimSpace(string(got)) != `{"attempt":1}` {
		t.Fatalf("the dependent received %q, %v", got, err)
	}
	p := e.payload(t, id, "api", "task.assumptions_decided")
	list, _ := p["decisions"].([]any)
	first, _ := list[0].(map[string]any)
	if p["attempt"] != float64(1) || p["tree_sha256"] != judged || p["operator_reason"] != "both are what we want" || len(list) != 2 ||
		first["id"] != "a1.1" || first["decision"] != "accept" || first["sha256"] != runmodel.AssumptionHash("Store timestamps in UTC", "r", "i") {
		t.Errorf("decided event = %v", p)
	}
	p = e.payload(t, id, "api", "task.assumptions_accepted")
	if p["from"] != "needs_human" || p["to"] != "succeeded" || p["attempt"] != float64(1) || p["tree_sha256"] != judged || p["accepted"] != float64(2) {
		t.Errorf("accepted event = %v", p)
	}
	// Decided once.
	if _, err := e.resume(t, agent, id, d); err == nil {
		t.Fatal("a finished run took decisions again")
	}
}

// One rejection: all decisions are recorded and exactly one attempt runs,
// on the tree as it is. Its outputs replace the waiting attempt's.
func TestAssumptionRejected(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, dir, agent := e.waiting(t, map[int]string{2: `{"verdict":"pass","result":{"attempt":2},"assumptions":[]}`})
	res, err := e.resume(t, agent, id, files(file("api", 1, "a1.1", "a1.2=Return 404 when nothing matches")))
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	atts := e.attempts(id, "api")
	if len(atts) != 2 || atts[1].Iteration != 1 || atts[1].RollbackFrom != 0 || e.rowStates(id, "api") != "a1.1:accepted a1.2:rejected" {
		t.Fatalf("attempts = %+v rows %s", atts, e.rowStates(id, "api"))
	}
	if r := e.assumptions(id, "api")[1]; r.Answer != "Return 404 when nothing matches" || r.DecidedAt == nil {
		t.Fatalf("row = %+v", r)
	}
	p := e.payload(t, id, "api", "task.pending")
	if p["reason"] != "assumption_rejected" || p["max_attempts"] != float64(2) || p["from"] != "needs_human" {
		t.Errorf("pending event = %v", p)
	}
	if len(e.events(id, "api", "task.assumptions_accepted")) != 0 {
		t.Error("a rejection recorded an acceptance")
	}
	got, _ := os.ReadFile(filepath.Join(dir, "got.json"))
	if strings.TrimSpace(string(got)) != `{"attempt":2}` {
		t.Fatalf("the dependent received %q, want the outputs of attempt 2", got)
	}
}

// The granted attempt is the only one: failing its check ends the task.
func TestAssumptionRejectedThenTheCheckFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, dir, agent := e.waiting(t, map[int]string{2: `{"verdict":"pass","result":{},"assumptions":[]}`})
	agent.mu.Lock()
	inner := agent.reply
	agent.reply = func(r executor.Request) executor.Result {
		if r.Attempt == 2 {
			writeIn(t, dir, "broken", "x")
		}
		return inner(r)
	}
	agent.mu.Unlock()
	res, err := e.resume(t, agent, id, files(file("api", 1, "a1.1=No", "a1.2=No")))
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if atts := e.attempts(id, "api"); len(atts) != 2 || atts[1].ErrorClass != executor.ClassUnmet {
		t.Fatalf("attempts = %+v", atts)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"api": runmodel.Failed, "use": runmodel.Blocked})
	if _, ok, _ := e.db.LatestOutputs(context.Background(), id, "api"); ok {
		t.Error("the outputs of the rejected attempt are still offered")
	}
}

// The granted attempt reporting again waits again, under new identifiers.
func TestAssumptionRejectedThenReportedAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _, agent := e.waiting(t, map[int]string{
		2: `{"verdict":"pass","result":{},"assumptions":[{"decision":"Store timestamps in UTC","reason":"r","impact":"i"}]}`})
	res, err := e.resume(t, agent, id, files(file("api", 1, "a1.1", "a1.2=Return 404")))
	if err != nil || res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if e.rowStates(id, "api") != "a1.1:accepted a1.2:rejected a2.1:open" {
		t.Fatalf("rows = %s", e.rowStates(id, "api"))
	}
	// The old file no longer applies.
	e.refused(t, agent, id, files(file("api", 1, "a1.1", "a1.2")), "the file decides attempt 1, but the task waits with attempt 2")
	if res, err := e.resume(t, agent, id, files(file("api", 2, "a2.1"))); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

// A retry or a rejection of the task ends the wait without decisions.
func TestAssumptionsWaitRetriedOrRejected(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _, agent := e.waiting(t, map[int]string{2: `{"verdict":"pass","result":{},"assumptions":[{"decision":"d","reason":"r","impact":"i"}]}`})
	res, err := e.resume(t, agent, id, engine.Decisions{Retry: []string{"api"}})
	if err != nil || res.Status != runmodel.RunNeedsHuman || e.rowStates(id, "api") != "a1.1:undecided a1.2:undecided a2.1:open" {
		t.Fatalf("res = %+v, %v rows %s", res, err, e.rowStates(id, "api"))
	}
	res, err = e.resume(t, agent, id, engine.Decisions{Reject: []string{"api"}, Reason: "not this way"})
	if err != nil || res.Status != runmodel.RunFailed || e.rowStates(id, "api") != "a1.1:undecided a1.2:undecided a2.1:undecided" {
		t.Fatalf("res = %+v, %v rows %s", res, err, e.rowStates(id, "api"))
	}
	if a := e.lastAttempt(id, "api"); a.ErrorClass != executor.ClassUnmet {
		t.Errorf("rejected attempt = %+v", a)
	}
}

// The run budget refuses the attempt a rejection grants.
func TestAssumptionRejectedBudgetRefuses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution: {max_agent_runs: 1}\ntasks:\n  - {id: api, " + underApproval + "}\n"))
	if err != nil {
		t.Fatal(err)
	}
	agent := byTask(map[string]string{"api": passWith("x")})
	id, _ := runIn(t, e, e.verifyEngine(agent), w, dir)
	res, err := e.resume(t, agent, id, files(file("api", 1, "a1.1=No")))
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if len(agent.reqs) != 1 || len(e.attempts(id, "api")) != 1 || e.rowStates(id, "api") != "a1.1:rejected" {
		t.Fatalf("requests %d, attempts %d, rows %s", len(agent.reqs), len(e.attempts(id, "api")), e.rowStates(id, "api"))
	}
	if p := e.payload(t, id, "api", "task.failed"); p["error_class"] != "budget" {
		t.Errorf("event = %v", p)
	}
}

// In a run that makes run commits the acceptance commits the anchored
// tree, with the decision named; a commit made by a resume that died
// before storing it is recorded, not made twice.
func TestAssumptionsAcceptedCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{review: reviewReply(passWith("The limit is inclusive"))}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		writeIn(t, r.WorkDir, "impl.go", "package a // impl\n")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith()}}
	}
	res := e.runWT(t, agent, w, "\n  - {id: impl, "+underApproval+", "+reviewSpec+"}\n")
	if res.Status != runmodel.RunNeedsHuman || w.head(t) != w.wt.BaseCommit {
		t.Fatalf("res = %+v; the wait committed: %v", res, w.head(t) != w.wt.BaseCommit)
	}
	judged := e.lastAttempt(w.id, "impl").TreeSHA256
	d := files(file("impl", 1, "r1.1"))

	e.store.set(func(tr runmodel.Transition) bool { return tr.Event == "task.assumptions_accepted" })
	if _, err := e.resume(t, agent, w.id, d); err == nil {
		t.Fatal("expected the batch to fail")
	}
	e.store.set(nil)
	made := w.head(t)
	if made == w.wt.BaseCommit || e.rowStates(w.id, "impl") != "r1.1:open" || len(e.events(w.id, "impl", "task.assumptions_decided")) != 0 {
		t.Fatalf("after the crash: head moved %v, rows %s", made != w.wt.BaseCommit, e.rowStates(w.id, "impl"))
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"impl": runmodel.NeedsHuman})

	res, err := e.resume(t, agent, w.id, d)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	a := e.lastAttempt(w.id, "impl")
	if a.CommitSHA != made || !a.CommitNew || w.head(t) != made || a.TreeSHA256 != judged {
		t.Fatalf("attempt %+v, head %s, want the commit %s reused", a, w.head(t), made)
	}
	if n := gitOut(t, w.wt.Root, "rev-list", "--count", w.wt.BaseCommit+"..refs/heads/"+w.wt.Branch); n != "1" {
		t.Errorf("%s commits on the branch, want 1", n)
	}
	tr, err := worktree.HeadTrailers(context.Background(), w.wt.Root, made)
	if err != nil || tr[worktree.TrailerDecision] != "accept-assumptions" || tr[worktree.TrailerTree] != judged {
		t.Errorf("trailers = %v, %v", tr, err)
	}
	// The commit holds the tree the evidence was given on.
	gitIn(t, w.wt.Root, "checkout", "-q", "--detach", made)
	if got := treeHash(t, e, w.wt.Root); got != judged {
		t.Errorf("the commit's tree is %s, want the anchor %s", got, judged)
	}
	p := e.payload(t, w.id, "impl", "task.assumptions_accepted")
	if p["commit"] != made || p["commit_new"] != true {
		t.Errorf("event = %v", p)
	}
	if p := e.payload(t, w.id, "impl", "task.needs_human"); p["commit"] != nil {
		t.Errorf("the wait's event has a commit: %v", p)
	}
}

// Files for two tasks are decided together or not at all, and a decision
// flag given with them is applied after the batch, in its own transaction.
func TestAssumptionDecisionsBatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	w := parseWF(t, `
  - {id: one, `+underApproval+`}
  - {id: two, `+underApproval+`}
  - {id: three, `+agentTask+`}
`)
	agent := &sessionAgent{}
	agent.reply = func(r executor.Request) executor.Result {
		reply := map[string]string{"one": passWith("x"), "two": passWith("y"), "three": `{"verdict":"human"}`}[r.TaskID]
		if r.Attempt > 1 {
			reply = passWith()
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}
	id, _ := runIn(t, e, e.verifyEngine(agent), w, dir)
	d := files(file("one", 1, "a1.1"), file("two", 1, "a1.1=No"))
	d.Retry = []string{"three"}

	// Killed inside the batch, at the transition of either task: neither.
	for _, at := range []string{"one", "two"} {
		taskEvents := func() int {
			n := 0
			evs, _ := e.db.Events(context.Background(), id)
			for _, ev := range evs {
				if ev.TaskID != "" {
					n++
				}
			}
			return n
		}
		before := taskEvents()
		e.store.set(func(tr runmodel.Transition) bool { return tr.TaskID == at && tr.From == runmodel.NeedsHuman })
		if _, err := e.resume(t, agent, id, d); err == nil {
			t.Fatalf("killed at %s: expected an error", at)
		}
		e.store.set(nil)
		if e.rowStates(id, "one") != "a1.1:open" || e.rowStates(id, "two") != "a1.1:open" || taskEvents() != before {
			t.Fatalf("killed at %s: rows %s / %s, %d new task events", at, e.rowStates(id, "one"), e.rowStates(id, "two"), taskEvents()-before)
		}
		e.wantStates(id, map[string]runmodel.TaskState{"one": runmodel.NeedsHuman, "two": runmodel.NeedsHuman, "three": runmodel.NeedsHuman})
	}

	// Killed between the batch and the retry given with it: the batch is
	// applied, and the retry is completed by giving it again.
	e.store.set(func(tr runmodel.Transition) bool { return tr.TaskID == "three" && tr.From == runmodel.NeedsHuman })
	if _, err := e.resume(t, agent, id, d); err == nil {
		t.Fatal("expected an error")
	}
	e.store.set(nil)
	if e.rowStates(id, "one") != "a1.1:accepted" || e.rowStates(id, "two") != "a1.1:rejected" {
		t.Fatalf("rows %s / %s", e.rowStates(id, "one"), e.rowStates(id, "two"))
	}
	e.wantStates(id, map[string]runmodel.TaskState{"one": runmodel.Succeeded, "two": runmodel.Pending, "three": runmodel.NeedsHuman})
	// The files are refused now, and nothing of them is applied twice.
	if _, err := e.resume(t, agent, id, d); !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("the same files again: %v", err)
	}
	res, err := e.resume(t, agent, id, engine.Decisions{Retry: []string{"three"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if n := len(e.events(id, "one", "task.assumptions_decided")) + len(e.events(id, "two", "task.assumptions_decided")); n != 2 {
		t.Errorf("%d decided events, want 2", n)
	}
}

// crashBesideAWait leaves a run whose task api waits for its assumptions
// while the process of an independent task, slow, outlives the orchestrator.
func crashBesideAWait(t *testing.T, e *env) (id, dir string, agent *sessionAgent, pgid int) {
	t.Helper()
	dir = repo(t)
	cmd := exec.Command("/bin/sh", "-c", "exec sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid = cmd.Process.Pid
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); <-reaped })
	start := proc.StartTime(pgid)
	if start == "" {
		t.Skip("ps not available")
	}
	id = engine.NewRunID(time.Now())
	agent = &sessionAgent{}
	agent.reply = func(r executor.Request) executor.Result {
		if r.TaskID != "slow" {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith("Store timestamps in UTC")}}
		}
		_ = r.Started(executor.Process{PGID: pgid, StartTime: start})
		// The orchestrator dies once api waits.
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if e.states(id)["api"] == runmodel.NeedsHuman {
				break
			}
		}
		e.store.set(func(tr runmodel.Transition) bool { return tr.TaskID == "slow" })
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	}
	w := parseWF(t, `
  - {id: api, `+underApproval+`}
  - {id: slow, `+agentTask+`}
`)
	if _, err := e.verifyEngine(agent).Run(context.Background(), id, w, dir); err == nil {
		t.Fatal("expected an orchestration error")
	}
	e.store.set(nil)
	e.wantStates(id, map[string]runmodel.TaskState{"api": runmodel.NeedsHuman, "slow": runmodel.Running})
	if e.rowStates(id, "api") != "a1.1:open" {
		t.Fatalf("rows = %s", e.rowStates(id, "api"))
	}
	return id, dir, agent, pgid
}

// The identifiers of a wait survive the orchestrator; a process left by it
// refuses the decisions until it is stopped.
func TestAssumptionDecisionsWithAnOrphan(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _, agent, pgid := crashBesideAWait(t, e)
	d := files(file("api", 1, "a1.1"))

	// Without --kill-orphans: refused, naming the task and the flag.
	before := e.eventCount(t, id)
	_, err := e.resume(t, agent, id, d)
	var oe *engine.OrphanError
	if !errors.As(err, &oe) || oe.Orphans[0].TaskID != "slow" || !strings.Contains(err.Error(), "--kill-orphans") {
		t.Fatalf("err = %v", err)
	}
	if e.rowStates(id, "api") != "a1.1:open" || e.eventCount(t, id) != before || !proc.GroupAlive(pgid) {
		t.Fatalf("rows %s, %d new events", e.rowStates(id, "api"), e.eventCount(t, id)-before)
	}

	// Left running for --fail: still refused, after reconciliation.
	d.Fail = []string{"slow"}
	_, err = e.resume(t, agent, id, d)
	if !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "processes of slow may still be running") || !strings.Contains(err.Error(), "--kill-orphans") {
		t.Fatalf("err = %v", err)
	}
	if e.rowStates(id, "api") != "a1.1:open" || len(e.events(id, "api", "task.assumptions_decided")) != 0 {
		t.Fatalf("rows %s", e.rowStates(id, "api"))
	}
	e.wantStates(id, map[string]runmodel.TaskState{"api": runmodel.NeedsHuman, "slow": runmodel.Interrupted})
	if r, _ := e.db.GetRun(context.Background(), id); r.Status != runmodel.RunInterrupted {
		t.Errorf("run status = %s", r.Status)
	}

	// Stopped without having changed the tree: applied.
	d.KillOrphans = true
	res, err := e.resume(t, agent, id, d)
	if err != nil || proc.GroupAlive(pgid) {
		t.Fatalf("res = %+v, %v, alive %v", res, err, proc.GroupAlive(pgid))
	}
	e.wantStates(id, map[string]runmodel.TaskState{"api": runmodel.Succeeded, "slow": runmodel.Failed})
	if e.rowStates(id, "api") != "a1.1:accepted" {
		t.Fatalf("rows %s", e.rowStates(id, "api"))
	}
}

// The process changes the tree after the resume compared it and before it
// is stopped: the comparison after recovery refuses the decisions. Nothing
// is decided or committed; what recovery did stays.
func TestAssumptionDecisionsRefusedAfterRecovery(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, dir, agent, pgid := crashBesideAWait(t, e)
	judged := e.lastAttempt(id, "api").TreeSHA256
	late := func() { writeIn(t, dir, "late.go", "package a // written by the orphan\n") }
	e.store.onOpenAttempts.Store(&late)
	d := files(file("api", 1, "a1.1"))
	d.KillOrphans = true
	_, err := e.resume(t, agent, id, d)
	if !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"refused: the tree changed since its evidence was given", "anchor: tree " + judged, "changed paths (1): late.go", "--retry api"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q:\n%v", want, err)
		}
	}
	if proc.GroupAlive(pgid) {
		t.Error("the orphan was not stopped")
	}
	if e.rowStates(id, "api") != "a1.1:open" || len(e.events(id, "api", "task.assumptions_decided")) != 0 || e.lastAttempt(id, "api").CommitSHA != "" {
		t.Fatalf("rows %s", e.rowStates(id, "api"))
	}
	// Recovery's own work is kept.
	e.wantStates(id, map[string]runmodel.TaskState{"api": runmodel.NeedsHuman, "slow": runmodel.Interrupted})
	if evs := e.events(id, "slow", "task.interrupted"); len(evs) != 1 || !strings.Contains(evs[0], "orphan_killed_pgid") {
		t.Errorf("events = %v", evs)
	}
	if r, _ := e.db.GetRun(context.Background(), id); r.Status != runmodel.RunInterrupted {
		t.Errorf("run status = %s", r.Status)
	}
}

// An approval given with decisions on assumptions commits only after the
// comparison the decisions rest on: a refusal there leaves no commit of
// the resume behind.
func TestApprovalCommitWaitsForTheDecisions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := &sessionAgent{}
	agent.reply = func(r executor.Request) executor.Result {
		if r.TaskID == "gate" {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"human","reason":"ask a person"}`}}
		}
		writeIn(t, r.WorkDir, "impl.go", "package a // impl\n")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith("Store timestamps in UTC")}}
	}
	res := e.runWT(t, agent, w, "\n  - {id: impl, "+underApproval+", writes: ['*.go']}\n  - {id: gate, "+agentTask+", writes: ['*.go']}\n")
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"impl": runmodel.NeedsHuman, "gate": runmodel.NeedsHuman})
	late := func() { writeIn(t, w.wt.Root, "late.go", "package a // written during the resume\n") }
	e.store.onOpenAttempts.Store(&late)
	d := files(file("impl", 1, "a1.1"))
	d.Approve = []string{"gate"}
	if _, err := e.resume(t, agent, w.id, d); !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "late.go") {
		t.Fatalf("err = %v", err)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Error("the refused resume left a commit")
	}
	if len(e.events(w.id, "gate", "task.approved")) != 0 || e.rowStates(w.id, "impl") != "a1.1:open" {
		t.Errorf("the refused resume stored a decision: rows %s", e.rowStates(w.id, "impl"))
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"impl": runmodel.NeedsHuman, "gate": runmodel.NeedsHuman})

	e.store.onOpenAttempts.Store(nil)
	if err := os.Remove(filepath.Join(w.wt.Root, "late.go")); err != nil {
		t.Fatal(err)
	}
	res, err := e.resume(t, agent, w.id, d)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if e.lastAttempt(w.id, "gate").CommitSHA == "" || e.lastAttempt(w.id, "impl").CommitSHA == "" {
		t.Errorf("a decided task has no commit: gate %+v, impl %+v", e.lastAttempt(w.id, "gate"), e.lastAttempt(w.id, "impl"))
	}
}
