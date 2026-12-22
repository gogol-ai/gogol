//go:build unix

package engine_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

const followTask = agentTask + ", followup_prompt: fix.md"

// sessionAgent is a fake agent that reports session "s<attempt>" (none
// when noSession) and records what each attempt was asked to continue.
type sessionAgent struct {
	mu        sync.Mutex
	reqs      []executor.Request
	reply     func(r executor.Request) executor.Result
	noSession bool
}

func (a *sessionAgent) Execute(_ context.Context, r executor.Request) (executor.Result, error) {
	a.mu.Lock()
	a.reqs = append(a.reqs, r)
	a.mu.Unlock()
	res := executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	if a.reply != nil {
		res = a.reply(r)
	}
	if !a.noSession {
		res.Agent.SessionID = fmt.Sprintf("s%d", r.Attempt)
	}
	return res, nil
}

func (a *sessionAgent) continued() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, r := range a.reqs {
		out = append(out, r.Agent.ContinueSession)
	}
	return out
}

func sameStrings(a, b []string) bool {
	return strings.Join(a, ",") == strings.Join(b, ",")
}

// Iteration 2 continues the session of iteration 1 and gets why its check
// failed; iteration 1 starts afresh. The stored attempts say so.
func TestContinueSecondIteration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+followTask+`, max_iterations: 3, checks: [{name: tests, command: 'echo "FAIL TestParse in $GOGOL_ITERATION"; test "$GOGOL_ITERATION" -ge 2'}]}
`)
	agent := &sessionAgent{}
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if got := agent.continued(); !sameStrings(got, []string{"", "s1"}) {
		t.Fatalf("continued = %q", got)
	}
	fb := agent.reqs[1].Agent.Feedback
	for _, want := range []string{"why iteration 1 did not pass (attempt 1)", "check tests: failed (exit code 1)",
		"FAIL TestParse in 1", "verdict: pass", "--- end of gogol block ---"} {
		if !strings.Contains(fb, want) {
			t.Errorf("feedback lacks %q:\n%s", want, fb)
		}
	}
	if agent.reqs[0].Agent.Feedback != "" {
		t.Errorf("iteration 1 got feedback %q", agent.reqs[0].Agent.Feedback)
	}
	atts := e.attempts(id, "a")
	if atts[0].ContinuedSession != "" || atts[1].ContinuedSession != "s1" {
		t.Errorf("stored continued sessions: %q, %q", atts[0].ContinuedSession, atts[1].ContinuedSession)
	}
}

// Without a follow-up prompt a loop never continues sessions.
func TestNoFollowupStartsAfresh(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_iterations: 3, checks: [{name: t, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`)
	agent := &sessionAgent{}
	e.runVerify(t, agent, w)
	if got := agent.continued(); !sameStrings(got, []string{"", ""}) {
		t.Fatalf("continued = %q", got)
	}
}

// Every attempt of iteration 2 continues iteration 1's session, also after
// a transient failure of the first one.
func TestContinueTransientRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+followTask+`, max_iterations: 3, max_attempts: 2, checks: [{name: t, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`)
	agent := &sessionAgent{reply: func(r executor.Request) executor.Result {
		if r.Attempt == 2 {
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	}}
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded || !sameInts(iterations(e.attempts(id, "a")), []int{1, 2, 2}) {
		t.Fatalf("res = %+v, iterations %v", res, iterations(e.attempts(id, "a")))
	}
	if got := agent.continued(); !sameStrings(got, []string{"", "s1", "s1"}) {
		t.Fatalf("continued = %q", got)
	}
	if agent.reqs[1].Agent.Feedback != agent.reqs[2].Agent.Feedback {
		t.Error("attempts of one iteration got different feedback")
	}
}

// An operator retry after exhausted iterations continues the last one.
func TestContinueOperatorRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+followTask+`, max_iterations: 3, checks: [{name: never, command: "false"}]}
`)
	agent := &sessionAgent{}
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	if _, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if got := agent.continued(); !sameStrings(got, []string{"", "s1", "s2", "s3"}) {
		t.Fatalf("continued = %q", got)
	}
}

// A retry_safe task interrupted in iteration 3 continues iteration 2's
// session again after a resume.
func TestContinueAfterCrash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+followTask+`, retry_safe: true, max_attempts: 2, max_iterations: 5, checks: [{name: fourth, command: 'test "$GOGOL_ITERATION" -ge 4'}]}
`)
	var crashed atomic.Bool
	agent := &sessionAgent{reply: func(r executor.Request) executor.Result {
		if r.Iteration == 3 && !crashed.Swap(true) {
			e.store.set(func(runmodel.Transition) bool { return true })
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	}}
	id := engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(agent).Run(context.Background(), id, w, t.TempDir()); err == nil {
		t.Fatal("expected an orchestration error")
	}
	e.store.set(nil)
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := iterations(e.attempts(id, "a")); !sameInts(got, []int{1, 2, 3, 3, 4}) {
		t.Fatalf("iterations = %v", got)
	}
	if got := agent.continued(); !sameStrings(got, []string{"", "s1", "s2", "s2", "s4"}) {
		t.Fatalf("continued = %q", got)
	}
}

// Without a session id from the previous iteration the attempt starts
// afresh.
func TestContinueWithoutSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+followTask+`, max_iterations: 3, checks: [{name: t, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`)
	agent := &sessionAgent{noSession: true}
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if got := agent.continued(); !sameStrings(got, []string{"", ""}) || agent.reqs[1].Iteration != 2 {
		t.Fatalf("continued = %q", got)
	}
	if e.attempts(id, "a")[1].ContinuedSession != "" {
		t.Error("stored a continued session")
	}
}
