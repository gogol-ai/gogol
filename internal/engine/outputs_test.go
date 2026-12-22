//go:build unix

package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

const (
	approvedSchema = `{"type":"object","required":["approved"],"properties":{"approved":{"type":"boolean"}}}`
	countSchema    = `{"type":"object","required":["count"],"properties":{"count":{"type":"integer"}}}`
)

// withSchema freezes schema as the result schema of the tasks, as loading a
// workflow file would.
func withSchema(w *workflow.Workflow, schema string, tasks ...string) *workflow.Workflow {
	for i := range w.Tasks {
		for _, id := range tasks {
			if w.Tasks[i].ID == id {
				w.Tasks[i].ResultSchema = schema
			}
		}
	}
	return w
}

// writingAgent answers with the reply of the task and, as the real agent
// executor does, saves it as the attempt's reply.md.
func writingAgent(replies map[string]string, seen func(executor.Request)) fakeExec {
	return func(_ context.Context, r executor.Request) executor.Result {
		if seen != nil {
			seen(r)
		}
		reply := replies[r.TaskID]
		_ = os.WriteFile(filepath.Join(r.ArtifactDir, "reply.md"), []byte(reply), 0o600)
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}
}

func (e *env) lastAttempt(runID, task string) runmodel.AttemptRecord {
	e.t.Helper()
	a := e.attempts(runID, task)
	if len(a) == 0 {
		e.t.Fatalf("task %s has no attempts", task)
	}
	return a[len(a)-1]
}

func (e *env) outputs(attemptID int64) map[string]runmodel.OutputRecord {
	e.t.Helper()
	recs, err := e.db.Outputs(context.Background(), attemptID)
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]runmodel.OutputRecord{}
	for _, r := range recs {
		m[r.Name] = r
	}
	return m
}

func runIn(t *testing.T, e *env, eng *engine.Engine, w *workflow.Workflow, dir string) (string, engine.Result) {
	t.Helper()
	id := engine.NewRunID(time.Now())
	res, err := eng.Run(context.Background(), id, w, dir)
	if err != nil {
		t.Fatal(err)
	}
	return id, res
}

