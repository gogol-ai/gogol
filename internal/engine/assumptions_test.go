//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// Assumption approval: reading the report, the wait and its
// cause, the reviewer.

const underApproval = agentTask + ", assumption_approval: task"

// passWith is a pass verdict line reporting the given decisions.
func passWith(decisions ...string) string { return verdictWith("pass", decisions...) }

func verdictWith(verdict string, decisions ...string) string {
	list := []map[string]string{}
	for _, d := range decisions {
		list = append(list, map[string]string{"decision": d, "reason": "the specification is silent", "impact": "API"})
	}
	b, _ := json.Marshal(map[string]any{"verdict": verdict, "assumptions": list})
	return string(b)
}

func hashOf(decision string) string {
	return runmodel.AssumptionHash(decision, "the specification is silent", "API")
}

// byTask is a fake agent that replies per task; a task without a reply
// passes with an empty report.
func byTask(replies map[string]string) *sessionAgent {
	return &sessionAgent{reply: func(r executor.Request) executor.Result {
		reply, ok := replies[r.TaskID]
		if !ok {
			reply = passWith()
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}}
}

func (e *env) assumptions(runID, task string) []runmodel.Assumption {
	e.t.Helper()
	rows, err := e.db.Assumptions(context.Background(), runID, task)
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

func (e *env) checksOf(a runmodel.AttemptRecord) []runmodel.CheckRecord {
	e.t.Helper()
	cs, err := e.db.Checks(context.Background(), a.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return cs
}

// A pass without a valid list is schema_unmet with a typed record of its
// own, before any check; a task outside the setting ignores the key.
func TestAssumptionsListRequiredAfterPass(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	check := `checks: [{name: tests, command: "true"}]`
	w := parseWF(t, `
  - {id: missing, `+underApproval+`, `+check+`, outputs: {result: {schema: {type: object}}}}
  - {id: notlist, `+underApproval+`, `+check+`}
  - {id: entry, `+underApproval+`, `+check+`}
  - {id: outside, `+agentTask+`, `+check+`}
`)
	agent := byTask(map[string]string{
		"missing": `{"verdict":"pass","result":{}}`,
		"notlist": `{"verdict":"pass","assumptions":"none"}`,
		"entry":   `{"verdict":"pass","assumptions":[{"decision":"d","reason":"r","impact":"i"},{"decision":"","reason":"r","impact":"i"}]}`,
		"outside": `{"verdict":"pass","assumptions":"none"}`,
	})
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"missing": runmodel.Failed, "notlist": runmodel.Failed, "entry": runmodel.Failed, "outside": runmodel.Succeeded})
	for task, want := range map[string]struct{ kind, text string }{
		"missing": {runmodel.AssumptionsMissing, "assumptions: the verdict line reports no assumptions list"},
		"notlist": {runmodel.AssumptionsNotList, "assumptions: assumptions on the verdict line is not a list"},
		"entry":   {runmodel.AssumptionsEntry, `assumptions: "decision" of entry 2 of the assumptions list is empty`},
	} {
		a := e.attempts(id, task)[0]
		if a.ErrorClass != executor.ClassSchemaUnmet || a.AssumptionsCheck == nil || a.AssumptionsCheck.Kind != want.kind ||
			!strings.HasPrefix(a.Error, want.text) || a.ResultCheck != nil || a.AssumptionsReported != nil || a.WaitCause != "" {
			t.Errorf("%s: attempt = %+v (check %+v)", task, a, a.AssumptionsCheck)
		}
		if cs := e.checksOf(a); len(cs) != 0 {
			t.Errorf("%s: checks ran: %+v", task, cs)
		}
		if rows := e.assumptions(id, task); len(rows) != 0 {
			t.Errorf("%s: rows = %+v", task, rows)
		}
		if evs := e.events(id, task, "task.failed"); len(evs) != 1 || !strings.Contains(evs[0], `"assumptions_check":"`+want.kind+`"`) ||
			strings.Contains(evs[0], `"assumptions":`) {
			t.Errorf("%s: events = %v", task, evs)
		}
	}
	a := e.attempts(id, "outside")[0]
	if a.ErrorClass != "" || a.AssumptionsReported != nil || len(e.checksOf(a)) != 1 || len(e.assumptions(id, "outside")) != 0 {
		t.Errorf("outside the setting: %+v", a)
	}
	if evs := e.events(id, "outside", "task.succeeded"); len(evs) != 1 || strings.Contains(evs[0], "assumptions") {
		t.Errorf("outside the setting: %v", evs)
	}

	// The record is read back unchanged by another process.
	db, err := sqlite.Open(context.Background(), filepath.Join(e.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	atts, err := db.Attempts(context.Background(), id, "entry")
	want := runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 2, Field: "decision", Problem: "empty"}
	if err != nil || atts[0].AssumptionsCheck == nil || *atts[0].AssumptionsCheck != want {
		t.Fatalf("read back: %+v, %v", atts[0].AssumptionsCheck, err)
	}
}

// No reviewer runs after a finding.
func TestAssumptionsFindingSkipsTheReview(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	gitIn(t, dir, "commit", "-qm", "init")
	agent := &reviewAgent{}
	w := parseWF(t, `
  - {id: a, `+underApproval+`, `+reviewSpec+`}
`)
	id, res, _ := runWFIn(t, e, agent, w, dir)
	if a := e.lastAttempt(id, "a"); res.Status != runmodel.RunFailed || a.ErrorClass != executor.ClassSchemaUnmet || a.Review != nil || agent.reviewCount() != 0 {
		t.Fatalf("res %+v attempt %+v reviews %d", res, a, agent.reviewCount())
	}
}

// A loop treats the finding as it treats schema_unmet: the next iteration
// starts, and the feedback of the continued session states what was wrong.
func TestAssumptionsFindingInALoop(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+followTask+`, assumption_approval: task, max_iterations: 3, checks: [{name: tests, command: "true"}]}
`)
	var note string
	agent := &sessionAgent{}
	agent.reply = func(r executor.Request) executor.Result {
		if r.Iteration == 1 {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
		}
		b, _ := os.ReadFile(filepath.Join(r.NotesDir, "failure", "attempt-1.txt"))
		note = string(b)
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith()}}
	}
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || atts[0].ErrorClass != executor.ClassSchemaUnmet || atts[1].Iteration != 2 || agent.reqs[1].Agent.ContinueSession != "s1" {
		t.Fatalf("attempts = %+v", atts)
	}
	const finding = "assumptions: the verdict line reports no assumptions list (\"assumptions\": [] when there are none)\n"
	const noChecks = "checks: not run (the verdict line had no valid assumptions list)\n"
	for what, text := range map[string]string{"feedback": agent.reqs[1].Agent.Feedback, "failure note": note} {
		if !strings.Contains(text, finding) || !strings.Contains(text, noChecks) || strings.Contains(text, "result") || strings.Contains(text, "error:") {
			t.Errorf("%s:\n%s", what, text)
		}
	}
}

