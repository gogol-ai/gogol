//go:build unix

package engine_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The operator's decisions reach later attempts.

const blockHead = "--- gogol: operator decisions for this task ---\nThe operator of this run decided the assumptions earlier attempts of this task reported.\n"
const blockEnd = "--- end of operator decisions ---\n"

// reports is an agent whose attempt n passes with the assumptions of
// byAttempt[n] (none when absent).
func reports(byAttempt map[int][]string) *sessionAgent {
	return &sessionAgent{reply: func(r executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith(byAttempt[r.Attempt]...)}}
	}}
}

// A fresh session gets the whole block after one round and after two, and
// the earlier-attempts block says how each attempt's assumptions fared.
func TestDecisionsReachAFreshSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	agent := reports(map[int][]string{1: {"Store timestamps\nin UTC", "Return 200 with an empty list"}, 2: {"Page size is 50"}})
	id, _ := runIn(t, e, e.verifyEngine(agent), parseWF(t, "\n  - {id: api, "+underApproval+"}\n"), dir)
	if agent.reqs[0].Agent.Decisions != "" {
		t.Fatalf("first attempt has a decisions block:\n%s", agent.reqs[0].Agent.Decisions)
	}
	if _, err := e.resume(t, agent, id, files(file("api", 1, "a1.1", "a1.2=Return 404 when\nnothing matches"))); err != nil {
		t.Fatal(err)
	}
	one := "accepted a1.1: Store timestamps in UTC\nrejected a1.2: Return 200 with an empty list\n  answer: Return 404 when nothing matches\n"
	r := agent.reqs[1]
	if r.Agent.Decisions != blockHead+one+blockEnd || r.Agent.ContinueSession != "" || r.Attempt != 2 || r.Iteration != 1 {
		t.Fatalf("attempt 2: session %q, block:\n%s", r.Agent.ContinueSession, r.Agent.Decisions)
	}
	if !strings.Contains(r.Agent.History, "## attempt 1 (iteration 1): succeeded\n") || !strings.Contains(r.Agent.History, "\nassumptions: a1.1 accepted, a1.2 rejected\n") {
		t.Fatalf("history:\n%s", r.Agent.History)
	}
	if strings.Contains(r.Agent.History, "Return 404") {
		t.Fatalf("the history repeats the decisions:\n%s", r.Agent.History)
	}

	// A retry leaves the second round undecided; the block is unchanged
	// and the history says so.
	res, err := e.resume(t, agent, id, engine.Decisions{Retry: []string{"api"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	r = agent.reqs[2]
	if r.Agent.Decisions != blockHead+one+blockEnd || !strings.Contains(r.Agent.History, "\nassumptions: a2.1 not decided\n") {
		t.Fatalf("attempt 3: block:\n%s\nhistory:\n%s", r.Agent.Decisions, r.Agent.History)
	}
}

func TestDecisionsAfterTwoRounds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	agent := reports(map[int][]string{1: {"Store timestamps in UTC"}, 2: {"Page size is 50"}})
	id, _ := runIn(t, e, e.verifyEngine(agent), parseWF(t, "\n  - {id: api, "+underApproval+"}\n"), dir)
	if _, err := e.resume(t, agent, id, files(file("api", 1, "a1.1=Use local time"))); err != nil {
		t.Fatal(err)
	}
	res, err := e.resume(t, agent, id, files(file("api", 2, "a2.1=Page size is 100")))
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	want := blockHead + "rejected a1.1: Store timestamps in UTC\n  answer: Use local time\n" +
		"rejected a2.1: Page size is 50\n  answer: Page size is 100\n" + blockEnd
	if got := agent.reqs[2].Agent.Decisions; got != want {
		t.Fatalf("attempt 3 block:\n%s", got)
	}
}

// A continued session gets the block too, with the session and the
// feedback the rules of an operator-granted attempt name: the attempt a
// rejection grants in iteration 2 continues the session of iteration 1.
func TestDecisionsReachAContinuedSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	if err := os.WriteFile(filepath.Join(dir, "fix.md"), []byte("Fix what failed."), 0o644); err != nil {
		t.Fatal(err)
	}
	agent := &sessionAgent{}
	agent.reply = func(r executor.Request) executor.Result {
		switch r.Attempt {
		case 1:
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith()}}
		case 2:
			writeIn(t, dir, "done", "x")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith("Store timestamps in UTC")}}
		case 3:
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith("Page size is 50")}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith()}}
	}
	w := parseWF(t, "\n  - {id: api, "+underApproval+", followup_prompt: fix.md, max_iterations: 3, checks: [{name: done, command: test -e done}]}\n")
	id, res := runIn(t, e, e.verifyEngine(agent), w, dir)
	if res.Status != runmodel.RunNeedsHuman || e.rowStates(id, "api") != "a2.1:open" {
		t.Fatalf("res = %+v rows %s", res, e.rowStates(id, "api"))
	}
	if r := agent.reqs[1]; r.Agent.ContinueSession != "s1" || r.Agent.Decisions != "" {
		t.Fatalf("iteration 2: session %q block %q", r.Agent.ContinueSession, r.Agent.Decisions)
	}
	if _, err := e.resume(t, agent, id, files(file("api", 2, "a2.1=Use local time"))); err != nil {
		t.Fatal(err)
	}
	one := "rejected a2.1: Store timestamps in UTC\n  answer: Use local time\n"
	r := agent.reqs[2]
	if r.Attempt != 3 || r.Iteration != 2 || r.Agent.ContinueSession != "s1" || !strings.HasPrefix(r.Agent.Feedback, "--- gogol: why iteration 1 did not pass (attempt 1) ---\n") ||
		r.Agent.Decisions != blockHead+one+blockEnd || r.Agent.History != "" {
		t.Fatalf("attempt 3: iteration %d session %q feedback %q block:\n%s", r.Iteration, r.Agent.ContinueSession, r.Agent.Feedback, r.Agent.Decisions)
	}
	res, err := e.resume(t, agent, id, files(file("api", 3, "a3.1=Page size is 100")))
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	r = agent.reqs[3]
	if r.Iteration != 2 || r.Agent.ContinueSession != "s1" ||
		r.Agent.Decisions != blockHead+one+"rejected a3.1: Page size is 50\n  answer: Page size is 100\n"+blockEnd {
		t.Fatalf("attempt 4: session %q block:\n%s", r.Agent.ContinueSession, r.Agent.Decisions)
	}
}