// An agent delivers its result in the verdict line; one that is missing or
// does not match fails the attempt as schema_unmet with a typed record,
// before its checks run; the result of a fail or human verdict is ignored
// (a fail verdict stays unmet).
func TestAgentResult(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	res := `outputs: {result: {schema: s.json}}`
	w := withSchema(parseWF(t, `
  - {id: ok, `+agentTask+`, `+res+`}
  - {id: wrongtype, `+agentTask+`, `+res+`, checks: [{name: c, command: "touch checked-wrongtype"}]}
  - {id: noresult, `+agentTask+`, `+res+`, checks: [{name: c, command: "touch checked-noresult"}]}
  - {id: failv, `+agentTask+`, `+res+`}
  - {id: humanv, `+agentTask+`, `+res+`}
  - {id: dupkey, `+agentTask+`, `+res+`}
  - {id: huge, `+agentTask+`, `+res+`}
  - {id: nullres, `+agentTask+`, outputs: {result: {schema: n.json}}}
  - {id: nested, `+agentTask+`, outputs: {result: {schema: m.json}}}
`), approvedSchema, "ok", "wrongtype", "noresult", "failv", "humanv", "dupkey", "huge")
	withSchema(w, `{"type":"null"}`, "nullres")
	withSchema(w, `{"properties":{"issues":{"type":"array","items":{"type":"object","required":["file"]}}}}`, "nested")
	agent := writingAgent(map[string]string{
		"ok":        "Reviewed.\n" + `{"verdict":"pass","reason":"ok","result":{"approved":true}}`,
		"wrongtype": `{"verdict":"pass","result":{"approved":"yes"}}`,
		"noresult":  `{"verdict":"pass","reason":"fine"}`,
		"failv":     `{"verdict":"fail","reason":"no","result":{"approved":false}}`,
		"humanv":    `{"verdict":"human","result":{"approved":true}}`,
		"dupkey":    `{"verdict":"pass","result":{"approved":true},"Result":{"approved":false}}`,
		"huge":      `{"verdict":"pass","result":{"approved":true,"pad":"` + strings.Repeat("x", 70<<10) + `"}}`,
		"nullres":   `{"verdict":"pass","result":null}`,
		"nested":    `{"verdict":"pass","result":{"issues":[{"file":"a.go"},{"line":3}]}}`,
	}, nil)
	id, _, dir := e.runVerify(t, agent, w)
	e.wantStates(id, map[string]runmodel.TaskState{
		"ok": runmodel.Succeeded, "wrongtype": runmodel.Failed, "noresult": runmodel.Failed, "failv": runmodel.Failed,
		"humanv": runmodel.NeedsHuman, "dupkey": runmodel.NeedsHuman, "huge": runmodel.Failed, "nullres": runmodel.Succeeded, "nested": runmodel.Failed,
	})

	ok := e.lastAttempt(id, "ok")
	if r := e.outputs(ok.ID)["result"]; r.JSON != `{"approved":true}` || r.Kind != runmodel.OutputResult || r.Size == 0 {
		t.Errorf("stored result = %+v", r)
	}
	if r := e.outputs(e.lastAttempt(id, "nullres").ID)["result"]; r.JSON != "null" {
		t.Errorf("a null result = %+v", r)
	}
	kinds := map[string]string{"wrongtype": runmodel.ResultMismatch, "noresult": runmodel.ResultMissing,
		"huge": runmodel.ResultTooLarge, "nested": runmodel.ResultMismatch}
	for task, want := range map[string][]string{
		"wrongtype": {"result: does not match its schema", "$.approved: expected boolean, got string"},
		"noresult":  {"result: missing", "no result key"},
		"huge":      {"result: too large"},
		"nested":    {"$.issues[1].file: required property is missing"},
	} {
		a := e.lastAttempt(id, task)
		if a.ErrorClass != executor.ClassSchemaUnmet || a.Verdict != runmodel.VerdictPass || len(e.outputs(a.ID)) != 0 {
			t.Errorf("%s: class %q verdict %q outputs %v", task, a.ErrorClass, a.Verdict, e.outputs(a.ID))
		}
		if a.ResultCheck == nil || a.ResultCheck.Kind != kinds[task] {
			t.Errorf("%s: result check %+v, want kind %s", task, a.ResultCheck, kinds[task])
		}
		for _, w := range want {
			if !strings.Contains(a.Error, w) {
				t.Errorf("%s: error %q lacks %q", task, a.Error, w)
			}
		}
		if cs, _ := e.db.Checks(context.Background(), a.ID); len(cs) != 0 {
			t.Errorf("%s: checks ran: %+v", task, cs)
		}
	}
	for _, task := range []string{"wrongtype", "noresult"} {
		if _, err := os.Stat(filepath.Join(dir, "checked-"+task)); err == nil {
			t.Errorf("the checks of %s ran after its result failed", task)
		}
	}
	// A fail or human verdict keeps its own outcome, and its result is not kept.
	if a := e.lastAttempt(id, "failv"); !strings.HasPrefix(a.Error, "verdict fail") || a.ErrorClass != executor.ClassUnmet ||
		a.ResultCheck != nil || len(e.outputs(a.ID)) != 0 {
		t.Errorf("failv: %q %v", a.Error, e.outputs(a.ID))
	}
	if a := e.lastAttempt(id, "humanv"); len(e.outputs(a.ID)) != 0 {
		t.Errorf("humanv outputs %v", e.outputs(a.ID))
	}
	if a := e.lastAttempt(id, "dupkey"); a.Verdict != runmodel.VerdictInvalid {
		t.Errorf("dupkey verdict %q", a.Verdict)
	}
}

