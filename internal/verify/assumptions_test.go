//go:build unix

package verify_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Verification of tasks under assumption approval.

// assuming is an agent whose work writes api.txt and replies per attempt
// (a pass reporting nothing by default), and whose reviewer does the same.
type assuming struct {
	mu     sync.Mutex
	work   map[int]string
	review map[int]string
}

func reports(decisions ...string) string {
	var list []string
	for _, d := range decisions {
		list = append(list, `{"decision":"`+d+`","reason":"the specification is silent","impact":"API"}`)
	}
	return `{"verdict":"pass","reason":"ok","assumptions":[` + strings.Join(list, ",") + `]}`
}

func (a *assuming) Execute(_ context.Context, r executor.Request) (executor.Result, error) {
	if r.Started != nil {
		if err := r.Started(executor.Process{PGID: 1}); err != nil {
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error()}, nil
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	replies := a.work
	if r.Agent.Review != "" {
		replies = a.review
	} else {
		_ = os.WriteFile(filepath.Join(r.WorkDir, "api.txt"), []byte("v1\n"), 0o644)
	}
	reply, ok := replies[r.Attempt]
	if !ok {
		reply = reports()
	}
	now := time.Now()
	return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}, StartedAt: now, FinishedAt: now}, nil
}

func (f *fixture) resume(agent engine.Executor, d engine.Decisions) engine.Result {
	f.t.Helper()
	s := f.store()
	defer s.Close()
	eng := newEngine(s, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}, workflow.ExecutorAgent: agent}, f.state, nil)
	res, err := eng.Resume(context.Background(), f.id, d)
	if err != nil {
		f.t.Fatalf("resume: %v", err)
	}
	f.headSave = f.head()
	return res
}

func decide(attempt int, decisions ...string) engine.Decisions {
	file := engine.DecisionsFile{Path: "api.yaml", Task: "api", Attempt: attempt}
	for _, d := range decisions {
		id, answer, rejected := strings.Cut(d, "=")
		file.Decisions = append(file.Decisions, runmodel.AssumptionDecision{ID: id, Accept: !rejected, Answer: answer})
	}
	return engine.Decisions{Assumptions: []engine.DecisionsFile{file}}
}

// assumedWF: a reviewed, guarded task under assumption approval whose check
// passes while the file allow exists outside the repository.
func assumedWF(allow string) string {
	return `
  - id: api
    executor: agent
    runner: fake
    prompt: p.md
    assumption_approval: task
    writes: ["api.txt"]
    checks: [{name: built, command: "test -s api.txt && test -f '` + allow + `'"}]
    review: {runner: fake, prompt: r.md, model: other}
`
}

// accepted is a run whose task reported an assumption, as did its
// reviewer, and succeeded by their acceptance.
func accepted(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "", nil)
	write(t, f.ext, "allow", "")
	write(t, f.top, "wf.yaml", wfHeader+assumedWF(filepath.Join(f.ext, "allow")))
	git(t, f.top, "commit", "-qam", "wf")
	agent := &assuming{work: map[int]string{1: reports("Store timestamps in UTC")}, review: map[int]string{1: reports("The limit is inclusive")}}
	if res := f.run("", agent); res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("run: %+v", res)
	}
	if res := f.resume(agent, decide(1, "a1.1", "r1.1")); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	return f
}

// rejectedOnce is a run whose first attempt had one assumption accepted
// and one rejected, and whose second attempt reported none.
func rejectedOnce(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "", nil)
	write(t, f.ext, "allow", "")
	write(t, f.top, "wf.yaml", wfHeader+assumedWF(filepath.Join(f.ext, "allow")))
	git(t, f.top, "commit", "-qam", "wf")
	agent := &assuming{work: map[int]string{1: reports("Store timestamps in UTC", "Return 200 with an empty list")}}
	if res := f.run("", agent); res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("run: %+v", res)
	}
	if res := f.resume(agent, decide(1, "a1.1", "a1.2=Return 404 when nothing matches")); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	return f
}

// failedFirst is a run whose first attempt reported an assumption and
// failed its check, and whose second, after a retry, succeeded at once.
func failedFirst(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "", nil)
	allow := filepath.Join(f.ext, "allow")
	write(t, f.top, "wf.yaml", wfHeader+assumedWF(allow))
	git(t, f.top, "commit", "-qam", "wf")
	agent := &assuming{work: map[int]string{1: reports("Store timestamps in UTC")}}
	if res := f.run("", agent); res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v", res)
	}
	write(t, f.ext, "allow", "")
	if res := f.resume(agent, engine.Decisions{Retry: []string{"api"}}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	return f
}

