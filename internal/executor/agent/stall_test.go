//go:build unix

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
)

// A stalled attempt is a timeout of class stalled, and nothing is read
// from its partial stream: no session, reply or cost.
func TestStalledAgent(t *testing.T) {
	prog := fakeAgent(t, "cat >/dev/null; echo '"+initLine+"'; exec sleep 60")
	o := executeReq(t, context.Background(), streamRunner(prog)+"progress: output\n", "p", nil, nil, func(r *executor.Request) {
		r.Agent.StallTimeout = 300 * time.Millisecond
		r.KillGrace = 100 * time.Millisecond
	})
	res := o.res
	if res.Outcome != executor.OutcomeTimeout || res.ErrorClass != executor.ClassStalled {
		t.Fatalf("res = %+v", res)
	}
	if res.Agent.SessionID != "" || res.Agent.Reply != "" || res.Agent.CostUSD != nil || o.files[KindReply] != "" {
		t.Errorf("stalled attempt read a reply: %+v", res)
	}
	if res.StallTimeout != 300*time.Millisecond || !strings.Contains(res.Error, "stopped as stalled") {
		t.Errorf("res = %+v", res)
	}
}

// A request for stall detection with a runner that declares no progress
// is refused: its program could be silent until it exits.
func TestStallTimeoutNeedsProgress(t *testing.T) {
	prog := fakeAgent(t, "cat >/dev/null; echo '"+resultLine+"'")
	o := executeReq(t, context.Background(), streamRunner(prog), "p", nil, nil, func(r *executor.Request) {
		r.Agent.StallTimeout = time.Minute
	})
	if o.res.Outcome != executor.OutcomeInfraError || !strings.Contains(o.res.Error, "declares no progress signal") {
		t.Fatalf("res = %+v", o.res)
	}
	// Without a stall timeout the same runner runs as before.
	o = execute(t, context.Background(), streamRunner(prog), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "done" {
		t.Fatalf("res = %+v", o.res)
	}
}

// A working agent that writes events often enough is not stalled.
func TestStreamingAgentIsNotStalled(t *testing.T) {
	prog := fakeAgent(t, "cat >/dev/null; for i in 1 2 3 4 5 6 7 8; do echo '"+userLine+"'; sleep 0.1; done; echo '"+resultLine+"'")
	o := executeReq(t, context.Background(), streamRunner(prog)+"progress: output\n", "p", nil, nil, func(r *executor.Request) {
		r.Agent.StallTimeout = 2 * time.Second
	})
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "done" {
		t.Fatalf("res = %+v", o.res)
	}
}