// A shell task puts its result on the last line of standard output; its exit
// status still decides its verdict.
func TestShellResult(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	res := `outputs: {result: {schema: s.json}}`
	w := withSchema(parseWF(t, `
  - {id: ok, executor: shell, command: "echo log; echo '{\"result\":{\"count\":3}}'; echo", `+res+`}
  - {id: noline, executor: shell, command: "echo hi", `+res+`}
  - {id: notlast, executor: shell, command: "echo '{\"result\":{\"count\":3}}'; echo done", `+res+`}
  - {id: nokey, executor: shell, command: "echo '{\"count\":3}'", `+res+`}
  - {id: exitfail, executor: shell, command: "echo '{\"result\":{\"count\":3}}'; exit 1", `+res+`}
  - {id: wrong, executor: shell, command: "echo '{\"result\":{\"count\":\"x\"}}'", `+res+`}
  - {id: dup, executor: shell, command: "echo '{\"result\":{\"count\":1},\"result\":{\"count\":2}}'", `+res+`}
  - {id: bigline, executor: shell, command: "printf '{\"result\":\"'; head -c 70000 /dev/zero | tr '\\0' x; echo '\"}'", `+res+`}
  - {id: bigresult, executor: shell, command: "printf '{\"result\":\"'; head -c 66000 /dev/zero | tr '\\0' x; echo '\"}'", `+res+`}
`), countSchema, "ok", "noline", "notlast", "nokey", "exitfail", "wrong", "dup")
	withSchema(w, `{"type":"string"}`, "bigline", "bigresult")
	id, _, _ := e.runVerify(t, nil, w)
	e.wantStates(id, map[string]runmodel.TaskState{"ok": runmodel.Succeeded, "noline": runmodel.Failed, "notlast": runmodel.Failed,
		"nokey": runmodel.Failed, "exitfail": runmodel.Failed, "wrong": runmodel.Failed, "dup": runmodel.Failed, "bigline": runmodel.Failed, "bigresult": runmodel.Failed})
	if r := e.outputs(e.lastAttempt(id, "ok").ID)["result"]; r.JSON != `{"count":3}` {
		t.Errorf("result = %+v", r)
	}
	for task, want := range map[string]string{
		"noline":    "result: missing: the last line of standard output is not a JSON object",
		"notlast":   "result: missing",
		"nokey":     "result: missing: the last line of standard output has no result key",
		"wrong":     "$.count: expected integer, got string",
		"dup":       "result: missing",
		"bigline":   "result: too large: the last line of standard output is over",
		"bigresult": "result: too large: 66",
	} {
		a := e.lastAttempt(id, task)
		if a.ErrorClass != executor.ClassSchemaUnmet || a.ResultCheck == nil || !strings.Contains(a.Error, want) || len(e.outputs(a.ID)) != 0 {
			t.Errorf("%s: class %q check %+v error %q outputs %v; want %q", task, a.ErrorClass, a.ResultCheck, a.Error, e.outputs(a.ID), want)
		}
	}
	// The exit status decides: no verdict key is needed, and a failing
	// command has no result.
	if a := e.lastAttempt(id, "exitfail"); a.Verdict != runmodel.VerdictFail || len(e.outputs(a.ID)) != 0 {
		t.Errorf("exitfail: verdict %q outputs %v", a.Verdict, e.outputs(a.ID))
	}
}

// Output cut at the log limit loses its last line: the result is missing and
// the reason says why.
func TestShellResultTruncatedOutput(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := withSchema(parseWF(t, `
  - {id: a, executor: shell, command: "head -c 2000 /dev/zero | tr '\\0' x; echo; echo '{\"result\":{\"count\":1}}'", outputs: {result: {schema: s.json}}}
`), countSchema, "a")
	eng := newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{MaxLogBytes: 500}}, e.stateDir, nil)
	id, _ := runIn(t, e, eng, w, t.TempDir())
	a := e.lastAttempt(id, "a")
	if a.ErrorClass != executor.ClassSchemaUnmet || a.ResultCheck == nil || a.ResultCheck.Kind != runmodel.ResultMissing || !strings.Contains(a.Error, "truncated") {
		t.Errorf("%q %q", a.ErrorClass, a.Error)
	}
}

