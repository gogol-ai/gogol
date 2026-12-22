//go:build unix

package procrun

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/proc"
)

// stopOn sends stop on c the first time the program prints a line
// containing marker, as the agent executor's meter does from the sink.
type stopOn struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	marker string
	c      chan executor.SpendStop
	stop   executor.SpendStop
	sent   bool
}

func (s *stopOn) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Write(p)
	if !s.sent && strings.Contains(s.buf.String(), s.marker) {
		s.sent = true
		select {
		case s.c <- s.stop:
		default:
		}
	}
	return len(p), nil
}

var taskStop = executor.SpendStop{Limit: executor.SpendLimitTask, LimitMicros: 2_000_000, EstimateMicros: 2_030_000}

// A stop request stops the group: SIGTERM, and SIGKILL after the grace for
// a program that ignores it. The attempt fails with class budget.
func TestStopRequestStopsProgram(t *testing.T) {
	req := request(t)
	req.KillGrace = 300 * time.Millisecond
	var pgid int
	req.Started = func(p executor.Process) error { pgid = p.PGID; return nil }
	sink := &stopOn{marker: "spend", c: make(chan executor.SpendStop, 1), stop: taskStop}
	start := time.Now()
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "trap '' TERM; echo spend; sleep 60"},
		StdoutSink: sink, Stop: sink.c})
	if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassBudget || res.ExitCode != nil {
		t.Fatalf("res = %+v", res)
	}
	if res.Agent.SpendStop == nil || *res.Agent.SpendStop != taskStop {
		t.Fatalf("spend stop = %+v", res.Agent.SpendStop)
	}
	if d := time.Since(start); d < req.KillGrace || d > 20*time.Second {
		t.Errorf("took %v: the program ignores SIGTERM, so SIGKILL comes after the grace", d)
	}
	if !strings.Contains(res.Error, "stopped by gogol: its live estimate 2.03 passed its max_budget_usd 2.00") {
		t.Errorf("error = %q", res.Error)
	}
	errOut, _ := os.ReadFile(req.StderrPath)
	if !strings.Contains(string(errOut), "gogol: stopped by gogol") {
		t.Errorf("stderr %q", errOut)
	}
	if proc.GroupAlive(pgid) {
		t.Error("process group still alive")
	}
}

// A program that has exited when the stop is decided keeps its exit
// status, and no stop is recorded.
func TestStopAfterExitKeepsStatus(t *testing.T) {
	req := request(t)
	// The leader exits 3 at once; a background job it left holds stdout and
	// prints the marker later, when the leader is gone.
	sink := &stopOn{marker: "late", c: make(chan executor.SpendStop, 1), stop: taskStop}
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "(sleep 0.3; echo late; sleep 0.3) & exit 3"},
		StdoutSink: sink, Stop: sink.c})
	if res.Outcome != executor.OutcomeFailed || res.ExitCode == nil || *res.ExitCode != 3 || res.Agent.SpendStop != nil || res.ErrorClass != "" {
		t.Fatalf("res = %+v", res)
	}
	// A request after the program ended is ignored.
	c := make(chan executor.SpendStop, 1)
	res = Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "echo done"}, Stop: c})
	c <- taskStop
	if res.Outcome != executor.OutcomeSucceeded || res.Agent.SpendStop != nil {
		t.Fatalf("res = %+v", res)
	}
}

// A timeout seen in the same round as a stop wins.
func TestTimeoutBeforeStop(t *testing.T) {
	req := request(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	c := make(chan executor.SpendStop, 1)
	go func() {
		<-ctx.Done()
		c <- taskStop
	}()
	res := Run(ctx, req, Command{Argv: []string{"sh", "-c", "sleep 60"}, Stop: c})
	if res.Outcome != executor.OutcomeTimeout || res.Agent.SpendStop != nil || res.ErrorClass != "" {
		t.Fatalf("res = %+v", res)
	}
}

// haltOn sends reason on c the first time the program prints marker, as
// the agent executor does for a forbidden tool.
type haltOn struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	marker string
	c      chan string
	sent   bool
}

func (h *haltOn) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.buf.Write(p)
	if !h.sent && strings.Contains(h.buf.String(), h.marker) {
		h.sent = true
		h.c <- "the agent called exit_plan_mode"
	}
	return len(p), nil
}

// A halt request stops the group at once, SIGKILL after the grace for a
// program that ignores SIGTERM; the attempt fails with class fatal and
// the reason.
func TestHaltStopsProgram(t *testing.T) {
	req := request(t)
	req.KillGrace = 300 * time.Millisecond
	var pgid int
	req.Started = func(p executor.Process) error { pgid = p.PGID; return nil }
	sink := &haltOn{marker: "forbidden", c: make(chan string, 1)}
	start := time.Now()
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "trap '' TERM; echo forbidden; sleep 60"},
		StdoutSink: sink, Halt: sink.c})
	if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassFatal || res.ExitCode != nil ||
		res.Error != "the agent called exit_plan_mode" || res.Agent.SpendStop != nil {
		t.Fatalf("res = %+v", res)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("took %v", d)
	}
	if proc.GroupAlive(pgid) {
		t.Error("process group still alive")
	}
}

// A program that has exited when the halt is handled keeps its status.
func TestHaltAfterExitKeepsStatus(t *testing.T) {
	req := request(t)
	sink := &haltOn{marker: "late", c: make(chan string, 1)}
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "(sleep 0.3; echo late; sleep 0.3) & exit 3"},
		StdoutSink: sink, Halt: sink.c})
	if res.Outcome != executor.OutcomeFailed || res.ExitCode == nil || *res.ExitCode != 3 || res.ErrorClass != "" {
		t.Fatalf("res = %+v", res)
	}
}