// A fresh session reads the finding in the earlier-attempts block.
func TestAssumptionsFindingInTheHistoryBlock(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+underApproval+`, max_iterations: 2, checks: [{name: tests, command: "true"}]}
`)
	agent := &sessionAgent{}
	agent.reply = func(r executor.Request) executor.Result {
		if r.Iteration == 1 {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass","assumptions":{}}`}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith()}}
	}
	if _, res, _ := e.runVerify(t, agent, w); res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	h := agent.reqs[1].Agent.History
	if agent.reqs[1].Agent.ContinueSession != "" || !strings.Contains(h, "assumptions: assumptions on the verdict line is not a list\n") ||
		!strings.Contains(h, "checks: not run (the verdict line had no valid assumptions list)\n") {
		t.Fatalf("history block:\n%s", h)
	}
}

// With a fail or a human verdict a valid list is a record and an invalid
// one is dropped; neither changes how the attempt ends.
func TestAssumptionsWithAnotherVerdictAreARecord(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: fail, `+underApproval+`}
  - {id: human, `+underApproval+`}
  - {id: humanbad, `+underApproval+`}
`)
	agent := byTask(map[string]string{
		"fail":     verdictWith("fail", "Store timestamps in UTC"),
		"human":    verdictWith("human", "one", "two"),
		"humanbad": `{"verdict":"human","assumptions":"none"}`,
	})
	id, _, _ := e.runVerify(t, agent, w)
	e.wantStates(id, map[string]runmodel.TaskState{"fail": runmodel.Failed, "human": runmodel.NeedsHuman, "humanbad": runmodel.NeedsHuman})
	a := e.attempts(id, "fail")[0]
	rows := e.assumptions(id, "fail")
	if a.ErrorClass != executor.ClassUnmet || a.Error != "verdict fail" || len(rows) != 1 || rows[0].ID != "a1.1" || rows[0].State != runmodel.AssumptionRecord {
		t.Errorf("fail: %+v rows %+v", a, rows)
	}
	if evs := e.events(id, "fail", "task.failed"); len(evs) != 1 || !strings.Contains(evs[0], `"assumptions":[{"id":"a1.1","sha256":"`+hashOf("Store timestamps in UTC")+`"}]`) {
		t.Errorf("fail: %v", evs)
	}
	a = e.attempts(id, "human")[0]
	rows = e.assumptions(id, "human")
	if a.WaitCause != runmodel.WaitAgent || len(rows) != 2 || rows[1].State != runmodel.AssumptionRecord || *a.AssumptionsReported != 2 {
		t.Errorf("human: %+v rows %+v", a, rows)
	}
	a = e.attempts(id, "humanbad")[0]
	if a.WaitCause != runmodel.WaitAgent || a.AssumptionsReported != nil || a.AssumptionsCheck != nil || a.ErrorClass != "" || len(e.assumptions(id, "humanbad")) != 0 {
		t.Errorf("human with an invalid list: %+v", a)
	}
	if evs := e.events(id, "humanbad", "task.needs_human"); len(evs) != 1 || strings.Contains(evs[0], "assumptions") || !strings.Contains(evs[0], `"cause":"agent"`) {
		t.Errorf("human with an invalid list: %v", evs)
	}
}

// Every wait records its cause, also for a task outside the setting.
func TestWaitCauses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	gitIn(t, dir, "commit", "-qm", "init")
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		reply := map[string]string{"agent": `{"verdict":"human"}`, "noverdict": "done", "invalid": `{"verdict":"maybe"}`,
			"review": `{"verdict":"pass"}`}[r.TaskID]
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}
	agent.review = reviewReply(`{"verdict":"human","reason":"unsure"}`)
	w := parseWF(t, `
  - {id: agent, `+agentTask+`}
  - {id: noverdict, `+agentTask+`}
  - {id: invalid, `+agentTask+`}
  - {id: review, `+agentTask+`, `+reviewSpec+`}