// A task without a usable frozen schema fails as an infrastructure error:
// a result that cannot be checked is never accepted.
func TestResultWithoutFrozenSchema(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, executor: shell, command: "echo '{\"result\":1}'", outputs: {result: {schema: s.json}}}
`)
	id, _, _ := e.runVerify(t, nil, w)
	a := e.lastAttempt(id, "a")
	if a.Outcome != executor.OutcomeInfraError || !strings.Contains(a.Error, "no schema") {
		t.Errorf("%q %q", a.Outcome, a.Error)
	}
}

// Files are captured after the checks pass, from the tree as the checks left
// it; a failed attempt captures nothing.
func TestFileCaptureAfterChecks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: good, executor: shell, command: "mkdir -p docs; echo plan > docs/plan.md", outputs: {files: {plan: docs/plan.md}},
     checks: [{name: touchup, command: "echo more >> docs/plan.md"}]}
  - {id: badcheck, executor: shell, command: "echo x > out.txt", outputs: {files: {out: out.txt}}, checks: [{name: no, command: "false"}]}
  - {id: missing, executor: shell, command: "true", outputs: {files: {plan: docs/nope.md}}}
  - {id: isdir, executor: shell, command: "mkdir -p d", outputs: {files: {plan: d}}}
  - {id: bigfile, executor: shell, command: "head -c 16777217 /dev/zero > big.bin", outputs: {files: {big: big.bin}}}
`)
	id, _, dir := e.runVerify(t, nil, w)
	e.wantStates(id, map[string]runmodel.TaskState{"good": runmodel.Succeeded, "badcheck": runmodel.Failed, "missing": runmodel.Failed,
		"isdir": runmodel.Failed, "bigfile": runmodel.Failed})
	a := e.lastAttempt(id, "good")
	rec := e.outputs(a.ID)["plan"]
	copyPath := filepath.Join(e.stateDir, rec.Path)
	if rec.Kind != runmodel.OutputFile || rec.Path != filepath.Join("runs", id, "outputs", "good", "1", "files", "plan") {
		t.Errorf("record = %+v", rec)
	}
	got, _ := os.ReadFile(copyPath)
	if string(got) != "plan\nmore\n" || rec.Size != 10 {
		t.Errorf("copy = %q size %d", got, rec.Size)
	}
	if fi, _ := os.Stat(copyPath); fi.Mode().Perm() != 0o400 {
		t.Errorf("copy mode %v", fi.Mode())
	}
	if fi, _ := os.Stat(filepath.Dir(copyPath)); fi.Mode().Perm() != 0o500 {
		t.Errorf("directory mode %v", fi.Mode())
	}
	if !strings.HasPrefix(copyPath, e.stateDir) || strings.HasPrefix(copyPath, dir) {
		t.Errorf("the copy must be in the state directory, outside the working directory: %s", copyPath)
	}
	for task, want := range map[string]string{
		"missing": "output plan: docs/nope.md does not exist",
		"isdir":   "output plan: d is not a regular file",
		"bigfile": "output big: big.bin is 16777217 bytes, above the limit",
	} {
		a := e.lastAttempt(id, task)
		if a.ErrorClass != executor.ClassUnmet || a.Error != want && !strings.Contains(a.Error, want) {
			t.Errorf("%s: class %q error %q, want %q", task, a.ErrorClass, a.Error, want)
		}
	}
	// A failed attempt leaves nothing behind.
	if a := e.lastAttempt(id, "badcheck"); len(e.outputs(a.ID)) != 0 || a.ErrorClass != executor.ClassUnmet {
		t.Errorf("badcheck: %v %q", e.outputs(a.ID), a.ErrorClass)
	}
	for _, task := range []string{"badcheck", "missing", "isdir", "bigfile"} {
		if _, err := os.Stat(filepath.Join(e.stateDir, "runs", id, "outputs", task)); err == nil {
			t.Errorf("%s left a copy in the state directory", task)
		}
	}
}

// What a task declares and what the engine captured are recorded with the
// success, and the event carries the hashes.
func TestOutputsEventAndLoopTreatment(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, executor: shell, command: "echo hi > f.txt", outputs: {files: {f: f.txt}}}
`)
	id, _, _ := e.runVerify(t, nil, w)
	rec := e.outputs(e.lastAttempt(id, "a").ID)["f"]
	evs, _ := e.db.Events(context.Background(), id)
	found := false
	for _, ev := range evs {
		found = found || ev.Type == "task.succeeded" && strings.Contains(ev.Payload, rec.SHA256)
	}
	if !found || len(rec.SHA256) != 64 {
		t.Errorf("the success event lacks the hash of the capture: %+v", evs)
	}
}

// A capture that fails after the checks passed makes an unmet attempt, which
// a loop redoes (the file may be there the next time).
func TestOutputFailureIteratesLoop(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, executor: shell, command: "if [ $GOGOL_ITERATION = 2 ]; then echo x > f.txt; fi", max_iterations: 2,
     outputs: {files: {f: f.txt}}, checks: [{name: c, command: "true"}]}
`)
	id, res, _ := e.runVerify(t, nil, w)
	atts := e.attempts(id, "a")
	if res.Status != runmodel.RunSucceeded || len(atts) != 2 || atts[0].ErrorClass != executor.ClassUnmet || atts[1].Iteration != 2 || len(e.outputs(atts[1].ID)) != 1 {
		t.Fatalf("res %+v attempts %+v", res, atts)
	}
}