func TestAcceptedAssumptionsVerify(t *testing.T) {
	t.Parallel()
	f := accepted(t)
	a := f.attempt("api")
	wait, _ := f.lastEvent("task.needs_human")
	acc, _ := f.lastEvent("task.assumptions_accepted")
	if a.CommitSHA == "" || wait["commit"] != nil || acc["commit"] != a.CommitSHA {
		t.Fatalf("commit %q, wait %v, acceptance %v", a.CommitSHA, wait["commit"], acc["commit"])
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "2 assumptions accepted", "every reported assumption was accepted on the attempt's anchor", "tree matches anchor; journal records pass")
	if strings.Contains(out, "approved by the operator") {
		t.Errorf("an acceptance reads as an approval:\n%s", out)
	}

	// It lands: by fast-forward, the final anchor being the accepted one.
	s := f.store()
	eng := newEngine(s, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, f.state, nil)
	res, err := eng.Land(context.Background(), land.Request{RunID: f.id, CheckoutDir: f.top})
	s.Close()
	if err != nil || git(t, f.top, "rev-parse", "HEAD") != a.CommitSHA {
		t.Fatalf("land: %+v, %v", res, err)
	}
}

// The gate of a squash landing judges such a task like any success.
func TestAcceptedAssumptionsGate(t *testing.T) {
	t.Parallel()
	f := accepted(t)
	f.opCommit(map[string]string{"other.txt": "op\n"})
	r := f.mustGate(verify.GateRequest{}, nil)
	if !r.out.Passed || r.out.Result != runmodel.VerifyVerified || r.out.Counts["reproduced"] != 1 || r.out.CandidateCounts["reproduced"] != 1 {
		t.Fatalf("outcome %+v\n%s", r.out, r.text)
	}
}

func TestAcceptedAssumptionsTampered(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		tamper func(f *fixture)
		want   []string
	}{
		"stored commit differs from the acceptance event's": {func(f *fixture) {
			f.exec(`UPDATE task_attempts SET commit_sha = ? WHERE run_id = ?`, strings.Repeat("ab", 20), f.id)
		}, []string{"record commit", "the stored commit disagrees with the event that accepted the assumptions"}},
		"an accepted tree without an approval": {func(f *fixture) {
			f.exec(`UPDATE task_attempts SET approved_tree_sha256 = ? WHERE run_id = ?`, strings.Repeat("ab", 32), f.id)
		}, []string{"record accepted tree", "the attempt was not approved, and its record names an accepted tree"}},
		"review record of another tree": {func(f *fixture) {
			f.exec(`UPDATE attempt_reviews SET tree_sha256 = ?`, strings.Repeat("cd", 32))
		}, []string{"the review record names another tree than its attempt's anchor"}},
		"its check fails when run again": {func(f *fixture) {
			os.Remove(filepath.Join(f.ext, "allow"))
		}, []string{"api", "built", "pass 0"}},
		"no recorded decision": {func(f *fixture) {
			f.exec(`DELETE FROM execution_events WHERE run_id = ? AND type = 'task.assumptions_decided'`, f.id)
			f.rechain()
		}, []string{"the journal accepts the assumptions of an attempt without recording the decisions", "the assumption is stored as decided and the journal records no decision on it"}},
		"a decision on an unknown assumption": {func(f *fixture) {
			f.exec(`UPDATE execution_events SET payload = replace(payload, '"id":"a1.1"', '"id":"a9.9"') WHERE run_id = ? AND type = 'task.assumptions_decided'`, f.id)
			f.rechain()
		}, []string{"assumption a9.9", "the journal records a decision on an assumption no attempt's event lists"}},
		"a decision on another anchor": {func(f *fixture) {
			tree := f.attempt("api").TreeSHA256
			f.exec(`UPDATE execution_events SET payload = replace(payload, ?, ?) WHERE run_id = ? AND type = 'task.assumptions_decided'`, tree, strings.Repeat("ef", 32), f.id)
			f.rechain()
		}, []string{"assumptions of attempt 1", "the decisions were recorded for another tree than the attempt's anchor"}},
		"an approval in the journal": {func(f *fixture) {
			f.exec(`UPDATE execution_events SET type = 'task.approved' WHERE run_id = ? AND type = 'task.assumptions_accepted'`, f.id)
			f.rechain()
		}, []string{"a task under assumption approval is never approved; the journal records an approval"}},
		"a row no event lists": {func(f *fixture) {
			f.exec(`INSERT INTO task_assumptions(run_id, task_id, attempt, id, source, position, decision, reason, impact, sha256, state)
				VALUES (?, 'api', 1, 'a1.2', 'worker', 2, 'd', 'r', 'i', ?, 'record')`, f.id, runmodel.AssumptionHash("d", "r", "i"))
		}, []string{"assumption a1.2", "an assumption is stored that no attempt's event lists"}},
		"the accepted text changed": {func(f *fixture) {
			f.exec(`UPDATE task_assumptions SET decision = 'Store timestamps in local time' WHERE run_id = ? AND id = 'a1.1'`, f.id)
		}, []string{"assumption a1.1 text", "the stored text of the assumption does not hash to the SHA-256 its attempt's event records"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := accepted(t)
			c.tamper(f)
			rep, out := f.verify(verify.Request{})
			wantExit(t, rep, out, 1, c.want...)
		})
	}
}