`)
	id, res, _ := runWFIn(t, e, agent, w, dir)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	for task, cause := range map[string]string{"agent": runmodel.WaitAgent, "noverdict": runmodel.WaitNoVerdict,
		"invalid": runmodel.WaitNoVerdict, "review": runmodel.WaitReview} {
		a := e.lastAttempt(id, task)
		evs := e.events(id, task, "task.needs_human")
		if a.WaitCause != cause || len(evs) != 1 || !strings.Contains(evs[0], `"cause":"`+cause+`"`) {
			t.Errorf("%s: cause %q, events %v", task, a.WaitCause, evs)
		}
	}
}

// The wait is the last step: the check ran and passed, the anchor is
// recorded, no run commit is made, dependents wait and unrelated tasks run.
// A failed check ends the attempt as without the setting, with the
// assumption as a record; empty reports succeed at once.
func TestAssumptionsWait(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	gitIn(t, dir, "commit", "-qm", "init")
	w := parseWF(t, `
  - {id: api, `+underApproval+`, checks: [{name: tests, command: "true"}]}
  - {id: after, executor: shell, command: "touch after-ran", depends_on: [api]}
  - {id: other, executor: shell, command: "true"}
  - {id: red, `+underApproval+`, checks: [{name: tests, command: "false"}]}
  - {id: clean, `+underApproval+`, checks: [{name: tests, command: "true"}]}