// An input resolves to the producer's captured output, whether the producer
// is a direct or a transitive dependency, and reaches the work as a path.
func TestInputsDelivered(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := withSchema(parseWF(t, `
  - {id: design, executor: shell, command: "echo plan-v1 > plan.md; echo '{\"result\":{\"count\":7}}'",
     outputs: {files: {plan: plan.md}, result: {schema: s.json}}}
  - {id: build, executor: shell, depends_on: [design], inputs: {plan: design.files.plan, summary: design.result},
     command: "cp \"$GOGOL_INPUT_PLAN\" built-from-plan; cp \"$GOGOL_INPUT_SUMMARY\" built-summary"}
  - {id: ship, executor: shell, depends_on: [build], inputs: {plan: design.files.plan},
     command: "cat \"$GOGOL_INPUT_PLAN\" > shipped", checks: [{name: sees, command: "test -f \"$GOGOL_INPUT_PLAN\""}]}
`), countSchema, "design")
	var mu sync.Mutex
	got := map[string][]executor.Input{}
	eng := newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: recordInputs(&mu, got, &shell.Executor{})}, e.stateDir, nil)
	dir := t.TempDir()
	id, res := runIn(t, e, eng, w, dir)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	if read("built-from-plan") != "plan-v1\n" || read("built-summary") != `{"count":7}`+"\n" || read("shipped") != "plan-v1\n" {
		t.Errorf("inputs read: %q %q %q", read("built-from-plan"), read("built-summary"), read("shipped"))
	}
	d := e.lastAttempt(id, "design")
	ins := got["build"]
	if len(ins) != 2 || ins[0].Name != "plan" || ins[0].Producer != "design" || ins[0].ProducerAttempt != 1 || ins[0].Kind != "file" ||
		ins[1].Name != "summary" || ins[1].Kind != "result" || !strings.HasPrefix(ins[0].Path, e.stateDir) {
		t.Errorf("inputs = %+v", ins)
	}
	// Traceable: the store names the producing attempt of each input.
	recs, err := e.db.Inputs(context.Background(), e.lastAttempt(id, "build").ID)
	if err != nil || len(recs) != 2 || recs[0].ProducerTask != "design" || recs[0].ProducerAttempt != 1 || recs[0].ProducerAttemptID != d.ID {
		t.Errorf("stored inputs = %+v, %v", recs, err)
	}
	if recs, _ := e.db.Inputs(context.Background(), e.lastAttempt(id, "ship").ID); len(recs) != 1 || recs[0].ProducerTask != "design" {
		t.Errorf("transitive input = %+v", recs)
	}
	// Checks get the same variables: ship's check passed.
	if cs, _ := e.db.Checks(context.Background(), e.lastAttempt(id, "ship").ID); len(cs) != 1 || !cs[0].Passed() {
		t.Errorf("checks = %+v", cs)
	}
	// The captured copy cannot be changed by the work.
	if err := os.WriteFile(ins[0].Path, []byte("tampered"), 0o600); err == nil {
		t.Error("the captured copy is writable")
	}
}

// recordInputs remembers the inputs each task is run with.
func recordInputs(mu *sync.Mutex, got map[string][]executor.Input, next engine.Executor) engine.Executor {
	return execFunc(func(ctx context.Context, r executor.Request) (executor.Result, error) {
		mu.Lock()
		got[r.TaskID] = r.Inputs
		mu.Unlock()
		return next.Execute(ctx, r)
	})
}

type execFunc func(ctx context.Context, req executor.Request) (executor.Result, error)

func (f execFunc) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	return f(ctx, req)
}

// A producer that failed and is retried by the operator gives its dependent
// the output of the attempt that succeeded.
func TestRetriedProducerGivesNewOutput(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: design, executor: shell, command: "if [ -f ready ]; then echo plan-v2 > plan.md; fi", outputs: {files: {plan: plan.md}}}
  - {id: build, executor: shell, depends_on: [design], inputs: {plan: design.files.plan}, command: "cp \"$GOGOL_INPUT_PLAN\" got"}
