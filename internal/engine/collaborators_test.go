package engine_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The engine's collaborators replaced: what a resume, a setup and an
// estimate do with the answers of the operating system, of a setup's
// command and of a runner's definition, without a process, a command or a
// definition behind them.

// fakeProcesses answers Classify from then, one answer a call and the
// last one from there on, and records what was asked and what was killed.
type fakeProcesses struct {
	mu     sync.Mutex
	then   []engine.ProcessStatus
	asked  []int
	killed []int
	// killErr fails KillGroup.
	killErr error
}

func (p *fakeProcesses) Classify(pgid int, _, _ string) engine.ProcessStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, pgid)
	s := p.then[0]
	if len(p.then) > 1 {
		p.then = p.then[1:]
	}
	return s
}

func (p *fakeProcesses) KillGroup(pgid int, _ time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.killErr != nil {
		return p.killErr
	}
	p.killed = append(p.killed, pgid)
	p.then = []engine.ProcessStatus{engine.ProcessGone}
	return nil
}

// orphanPGID is a process group no test starts: only a fakeProcesses says
// what is left of it.
const orphanPGID = 4242

// crashWithRecordedProcess is a run whose orchestrator died after task a's
// process group was recorded: no process exists.
func crashWithRecordedProcess(t *testing.T, e *env) string {
	t.Helper()
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		_ = r.Started(executor.Process{PGID: orphanPGID, StartTime: "then"})
		e.store.set(func(runmodel.Transition) bool { return true })
		return ok()
	})
	id, _, err := run(t, e, ex, wf(t, 1, "id: a"))
	if err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(nil)
	return id
}

func (e *env) resumeWithProcesses(id string, p engine.Processes, d engine.Decisions) (engine.Result, error) {
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))
	eng.UseProcesses(p)
	return eng.Resume(context.Background(), id, d)
}

// A resume asks its Processes, not the operating system: a group they call
// the run's refuses it, and --kill-orphans has them stop it.
func TestResumeAsksItsProcesses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := crashWithRecordedProcess(t, e)

	p := &fakeProcesses{then: []engine.ProcessStatus{engine.ProcessOurs}}
	_, err := e.resumeWithProcesses(id, p, engine.Decisions{})
	var oe *engine.OrphanError
	if !errors.As(err, &oe) || len(oe.Orphans) != 1 || oe.Orphans[0].PGID != orphanPGID || !oe.Orphans[0].Verified {
		t.Fatalf("err = %v", err)
	}
	if len(p.killed) != 0 || len(p.asked) == 0 {
		t.Fatalf("asked %v, killed %v", p.asked, p.killed)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running})

	res, err := e.resumeWithProcesses(id, p, engine.Decisions{KillOrphans: true})
	if err != nil || res.Status != runmodel.RunInterrupted || len(res.Awaiting) != 1 {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if len(p.killed) != 1 || p.killed[0] != orphanPGID {
		t.Fatalf("killed %v", p.killed)
	}
	evs, _ := e.db.Events(context.Background(), id)
	found := false
	for _, ev := range evs {
		found = found || (ev.Type == "task.interrupted" && strings.Contains(ev.Payload, "orphan_killed_pgid"))
	}
	if !found {
		t.Error("kill not recorded in the event journal")
	}
}

// A group that is the run's when the resume looks and no longer verified
// right before it is killed is not signalled: its id may have been reused.
func TestResumeKillsOnlyAGroupStillVerified(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := crashWithRecordedProcess(t, e)

	p := &fakeProcesses{then: []engine.ProcessStatus{engine.ProcessOurs, engine.ProcessUnverified}}
	_, err := e.resumeWithProcesses(id, p, engine.Decisions{KillOrphans: true})
	var oe *engine.OrphanError
	if !errors.As(err, &oe) || len(oe.Orphans) != 1 || oe.Orphans[0].PGID != orphanPGID || oe.Orphans[0].Verified {
		t.Fatalf("err = %v", err)
	}
	if len(p.killed) != 0 || len(p.asked) != 2 {
		t.Fatalf("asked %v, killed %v", p.asked, p.killed)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running})

	// Gone by the time it would be killed: nothing to stop, and the
	// resume goes on.
	p = &fakeProcesses{then: []engine.ProcessStatus{engine.ProcessOurs, engine.ProcessGone}}
	res, err := e.resumeWithProcesses(id, p, engine.Decisions{KillOrphans: true})
	if err != nil || res.Status != runmodel.RunInterrupted || len(p.killed) != 0 {
		t.Fatalf("res = %+v, %v, killed %v", res, err, p.killed)
	}
}

// A group that cannot be stopped fails the resume and changes nothing.
func TestResumeFailsWhenAnOrphanCannotBeKilled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := crashWithRecordedProcess(t, e)

	p := &fakeProcesses{then: []engine.ProcessStatus{engine.ProcessOurs}, killErr: errors.New("operation not permitted")}
	_, err := e.resumeWithProcesses(id, p, engine.Decisions{KillOrphans: true})
	if err == nil || !strings.Contains(err.Error(), "operation not permitted") || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("err = %v", err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running})
}

// fakeSetup stands for a setup's command: Begin gives the base it is told
// and Run the result, and both record what they were given.
type fakeSetup struct {
	mu       sync.Mutex
	beginErr error
	result   engine.SetupResult
	begun    []engine.SetupCheckout
	ran      []engine.SetupRequest
}