`)
	agent := byTask(map[string]string{
		"api": passWith("Store timestamps in UTC", "Return 200 with an empty list"),
		"red": passWith("Retries are safe"),
	})
	id, res := runIn(t, e, e.verifyEngine(agent), w, dir)
	if res.Status != runmodel.RunNeedsHuman || len(res.Waiting) != 1 || res.Waiting[0] != "api" {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"api": runmodel.NeedsHuman, "after": runmodel.Pending, "other": runmodel.Succeeded,
		"red": runmodel.Failed, "clean": runmodel.Succeeded})
	if _, err := os.Stat(filepath.Join(dir, "after-ran")); err == nil {
		t.Error("the dependent ran while its dependency waits")
	}

	a := e.lastAttempt(id, "api")
	cs := e.checksOf(a)
	if a.WaitCause != runmodel.WaitAssumptions || a.Verdict != runmodel.VerdictPass || a.ErrorClass != "" || a.Error != "" ||
		len(cs) != 1 || !cs[0].Passed() || a.TreeSHA256 == "" || a.CommitSHA != "" || *a.AssumptionsReported != 2 {
		t.Fatalf("waiting attempt = %+v checks %+v", a, cs)
	}
	rows := e.assumptions(id, "api")
	if len(rows) != 2 || rows[0].ID != "a1.1" || rows[1].ID != "a1.2" || rows[0].State != runmodel.AssumptionOpen || rows[1].State != runmodel.AssumptionOpen ||
		rows[0].Decision != "Store timestamps in UTC" || rows[0].SHA256 != hashOf("Store timestamps in UTC") {
		t.Fatalf("rows = %+v", rows)
	}
	evs := e.events(id, "api", "task.needs_human")
	for _, part := range []string{`"cause":"assumptions"`, `"tree_sha256":"` + a.TreeSHA256 + `"`, `"verdict":"pass"`, `"checks":[{"exit_code":0,"name":"tests","outcome":"succeeded"}]`,
		`"assumptions":[{"id":"a1.1","sha256":"` + hashOf("Store timestamps in UTC") + `"},{"id":"a1.2","sha256":"` + hashOf("Return 200 with an empty list") + `"}]`} {
		if len(evs) != 1 || !strings.Contains(evs[0], part) {
			t.Errorf("wait event lacks %s: %v", part, evs)
		}
	}

	a = e.lastAttempt(id, "red")
	rows = e.assumptions(id, "red")
	if a.ErrorClass != executor.ClassUnmet || a.WaitCause != "" || len(rows) != 1 || rows[0].State != runmodel.AssumptionRecord {
		t.Errorf("failed check: %+v rows %+v", a, rows)
	}
	if evs := e.events(id, "red", "task.failed"); len(evs) != 1 || !strings.Contains(evs[0], `"assumptions":[{"id":"a1.1","sha256":"`+hashOf("Retries are safe")+`"}]`) {
		t.Errorf("failed check: %v", evs)
	}

	a = e.lastAttempt(id, "clean")
	if a.WaitCause != "" || *a.AssumptionsReported != 0 || len(e.assumptions(id, "clean")) != 0 {
		t.Errorf("empty report: %+v", a)
	}
	if evs := e.events(id, "clean", "task.succeeded"); len(evs) != 1 || !strings.Contains(evs[0], `"assumptions":[]`) || strings.Contains(evs[0], "review_assumptions") {
		t.Errorf("empty report: %v", evs)
	}
}

// The evidence a verifier reads from a success is in the wait's event too.
func TestAssumptionsWaitEventCarriesTheEvidence(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	gitIn(t, dir, "commit", "-qm", "init")
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		writeIn(t, dir, r.TaskID+".txt", "work\n")
		reply := passWith()
		if r.TaskID == "waits" {
			reply = passWith("Store timestamps in UTC")
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}
	agent.review = reviewReply(passWith())
	task := underApproval + ", " + reviewSpec + `, checks: [{name: tests, command: "true"}]`
	w := parseWF(t, `
  - {id: succeeds, `+task+`}
  - {id: waits, `+task+`, depends_on: [succeeds]}
