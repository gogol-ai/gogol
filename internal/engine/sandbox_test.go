//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The engine asks for a sandbox for agent attempts of a run that has one,
// naming the state directory and the workflow's writable paths, and for
// nothing else: shell tasks and runs without a sandbox get none.
func TestEngineRequestsSandboxForAgentAttempts(t *testing.T) {
	t.Parallel()
	for _, sandboxed := range []bool{true, false} {
		e := newEnv(t)
		var mu sync.Mutex
		got := map[string]*executor.Sandbox{}
		agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
			mu.Lock()
			got[r.TaskID] = r.Sandbox
			mu.Unlock()
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
		})
		w := parseWF(t, "  - {id: a, "+agentTask+"}\n  - {id: s, executor: shell, command: \"true\"}\n")
		w.Sandbox = sandboxed
		w.SandboxWrite = []string{"/var/cache/x"}
		res, err := e.verifyEngine(agent).Run(context.Background(), engine.NewRunID(time.Now()), w, t.TempDir())
		if err != nil || res.Status != runmodel.RunSucceeded {
			t.Fatalf("sandboxed=%v: %v %+v", sandboxed, err, res)
		}
		if !sandboxed {
			if got["a"] != nil {
				t.Errorf("a run without a sandbox asked for one: %+v", got["a"])
			}
			continue
		}
		sb := got["a"]
		if sb == nil || sb.StateDir != e.stateDir || len(sb.Write) != 1 || sb.Write[0] != "/var/cache/x" {
			t.Errorf("agent attempt's sandbox = %+v, want state %s", sb, e.stateDir)
		}
	}
}

// The worker and the reviewer are asked to be kept from the denied paths.
func TestEngineDeniesReadsToWorkerAndReviewer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var mu sync.Mutex
	var got []*executor.Sandbox
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		mu.Lock()
		got = append(got, r.Sandbox)
		mu.Unlock()
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass","reason":"ok"}`}}
	})
	w := parseWF(t, "  - {id: a, "+agentTask+", "+reviewSpec+"}\n")
	w.Sandbox = true
	w.SandboxDenyRead = []string{"~/vault"}
	w.SandboxAllowRead = []string{"~/.aws"}
	res, err := e.verifyEngine(agent).Run(context.Background(), engine.NewRunID(time.Now()), w, gitRepo(t, map[string]string{"a.txt": "a"}))
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("%v %+v", err, res)
	}
	if len(got) != 2 || !got[1].ReadOnlyWorkDir {
		t.Fatalf("requests: %+v", got)
	}
	for i, sb := range got {
		if !slices.Equal(sb.DenyRead, w.DeniedRead()) || !slices.Contains(sb.DenyRead, "~/vault") || slices.Contains(sb.DenyRead, "~/.aws") {
			t.Errorf("agent %d: denied %v", i, sb.DenyRead)
		}
	}
}

// The setting is part of the snapshot, so a resume follows the run.
func TestSandboxIsInTheSnapshot(t *testing.T) {
	t.Parallel()
	w := parseWF(t, "  - {id: s, executor: shell, command: \"true\"}\n")
	w.Sandbox = true
	e := newEnv(t)
	id, res, err := run(t, e, fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }), w)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("%v %+v", err, res)
	}
	rec, err := e.store.GetRun(context.Background(), id)
	if err != nil || !strings.Contains(string(rec.Snapshot), `"sandbox":true`) {
		t.Fatalf("snapshot = %s (%v)", rec.Snapshot, err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(rec.Snapshot, &back); err != nil || !back.Sandbox {
		t.Fatalf("round trip: %v %+v", err, back)
	}
}
