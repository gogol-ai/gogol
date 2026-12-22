package engine_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// recordingExec keeps the requests it was given and fails the first
// attempt of each task, so that a second follows with whatever the engine
// tells it of the first. A check passes.
type recordingExec struct {
	mu   sync.Mutex
	reqs []executor.Request
	seen map[string]bool
}

func (r *recordingExec) Execute(_ context.Context, req executor.Request) (executor.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	if key := req.TaskID; !r.seen[key] && req.Config[workflow.ConfigCommand] != "check" {
		r.seen[key] = true
		one := 1
		return executor.Result{Outcome: executor.OutcomeFailed, ExitCode: &one}, nil
	}
	return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}, nil
}

// A request is built for what reads it: the agent part is in the request
// of an attempt of a task with a runner, and in none that a command gets
// (a shell task's attempt, a check), also on a second attempt, when there
// are earlier attempts to tell of.
func TestAgentPartOnlyInAnAgentsRequest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	commands, agent := &recordingExec{}, &recordingExec{}
	eng := newEngine(e.store, map[string]engine.Executor{
		workflow.ExecutorShell: commands,
		workflow.ExecutorAgent: agent,
	}, e.stateDir, nil)
	w := budgetWF(t, "", `
  - {id: s, executor: shell, command: work, max_attempts: 2, retry_delay: 1ms}
  - {id: a, `+agentTask+`, depends_on: [s], max_attempts: 2, retry_delay: 1ms, checks: [{name: c, command: check}]}
`)
	id := engine.NewRunID(time.Now())
	res, err := eng.Run(context.Background(), id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	var tasks, checks int
	for _, r := range commands.reqs {
		if r.Agent != (executor.AgentRequest{}) {
			t.Errorf("task %s, command %q: agent part %+v, want none", r.TaskID, r.Config[workflow.ConfigCommand], r.Agent)
		}
		switch r.Config[workflow.ConfigCommand] {
		case "work":
			tasks++
		case "check":
			checks++
		}
	}
	if tasks != 2 || checks < 1 {
		t.Fatalf("commands ran: %d attempts of the shell task, %d checks", tasks, checks)
	}
	if len(agent.reqs) < 2 {
		t.Fatalf("agent attempts: %d", len(agent.reqs))
	}
	for i, r := range agent.reqs {
		if r.Agent.HomeDir == "" {
			t.Errorf("agent attempt %d: no home directory in its agent part: %+v", i+1, r.Agent)
		}
	}
	if last := agent.reqs[len(agent.reqs)-1]; last.Agent.History == "" {
		t.Errorf("the last agent attempt is told nothing of the earlier ones: %+v", last.Agent)
	}
}