`)
	id, res, _ := runWFIn(t, e, agent, w, dir)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	keys := func(task, typ string) map[string]bool {
		evs := e.events(id, task, typ)
		if len(evs) != 1 {
			t.Fatalf("%s %s: %v", task, typ, evs)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(evs[0]), &m); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for k := range m {
			out[k] = true
		}
		return out
	}
	success, wait := keys("succeeds", "task.succeeded"), keys("waits", "task.needs_human")
	for k := range success {
		if !wait[k] && k != "commit" && k != "commit_new" {
			t.Errorf("the wait's event lacks %q", k)
		}
	}
	for _, k := range []string{"verdict", "checks", "tree_sha256", "review_verdict", "assumptions", "review_assumptions", "cause"} {
		if !wait[k] {
			t.Errorf("the wait's event lacks %q: %v", k, wait)
		}
	}
	// The review's tree is the anchor, as for a success.
	a := e.lastAttempt(id, "waits")
	if a.Review == nil || a.Review.TreeSHA256 != a.TreeSHA256 {
		t.Errorf("anchor %q, reviewed tree %+v", a.TreeSHA256, a.Review)
	}
}

// Outputs are captured in the waiting attempt and not delivered while it
// waits.
func TestAssumptionsWaitHoldsOutputs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	gitIn(t, dir, "commit", "-qm", "init")
	w := parseWF(t, `
  - {id: plan, `+underApproval+`, outputs: {result: {schema: {type: object}}}}
  - {id: use, executor: shell, depends_on: [plan], inputs: {plan: plan.result}, command: 'cat "$GOGOL_INPUT_PLAN" > got.json'}
`)
	agent := byTask(map[string]string{
		"plan": `{"verdict":"pass","result":{"steps":2},"assumptions":[{"decision":"d","reason":"r","impact":"i"}]}`})
	id, res := runIn(t, e, e.verifyEngine(agent), w, dir)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	a := e.lastAttempt(id, "plan")
	if r := e.outputs(a.ID)["result"]; r.JSON != `{"steps":2}` {
		t.Fatalf("captured in the waiting attempt: %+v", e.outputs(a.ID))
	}
	if _, ok, err := e.db.LatestOutputs(context.Background(), id, "plan"); err != nil || ok {
		t.Fatalf("outputs of a waiting attempt are offered: %v %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "got.json")); err == nil {
		t.Fatal("the dependent received the output while its producer waits")
	}
	e.wantStates(id, map[string]runmodel.TaskState{"use": runmodel.Pending})
}

// The reviewer reports by the worker's contract.
func TestReviewerAssumptions(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		review string
		state  runmodel.TaskState
		cause  string
		check  func(t *testing.T, a runmodel.AttemptRecord, rows []runmodel.Assumption, event string)
	}{
		"finds one": {passWith("Retries are not idempotent"), runmodel.NeedsHuman, runmodel.WaitAssumptions,
			func(t *testing.T, a runmodel.AttemptRecord, rows []runmodel.Assumption, event string) {
				if len(rows) != 1 || rows[0].ID != "r1.1" || rows[0].Source != runmodel.AssumptionReviewer || rows[0].State != runmodel.AssumptionOpen ||
					*a.AssumptionsReported != 0 || *a.ReviewAssumptionsReported != 1 {
					t.Errorf("rows = %+v attempt %+v", rows, a)
				}
				if !strings.Contains(event, `"assumptions":[]`) || !strings.Contains(event, `"review_assumptions":[{"id":"r1.1","sha256":"`+hashOf("Retries are not idempotent")+`"}]`) {
					t.Errorf("event = %s", event)
				}
			}},
		"omits the list": {`{"verdict":"pass"}`, runmodel.NeedsHuman, runmodel.WaitReview,
			func(t *testing.T, a runmodel.AttemptRecord, rows []runmodel.Assumption, event string) {
				if len(rows) != 0 || a.ReviewAssumptionsReported != nil || a.Review.Verdict != runmodel.VerdictInvalid ||
					a.Error != "review verdict invalid: assumptions: the verdict line reports no assumptions list (\"assumptions\": [] when there are none)" {
					t.Errorf("rows = %+v attempt %+v review %+v", rows, a, a.Review)
				}
				if !strings.Contains(event, `"assumptions":[]`) || strings.Contains(event, "review_assumptions") {
					t.Errorf("event = %s", event)
				}
			}},
		"fails": {`{"verdict":"fail","reason":"The specification requires 404"}`, runmodel.Failed, "",
			func(t *testing.T, a runmodel.AttemptRecord, rows []runmodel.Assumption, event string) {
				if len(rows) != 0 || a.ErrorClass != executor.ClassUnmet || a.Error != "review fail: The specification requires 404" || a.ReviewAssumptionsReported != nil {
					t.Errorf("rows = %+v attempt %+v", rows, a)
				}
			}},
		"fails with a list": {verdictWith("fail", "The limit is inclusive"), runmodel.Failed, "",
			func(t *testing.T, a runmodel.AttemptRecord, rows []runmodel.Assumption, event string) {
				if len(rows) != 1 || rows[0].ID != "r1.1" || rows[0].State != runmodel.AssumptionRecord {
					t.Errorf("rows = %+v", rows)
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
			gitIn(t, dir, "commit", "-qm", "init")
			agent := &reviewAgent{}
			agent.work = func(_ context.Context, r executor.Request) executor.Result {
				writeIn(t, dir, "b.go", "package a // new\n")
				return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith()}}
			}
			agent.review = reviewReply(c.review)
			w := parseWF(t, `
  - {id: a, `+underApproval+`, `+reviewSpec+`}
