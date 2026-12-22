//go:build unix

package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

const reviewerLoop = `
  - id: review
    executor: agent
    runner: fake
    prompt: p.md
    followup_prompt: fix.md
    max_iterations: 3
    outputs:
      result:
        schema:
          type: object
          required: [approved, issues]
          properties:
            approved: {type: boolean}
            issues: {type: array, items: {type: object, required: [file]}}
  - id: use
    executor: shell
    depends_on: [review]
    inputs: {review: review.result}
    command: 'cat "$GOGOL_INPUT_REVIEW" > got.json'
`

// A looping reviewer whose first result does not match: iteration 1 fails
// with schema_unmet and its record, iteration 2 continues the session with
// the violations, passes, and its result alone reaches the consumer.
func TestResultMismatchLoop(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, reviewerLoop)
	agent := &sessionAgent{reply: func(r executor.Request) executor.Result {
		reply := `{"verdict":"pass","result":{"approved":"yes","issues":[{"line":3}]}}`
		if r.Iteration >= 2 {
			reply = `{"verdict":"pass","result":{"approved":true,"issues":[{"file":"a.go"}]}}`
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}}
	id, res, dir := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	atts := e.attempts(id, "review")
	if len(atts) != 2 || atts[0].ErrorClass != executor.ClassSchemaUnmet || atts[1].Iteration != 2 {
		t.Fatalf("attempts = %+v", atts)
	}
	rc := atts[0].ResultCheck
	if rc == nil || rc.Kind != runmodel.ResultMismatch || len(rc.Violations) != 2 ||
		rc.Violations[0].Path != "$.approved" || rc.Violations[1].Path != "$.issues[0].file" {
		t.Fatalf("record = %+v", rc)
	}
	if got := agent.continued(); !sameStrings(got, []string{"", "s1"}) {
		t.Fatalf("continued = %q", got)
	}
	fb := agent.reqs[1].Agent.Feedback
	for _, want := range []string{"result: mismatch: the result does not match its schema (2 violations)\n",
		"  $.approved: expected boolean, got string\n", "  $.issues[0].file: required property is missing\n",
		"checks: not run (the result check failed)\n"} {
		if !strings.Contains(fb, want) {
			t.Errorf("feedback lacks %q:\n%s", want, fb)
		}
	}
	// Only iteration 2's result is stored and delivered.
	if outs := e.outputs(atts[0].ID); len(outs) != 0 {
		t.Errorf("iteration 1 stored outputs: %v", outs)
	}
	if r := e.outputs(atts[1].ID)["result"]; r.JSON != `{"approved":true,"issues":[{"file":"a.go"}]}` {
		t.Errorf("stored result = %+v", r)
	}
	got, err := os.ReadFile(filepath.Join(dir, "got.json"))
	if err != nil || strings.TrimSpace(string(got)) != `{"approved":true,"issues":[{"file":"a.go"}]}` {
		t.Errorf("consumer received %q, %v", got, err)
	}
}

// A reply cannot claim schema_unmet: only gogol's check sets it.
func TestReplyCannotClaimSchemaUnmet(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`}
`)
	agent := &sessionAgent{reply: func(executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass","class":"schema_unmet","error_class":"schema_unmet"}`}}
	}}
	id, res, _ := e.runVerify(t, agent, w)
	if a := e.attempts(id, "a")[0]; res.Status != runmodel.RunSucceeded || a.ErrorClass != "" || a.ResultCheck != nil {
		t.Fatalf("res %+v attempt %+v", res, a)
	}
}

// The record survives an interruption: after a resume, iteration 2 still
// receives the violations recorded before it.
func TestResultCheckSurvivesRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, strings.Replace(reviewerLoop, "    max_iterations: 3\n", "    max_iterations: 3\n    retry_safe: true\n    max_attempts: 2\n", 1))
	var crashed atomic.Bool
	agent := &sessionAgent{reply: func(r executor.Request) executor.Result {
		if r.Iteration == 2 && !crashed.Swap(true) {
			e.store.set(func(runmodel.Transition) bool { return true })
		}
		reply := `{"verdict":"pass","result":{"approved":"yes","issues":[]}}`
		if r.Iteration >= 2 {
			reply = `{"verdict":"pass","result":{"approved":true,"issues":[]}}`
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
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
	last := agent.reqs[len(agent.reqs)-1]
	if last.Iteration != 2 || last.Agent.ContinueSession != "s1" || !strings.Contains(last.Agent.Feedback, "  $.approved: expected boolean, got string\n") {
		t.Fatalf("after resume: iteration %d session %q feedback:\n%s", last.Iteration, last.Agent.ContinueSession, last.Agent.Feedback)
	}
}