`)
	var mu sync.Mutex
	got := map[string][]executor.Input{}
	eng := newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: recordInputs(&mu, got, &shell.Executor{})}, e.stateDir, nil)
	dir := t.TempDir()
	id, res := runIn(t, e, eng, w, dir)
	e.wantStates(id, map[string]runmodel.TaskState{"design": runmodel.Failed, "build": runmodel.Blocked})
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	os.WriteFile(filepath.Join(dir, "ready"), nil, 0o644)
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"design"}}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"design": runmodel.Succeeded, "build": runmodel.Succeeded})
	if b, _ := os.ReadFile(filepath.Join(dir, "got")); string(b) != "plan-v2\n" {
		t.Errorf("build read %q", b)
	}
	if in := got["build"]; len(in) != 1 || in[0].ProducerAttempt != 2 {
		t.Errorf("inputs = %+v", in)
	}
}

// Outputs survive an interruption: a dependent that starts after a resume
// gets what the producer captured before, without the producer running again.
func TestInputsSurviveRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: design, executor: shell, command: "echo plan > plan.md", outputs: {files: {plan: plan.md}}}
  - {id: build, executor: shell, depends_on: [design], inputs: {plan: design.files.plan}, command: "cp \"$GOGOL_INPUT_PLAN\" got"}
`)
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	runs := map[string]int{}
	counting := execFunc(func(c context.Context, r executor.Request) (executor.Result, error) {
		mu.Lock()
		runs[r.TaskID]++
		mu.Unlock()
		res, err := (&shell.Executor{}).Execute(c, r)
		if r.TaskID == "design" {
			cancel() // the run is interrupted right after the producer ran
		}
		return res, err
	})
	eng := newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: counting}, e.stateDir, nil)
	dir := t.TempDir()
	id := engine.NewRunID(time.Now())
	if _, err := eng.Run(ctx, id, w, dir); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"design": runmodel.Succeeded, "build": runmodel.Cancelled})
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"design": runmodel.Succeeded, "build": runmodel.Succeeded})
	if b, _ := os.ReadFile(filepath.Join(dir, "got")); string(b) != "plan\n" || runs["design"] != 1 {
		t.Errorf("build read %q, design ran %d times", b, runs["design"])
	}
}

// storeWithoutOutputs forgets that any attempt captured outputs.
type storeWithoutOutputs struct{ engine.Store }

func (storeWithoutOutputs) LatestOutputs(context.Context, string, string) (runmodel.LatestOutputs, bool, error) {
	return runmodel.LatestOutputs{}, false, nil
}

// An input that cannot be delivered ends the attempt as an infrastructure
// error without running the task; it is never delivered empty.
func TestMissingInputIsInfraError(t *testing.T) {
	t.Parallel()
	const y = `
  - {id: design, executor: shell, command: "echo plan > plan.md", outputs: {files: {plan: plan.md}}}
  - {id: build, executor: shell, depends_on: [design], inputs: {plan: design.files.plan}, command: "echo ran > ran"}
`
	t.Run("no row", func(t *testing.T) {
		e := newEnv(t)
		eng := newEngine(storeWithoutOutputs{e.store}, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, e.stateDir, nil)
		dir := t.TempDir()
		id, _ := runIn(t, e, eng, parseWF(t, y), dir)
		a := e.lastAttempt(id, "build")
		if a.Outcome != executor.OutcomeInfraError || !strings.Contains(a.Error, "has no captured outputs") {
			t.Errorf("attempt = %+v", a)
		}
		if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
			t.Error("the task ran without its input")
		}
		e.wantStates(id, map[string]runmodel.TaskState{"design": runmodel.Succeeded, "build": runmodel.Failed})
	})
	t.Run("copy changed", func(t *testing.T) {
		e := newEnv(t)
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		ex := execFunc(func(c context.Context, r executor.Request) (executor.Result, error) {
			res, err := (&shell.Executor{}).Execute(c, r)
			if r.TaskID == "design" {
				cancel()
			}
			return res, err
		})
		eng := newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: ex}, e.stateDir, nil)
		id := engine.NewRunID(time.Now())
		if _, err := eng.Run(ctx, id, parseWF(t, y), dir); err != nil {
			t.Fatal(err)
		}
		// Someone with write access to the state directory replaces the copy.
		copyPath := filepath.Join(e.stateDir, "runs", id, "outputs", "design", "1", "files")
		os.Chmod(copyPath, 0o700)
		os.Remove(filepath.Join(copyPath, "plan"))
		os.WriteFile(filepath.Join(copyPath, "plan"), []byte("evil\n"), 0o600)
		if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err != nil {
			t.Fatal(err)
		}
		a := e.lastAttempt(id, "build")
		if a.Outcome != executor.OutcomeInfraError || !strings.Contains(a.Error, "SHA-256 differs") {
			t.Errorf("attempt = %+v", a)
		}
		if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
			t.Error("the task ran with a changed input")
		}
	})
}