// The decisions of an earlier attempt were inputs of the later one: they
// are checked although the deciding attempt reported nothing.
func TestEarlierAssumptionsTampered(t *testing.T) {
	t.Parallel()
	f := rejectedOnce(t)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "none reported", "the deciding attempt reported none; stored assumptions match the journal")

	for name, c := range map[string]struct {
		tamper func(f *fixture)
		want   []string
	}{
		"the text of an accepted assumption": {func(f *fixture) {
			f.exec(`UPDATE task_assumptions SET reason = 'because' WHERE run_id = ? AND id = 'a1.1'`, f.id)
		}, []string{"assumption a1.1 text"}},
		"the answer to a rejected assumption": {func(f *fixture) {
			f.exec(`UPDATE task_assumptions SET answer = 'Return 200 as before' WHERE run_id = ? AND id = 'a1.2'`, f.id)
		}, []string{"assumption a1.2 answer", "the stored answer disagrees with the journal: it was changed after it was given"}},
		"text and stored hash together": {func(f *fixture) {
			f.exec(`UPDATE task_assumptions SET decision = 'x', sha256 = ? WHERE run_id = ? AND id = 'a1.1'`,
				runmodel.AssumptionHash("x", "the specification is silent", "API"), f.id)
		}, []string{"assumption a1.1 text"}},
		"the stored hash alone": {func(f *fixture) {
			f.exec(`UPDATE task_assumptions SET sha256 = ? WHERE run_id = ? AND id = 'a1.1'`, strings.Repeat("12", 32), f.id)
		}, []string{"assumption a1.1 sha256", "the stored SHA-256 of the assumption disagrees with its attempt's event"}},
		"a rejection stored as an acceptance": {func(f *fixture) {
			f.exec(`UPDATE task_assumptions SET state = 'accepted', answer = '' WHERE run_id = ? AND id = 'a1.2'`, f.id)
		}, []string{"assumption a1.2 decision", "the stored decision disagrees with the journal"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := rejectedOnce(t)
			c.tamper(f)
			rep, out := f.verify(verify.Request{})
			wantExit(t, rep, out, 1, c.want...)
		})
	}
}

// The assumptions of an attempt that failed are a record nobody decided;
// they are compared with the journal all the same.
func TestRecordedAssumptionsTampered(t *testing.T) {
	t.Parallel()
	f := failedFirst(t)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "the deciding attempt reported none")

	for name, c := range map[string]struct {
		query string
		want  []string
	}{
		"the text of an attempt that failed its check": {`UPDATE task_assumptions SET impact = 'none' WHERE run_id = ?`, []string{"assumption a1.1 text"}},
		"a row deleted":            {`DELETE FROM task_assumptions WHERE run_id = ?`, []string{"assumption a1.1", "an attempt's event lists an assumption that is not stored"}},
		"a record made a decision": {`UPDATE task_assumptions SET state = 'accepted' WHERE run_id = ?`, []string{"the assumption is stored as decided and the journal records no decision on it"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := failedFirst(t)
			f.exec(c.query, f.id)
			rep, out := f.verify(verify.Request{})
			wantExit(t, rep, out, 1, c.want...)
		})
	}
}

// A task outside the setting has no assumptions item, and the setting is
// part of the definition verify compares.
func TestAssumptionApprovalDefinition(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0)
	if strings.Contains(out, "assumption") {
		t.Errorf("a run without the setting reports on assumptions:\n%s", out)
	}

	plain := "\n  - {id: api, executor: agent, runner: fake, prompt: p.md}\n"
	under := "\n  - {id: api, executor: agent, runner: fake, prompt: p.md, assumption_approval: task}\n"
	// The snapshot dropped the setting the trusted workflow has.
	f = newFixture(t, under, nil)
	if res := f.run(plain, &assuming{}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "api", "definition assumption_approval", "off", "task", "the snapshot differs from the trusted workflow")
	// The snapshot added it.
	f = newFixture(t, plain, nil)
	if res := f.run(under, &assuming{}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "api", "definition assumption_approval")
}
