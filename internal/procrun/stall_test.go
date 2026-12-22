//go:build unix

package procrun

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/proc"
)

// The stall tests use short stall timeouts against programs that either
// write far more often than that or sleep far longer, so that a slow or
// loaded machine changes nothing but the run time.

func TestStalledProgramIsStopped(t *testing.T) {
	req := request(t)
	req.KillGrace = 200 * time.Millisecond
	var pgid int
	req.Started = func(p executor.Process) error { pgid = p.PGID; return nil }
	start := time.Now()
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "echo first; exec sleep 60"}, StallTimeout: 300 * time.Millisecond})
	if res.Outcome != executor.OutcomeTimeout || res.ErrorClass != executor.ClassStalled {
		t.Fatalf("res = %+v", res)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("took %v", d)
	}
	if res.StallTimeout != 300*time.Millisecond || res.Silence < 300*time.Millisecond {
		t.Errorf("stall_timeout %s, silence %s", res.StallTimeout, res.Silence)
	}
	if !strings.Contains(res.Error, "stopped as stalled (stall_timeout 300ms)") {
		t.Errorf("error = %q", res.Error)
	}
	out, _ := os.ReadFile(req.StdoutPath)
	errOut, _ := os.ReadFile(req.StderrPath)
	if string(out) != "first\n" || !strings.Contains(string(errOut), "gogol: no output for ") {
		t.Errorf("stdout %q, stderr %q", out, errOut)
	}
	if proc.GroupAlive(pgid) {
		t.Error("process group still alive")
	}
}

// Every write restarts the silence, also writes beyond the log cap and
// writes to stderr.
func TestOutputKeepsProgramAlive(t *testing.T) {
	for name, script := range map[string]string{
		"stdout beyond the cap": "i=0; while [ $i -lt 30 ]; do echo 0123456789; sleep 0.05; i=$((i+1)); done",
		"stderr":                "i=0; while [ $i -lt 30 ]; do echo x >&2; sleep 0.05; i=$((i+1)); done",
	} {
		t.Run(name, func(t *testing.T) {
			req := request(t)
			res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", script}, MaxLogBytes: 16, StallTimeout: time.Second})
			if res.Outcome != executor.OutcomeSucceeded || res.ErrorClass != "" {
				t.Fatalf("res = %+v", res)
			}
		})
	}
}

// Time spent before the program is released does not count.
func TestStallClockStartsAtRelease(t *testing.T) {
	req := request(t)
	req.Started = func(executor.Process) error { time.Sleep(time.Second); return nil }
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "sleep 0.1; echo done"}, StallTimeout: 800 * time.Millisecond})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", res)
	}
}

func TestStalledProgramTermination(t *testing.T) {
	t.Run("traps SIGTERM", func(t *testing.T) {
		req := request(t)
		req.KillGrace = 30 * time.Second
		start := time.Now()
		res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "trap 'echo bye; exit 0' TERM; echo hi; sleep 60 & wait"}, StallTimeout: 300 * time.Millisecond})
		if res.Outcome != executor.OutcomeTimeout || res.ErrorClass != executor.ClassStalled {
			t.Fatalf("res = %+v", res)
		}
		if d := time.Since(start); d > 15*time.Second {
			t.Errorf("waited for the grace: %v", d)
		}
		if out, _ := os.ReadFile(req.StdoutPath); !strings.Contains(string(out), "bye") {
			t.Errorf("handler did not run: %q", out)
		}
	})
	t.Run("ignores SIGTERM", func(t *testing.T) {
		req := request(t)
		req.KillGrace = 300 * time.Millisecond
		var pgid int
		req.Started = func(p executor.Process) error { pgid = p.PGID; return nil }
		start := time.Now()
		res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "trap '' TERM; echo hi; sleep 60"}, StallTimeout: 300 * time.Millisecond})
		if res.Outcome != executor.OutcomeTimeout || res.ErrorClass != executor.ClassStalled {
			t.Fatalf("res = %+v", res)
		}
		if d := time.Since(start); d < 600*time.Millisecond {
			t.Errorf("killed before the grace: %v", d)
		}
		if proc.GroupAlive(pgid) {
			t.Error("process group still alive")
		}
	})
}

// A program that exited is not stalled, even while a process it left
// behind holds its output open: its exit status decides.
func TestExitedProgramIsNotStalled(t *testing.T) {
	req := request(t)
	req.KillGrace = 100 * time.Millisecond
	var pgid int
	req.Started = func(p executor.Process) error { pgid = p.PGID; return nil }
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "sleep 30 & exit 3"}, StallTimeout: 300 * time.Millisecond})
	if res.Outcome != executor.OutcomeFailed || res.ErrorClass != "" || res.ExitCode == nil || *res.ExitCode != 3 {
		t.Fatalf("res = %+v", res)
	}
	if proc.GroupAlive(pgid) {
		t.Error("leftovers still running")
	}
}

// A deadline before the stall timeout is a plain timeout; cancellation is
// cancellation.
func TestDeadlineAndCancellationBeforeStall(t *testing.T) {
	req := request(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	res := Run(ctx, req, Command{Argv: []string{"sleep", "60"}, StallTimeout: 30 * time.Second})
	if res.Outcome != executor.OutcomeTimeout || res.ErrorClass != "" {
		t.Fatalf("deadline: %+v", res)
	}
	req = request(t)
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	res = Run(ctx, req, Command{Argv: []string{"sleep", "60"}, StallTimeout: 30 * time.Second})
	if res.Outcome != executor.OutcomeCancelled || res.ErrorClass != "" {
		t.Fatalf("cancel: %+v", res)
	}
}

// When a cancellation arrives as the stall is noticed, the cancellation
// wins.
func TestCancellationWinsOverStall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stallNoticed = cancel
	defer func() { stallNoticed = func() {} }()
	res := Run(ctx, request(t), Command{Argv: []string{"sleep", "60"}, StallTimeout: 300 * time.Millisecond})
	if res.Outcome != executor.OutcomeCancelled || res.ErrorClass != "" {
		t.Fatalf("res = %+v", res)
	}
}

func TestNoStallTimeoutMeansNoWatchdog(t *testing.T) {
	req := request(t)
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "sleep 0.5"}})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", res)
	}
}