// Approving a task waiting for a person captures its outputs as a pass would;
// a result that is missing or wrong, or a file that is gone, refuses the
// resume and changes nothing.
func TestApproveCapturesOutputs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := withSchema(parseWF(t, `
  - {id: good, `+agentTask+`, outputs: {files: {doc: doc.md}, result: {schema: s.json}}}
  - {id: noresult, `+agentTask+`, outputs: {result: {schema: s.json}}}
  - {id: wrongresult, `+agentTask+`, outputs: {result: {schema: s.json}}}
  - {id: nofile, `+agentTask+`, outputs: {files: {doc: nofile.md}}}
  - {id: plain, `+agentTask+`}
  - {id: after, executor: shell, depends_on: [good], inputs: {doc: good.files.doc, r: good.result}, command: "cp \"$GOGOL_INPUT_DOC\" got-doc; cp \"$GOGOL_INPUT_R\" got-r"}
`), approvedSchema, "good", "noresult", "wrongresult")
	human := `{"verdict":"human","reason":"look"}`
	agent := writingAgent(map[string]string{
		"good":        `{"verdict":"human","reason":"look","result":{"approved":true}}`,
		"noresult":    human,
		"wrongresult": `{"verdict":"human","result":{"approved":1}}`,
		"nofile":      human,
		"plain":       human,
	}, nil)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "doc.md"), []byte("the doc\n"), 0o644)
	eng := e.verifyEngine(agent)
	id, res := runIn(t, e, eng, w, dir)
	if res.Status != runmodel.RunNeedsHuman || len(res.Waiting) != 5 {
		t.Fatalf("res = %+v", res)
	}

	// Refused: nothing changes, not even for the tasks that could be approved.
	for task, want := range map[string]string{
		"noresult":    "declares a result, but the verdict line of its attempt 1 has no result",
		"wrongresult": "does not match its schema: $.approved: expected boolean, got integer",
		"nofile":      "output doc: nofile.md does not exist",
	} {
		_, err := eng.Resume(context.Background(), id, engine.Decisions{Approve: []string{"good", task}})
		if !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), want) {
			t.Errorf("approve %s: %v, want %q", task, err, want)
		}
		e.wantStates(id, map[string]runmodel.TaskState{"good": runmodel.NeedsHuman, task: runmodel.NeedsHuman})
		if outs := e.outputs(e.lastAttempt(id, "good").ID); len(outs) != 0 {
			t.Errorf("approve %s changed the store: %v", task, outs)
		}
	}
	// A task without outputs is approved as before.
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Approve: []string{"plain"}}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"plain": runmodel.Succeeded})

	// Approved: captured from the stored reply and the working directory, and
	// the dependent receives them.
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Approve: []string{"good"}, Reason: "looks right"}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"good": runmodel.Succeeded, "after": runmodel.Succeeded})
	outs := e.outputs(e.lastAttempt(id, "good").ID)
	if outs["result"].JSON != `{"approved":true}` || outs["doc"].Size != 8 || len(outs["doc"].SHA256) != 64 {
		t.Errorf("outputs = %+v", outs)
	}
	evs, _ := e.db.Events(context.Background(), id)
	hashed := false
	for _, ev := range evs {
		hashed = hashed || ev.Type == "task.approved" && strings.Contains(ev.Payload, outs["doc"].SHA256)
	}
	if !hashed {
		t.Error("the approval event does not record the hashes")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "got-doc")); string(b) != "the doc\n" {
		t.Errorf("dependent read %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "got-r")); string(b) != `{"approved":true}`+"\n" {
		t.Errorf("dependent read %q", b)
	}
}