`)
			id, _, _ := runWFIn(t, e, agent, w, dir)
			e.wantStates(id, map[string]runmodel.TaskState{"a": c.state})
			a := e.lastAttempt(id, "a")
			evs := e.events(id, "a", "task."+string(c.state))
			if a.WaitCause != c.cause || len(evs) != 1 {
				t.Fatalf("cause %q, events %v", a.WaitCause, evs)
			}
			c.check(t, a, e.assumptions(id, "a"), evs[0])
		})
	}
}

// The review block states what the worker assumed in the attempt, whole,
// also when the diff alone fills the block.
func TestReviewBlockHoldsTheWorkersAssumptions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	gitIn(t, dir, "commit", "-qm", "init")
	long := strings.Repeat("x", runmodel.MaxAssumptionField)
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		writeIn(t, dir, "big.txt", strings.Repeat("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde\n", 8<<10)) // 512 KiB
		list := make([]map[string]string, runmodel.MaxAssumptions)
		for i := range list {
			list[i] = map[string]string{"decision": long, "reason": "line one\nline two", "impact": long}
		}
		list[0]["decision"] = "Store timestamps in UTC"
		b, _ := json.Marshal(map[string]any{"verdict": "pass", "assumptions": list})
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: string(b)}}
	}
	agent.review = reviewReply(passWith())
	w := parseWF(t, `
  - {id: a, `+underApproval+`, `+reviewSpec+`}
  - {id: plain, `+agentTask+`, `+reviewSpec+`, depends_on: [a]}
`)
	runWFIn(t, e, agent, w, dir)
	if len(agent.reviews) != 1 {
		t.Fatalf("reviews = %d", len(agent.reviews))
	}
	block := agent.reviews[0].Agent.Review
	head := "## worker verdict\npass\n## assumptions the worker reported in this attempt\n" +
		"a1.1: Store timestamps in UTC\n  reason: line one line two\n  impact: " + long + "\n" +
		"a1.2: " + long + "\n  reason: line one line two\n  impact: " + long + "\n"
	if !strings.Contains(block, head) {
		t.Fatalf("block lacks the assumptions section:\n%.2000s", block)
	}
	if !strings.Contains(block, "a1.20: "+long+"\n  reason: line one line two\n  impact: "+long+"\n## operator decisions recorded for this task\nnone\n## checks\n") {
		t.Fatalf("block lacks the last assumption or the decisions section")
	}
	// The sections take nothing from the diff: the block's bound is raised
	// by their size, so the block is larger than a block may otherwise be.
	sections := strings.Index(block, "## checks\n") - strings.Index(block, "## assumptions the worker reported")
	if !strings.Contains(block, "[diff cut: the first ") || len(block) <= engine.MaxReviewBlockBytes || len(block) > engine.MaxReviewBlockBytes+sections ||
		len(block) < engine.MaxReviewDiffBytes+sections {
		t.Fatalf("block is %d bytes, bound %d, sections %d", len(block), engine.MaxReviewBlockBytes, sections)
	}
}

// A task outside the setting has no such sections.
func TestReviewBlockWithoutTheSetting(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	gitIn(t, dir, "commit", "-qm", "init")
	agent := &reviewAgent{}
	w := parseWF(t, `
  - {id: a, `+agentTask+`, `+reviewSpec+`}
`)
	runWFIn(t, e, agent, w, dir)
	if len(agent.reviews) != 1 || strings.Contains(agent.reviews[0].Agent.Review, "assumptions") || strings.Contains(agent.reviews[0].Agent.Review, "operator decisions") {
		t.Fatalf("block:\n%s", agent.reviews[0].Agent.Review)
	}
}
