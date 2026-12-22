//go:build unix

package procrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
)

// Every return before the start gate is released says that the program did
// not run, although a process group was recorded.
func TestNotStartedBeforeRelease(t *testing.T) {
	for name, c := range map[string]struct {
		started func(cancel context.CancelFunc) func(executor.Process) error
		outcome executor.Outcome
		message string
	}{
		"callback failed": {
			func(context.CancelFunc) func(executor.Process) error {
				return func(executor.Process) error { return errors.New("no room") }
			}, executor.OutcomeInfraError, "record process: no room"},
		"context done after the callback": {
			func(cancel context.CancelFunc) func(executor.Process) error {
				return func(executor.Process) error { cancel(); return nil }
			}, executor.OutcomeCancelled, ""},
		"release not written": {
			func(context.CancelFunc) func(executor.Process) error {
				return func(p executor.Process) error {
					// The gate dies before it is released: nothing reads the
					// release any more.
					_ = syscall.Kill(-p.PGID, syscall.SIGKILL)
					for range 200 {
						if syscall.Kill(-p.PGID, 0) != nil {
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
					time.Sleep(50 * time.Millisecond)
					return nil
				}
			}, executor.OutcomeInfraError, "release start gate"},
	} {
		t.Run(name, func(t *testing.T) {
			req := request(t)
			ran := filepath.Join(req.WorkDir, "ran")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			recorded := 0
			inner := c.started(cancel)
			req.Started = func(p executor.Process) error {
				if p.PGID != 0 {
					recorded++
				}
				return inner(p)
			}
			res := Run(ctx, req, Command{Argv: []string{"touch", ran}})
			if res.Outcome != c.outcome || !strings.Contains(res.Error, c.message) {
				t.Errorf("result = %s %q, want %s %q", res.Outcome, res.Error, c.outcome, c.message)
			}
			if !res.NotStarted {
				t.Error("the result does not say that the program was not started")
			}
			if recorded != 1 {
				t.Errorf("process groups recorded: %d, want 1", recorded)
			}
			time.Sleep(100 * time.Millisecond)
			if _, err := os.Stat(ran); err == nil {
				t.Error("the program ran")
			}
		})
	}
}

// A program that was released is never reported as not started, however it
// ends.
func TestStartedProgramIsNotNotStarted(t *testing.T) {
	for name, argv := range map[string][]string{
		"exit 0":  {"true"},
		"exit 3":  {"sh", "-c", "exit 3"},
		"timeout": {"sleep", "30"},
	} {
		t.Run(name, func(t *testing.T) {
			req := request(t)
			req.Started = func(executor.Process) error { return nil }
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if res := Run(ctx, req, Command{Argv: argv}); res.NotStarted {
				t.Errorf("a program that ran is reported as not started: %+v", res)
			}
		})
	}
}

// The last check before the release: refused there, the program does not
// run although its process group was recorded; allowed, it runs.
func TestBeforeRelease(t *testing.T) {
	for name, refuse := range map[string]bool{"refused": true, "allowed": false} {
		t.Run(name, func(t *testing.T) {
			req := request(t)
			ran := filepath.Join(req.WorkDir, "ran")
			var order []string
			req.Started = func(executor.Process) error { order = append(order, "started"); return nil }
			req.BeforeRelease = func() error {
				order = append(order, "before release")
				if refuse {
					return errors.New("taken back")
				}
				return nil
			}
			res := Run(context.Background(), req, Command{Argv: []string{"touch", ran}})
			if strings.Join(order, ", ") != "started, before release" {
				t.Errorf("order: %v", order)
			}
			_, err := os.Stat(ran)
			if refuse {
				if !res.NotStarted || res.Outcome != executor.OutcomeInfraError || !strings.Contains(res.Error, "not released: taken back") || err == nil {
					t.Errorf("result = %+v, program ran: %t", res, err == nil)
				}
			} else if res.NotStarted || res.Outcome != executor.OutcomeSucceeded || err != nil {
				t.Errorf("result = %+v, program ran: %t", res, err == nil)
			}
		})
	}
}