func (s *fakeSetup) Begin(_ context.Context, c engine.SetupCheckout, _ *engine.SetupBase, commit, _ string) (engine.SetupStart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begun = append(s.begun, c)
	if s.beginErr != nil {
		return engine.SetupStart{}, s.beginErr
	}
	return engine.SetupStart{Base: engine.SetupBase{Tree: "basetree", Commit: commit}}, nil
}

func (s *fakeSetup) Run(_ context.Context, r engine.SetupRequest, _ engine.SetupStart) engine.SetupResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ran = append(s.ran, r)
	return s.result
}

// neverRuns is a setup command that fails a test's run if anything
// starts it.
const neverRuns = "  setup: {command: \"exit 1\"}\n"

// The engine prepares a checkout through its SetupCommand: the command in
// the workflow does not run, and what the SetupCommand answers is what
// the journal says of the setup.
func TestSetupThroughItsCommand(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	zero := 0
	fs := &fakeSetup{result: engine.SetupResult{Outcome: engine.SetupOK, ExitCode: &zero, Started: at, Finished: at.Add(time.Second), Tree: "basetree"}}
	eng := e.verifyEngine(nil)
	eng.UseSetupCommand(fs)
	wf := setupWF(t, neverRuns, "  - {id: build, executor: shell, command: \"true\"}\n")
	res, err := eng.RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil || res.Status != runmodel.RunSucceeded || res.Setup != nil {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if len(fs.begun) != 1 || fs.begun[0].Root != w.wt.Root || len(fs.ran) != 1 {
		t.Fatalf("begun %+v, ran %d", fs.begun, len(fs.ran))
	}
	if r := fs.ran[0]; r.RunID != w.id || r.For != workflow.SetupForRun || r.Setup == nil || r.Setup.Command != "exit 1" ||
		!strings.HasPrefix(r.StdoutPath, e.stateDir) {
		t.Fatalf("request = %+v", r)
	}
	recs := e.setups(t, w.id)
	if len(recs) != 1 || !recs[0].OK() || recs[0].BaseTree != "basetree" || recs[0].Tree != "basetree" ||
		recs[0].BaseCommit != w.wt.BaseCommit {
		t.Fatalf("setups = %+v", recs)
	}
}

// A SetupCommand that refuses the checkout, or whose command fails, fails
// the run before any task starts.
func TestSetupCommandFailsTheRun(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	one := 1
	for name, fs := range map[string]*fakeSetup{
		"refused at Begin": {beginErr: errors.New("the checkout cannot be hashed")},
		"command failed": {result: engine.SetupResult{Outcome: engine.SetupFailed, ExitCode: &one, Started: at, Finished: at,
			Error: "exit status 1"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			w := newWTRun(t, e, setupFiles)
			eng := e.verifyEngine(nil)
			eng.UseSetupCommand(fs)
			wf := setupWF(t, neverRuns, "  - {id: build, executor: shell, command: \"true\"}\n")
			res, err := eng.RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
			if err != nil || res.Status != runmodel.RunFailed || res.Setup == nil {
				t.Fatalf("res = %+v, %v", res, err)
			}
			if fs.beginErr != nil && (len(fs.ran) != 0 || !strings.Contains(res.Setup.Error, "cannot be hashed")) {
				t.Fatalf("ran %d, setup = %+v", len(fs.ran), res.Setup)
			}
			if indexOf(e.eventTypes(t, w.id), "build:task.running") >= 0 {
				t.Fatalf("a task ran: %v", e.eventTypes(t, w.id))
			}
		})
	}
}

// fakeRunners gives every Config the same facts.
type fakeRunners struct {
	facts engine.RunnerFacts
	ok    bool
}

func (r fakeRunners) Facts(map[string]string) (engine.RunnerFacts, bool) { return r.facts, r.ok }

// An estimate prices the model its Runners name: the tasks' Configs hold
// no runner definition here, so nothing else could name one.
func TestEstimateFromItsRunners(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		runners engine.Runners
		want    int64
	}{
		"model passed":     {fakeRunners{facts: engine.RunnerFacts{Name: "fake", Model: "gpt-x", ModelPassed: true}, ok: true}, 28580},
		"model not passed": {fakeRunners{facts: engine.RunnerFacts{Name: "fake", Model: "gpt-x"}, ok: true}, 0},
		"unreadable":       {fakeRunners{}, 0},
		"the default":      {nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			w := budgetWF(t, ", "+gptX, "  - {id: a, "+agentTask+"}\n")
			eng := e.verifyEngine(usageAgent(codexUsage))
			if tc.runners != nil {
				eng.UseRunners(tc.runners)
			}
			id := engine.NewRunID(time.Now())
			res, err := eng.Run(context.Background(), id, w, t.TempDir())
			if err != nil || res.Status != runmodel.RunSucceeded {
				t.Fatalf("res = %+v, %v", res, err)
			}
			a := e.attempts(id, "a")[0]
			if tc.want == 0 && a.CostEstimateMicros != nil {
				t.Fatalf("estimate %d, want none", *a.CostEstimateMicros)
			}
			if tc.want != 0 && (a.CostEstimateMicros == nil || *a.CostEstimateMicros != tc.want) {
				t.Fatalf("estimate %v, want %d", a.CostEstimateMicros, tc.want)
			}
		})
	}
}