// The oldest attempts are cut from the earlier-attempts block; the
// decisions block still holds every decision.
func TestDecisionsOutliveTheHistoryCut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	const decided, rounds = 2, 40
	long := strings.Repeat("r", 600)
	agent := &sessionAgent{reply: func(r executor.Request) executor.Result {
		if r.Attempt <= decided {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith(fmt.Sprintf("decision %d", r.Attempt))}}
		}
		// Later attempts fail, at length, and are retried.
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: fmt.Sprintf(`{"verdict":"fail","reason":%q}`, long)}}
	}}
	id, _ := runIn(t, e, e.verifyEngine(agent), parseWF(t, "\n  - {id: api, "+underApproval+"}\n"), dir)
	for n := 1; n <= decided; n++ {
		if _, err := e.resume(t, agent, id, files(file("api", n, fmt.Sprintf("a%d.1=answer %d", n, n)))); err != nil {
			t.Fatalf("round %d: %v", n, err)
		}
	}
	for n := decided + 1; n < rounds; n++ {
		if _, err := e.resume(t, agent, id, engine.Decisions{Retry: []string{"api"}}); err != nil {
			t.Fatalf("round %d: %v", n, err)
		}
	}
	r := agent.reqs[len(agent.reqs)-1]
	if r.Attempt != rounds || !strings.Contains(r.Agent.History, "older attempts left out") || strings.Contains(r.Agent.History, "## attempt 1 (") ||
		strings.Contains(r.Agent.History, "a1.1") || len(r.Agent.History) > engine.MaxHistoryBytes {
		t.Fatalf("attempt %d: the history was not cut (%d bytes)\n%s", r.Attempt, len(r.Agent.History), r.Agent.History[:900])
	}
	want := blockHead + "rejected a1.1: decision 1\n  answer: answer 1\nrejected a2.1: decision 2\n  answer: answer 2\n" + blockEnd
	if r.Agent.Decisions != want {
		t.Fatalf("block:\n%s", r.Agent.Decisions)
	}
}

// The reviewer of a later attempt is given every recorded decision, in a
// block raised by their size.
func TestReviewBlockStatesRecordedDecisions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := repo(t)
	agent := &reviewAgent{review: reviewReply(passWith())}
	n := 0
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		n++
		if n == 1 {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith("Store timestamps in UTC", "Return 200 with an empty list")}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: passWith("Page size is 50")}}
	}
	id, _ := runIn(t, e, e.verifyEngine(agent), parseWF(t, "\n  - {id: api, "+underApproval+", "+reviewSpec+"}\n"), dir)
	if _, err := e.resume(t, agent, id, files(file("api", 1, "a1.1", "a1.2=Return 404 when nothing matches"))); err != nil {
		t.Fatal(err)
	}
	block := agent.reviews[len(agent.reviews)-1].Agent.Review
	want := `## assumptions the worker reported in this attempt
a2.1: Page size is 50
  reason: the specification is silent
  impact: API
## operator decisions recorded for this task
accepted a1.1: Store timestamps in UTC
rejected a1.2: Return 200 with an empty list
  answer: Return 404 when nothing matches
`
	if !strings.Contains(block, want) {
		t.Fatalf("review block:\n%s", block)
	}
}
