package notify_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/notify"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// memJournal is a run's journal in memory.
type memJournal struct {
	mu     sync.Mutex
	events []runmodel.EventRecord
	reads  []int // the limit of each EventsAfter
}

func (j *memJournal) add(task, typ string, detail map[string]any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	b, _ := json.Marshal(detail)
	j.events = append(j.events, runmodel.EventRecord{Seq: int64(len(j.events) + 1), RunID: "r", TaskID: task,
		Type: typ, Payload: string(b), At: time.Unix(1700000000, 0)})
}

func (j *memJournal) EventsAfter(_ context.Context, _ string, after int64, limit int) ([]runmodel.EventRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.reads = append(j.reads, limit)
	var out []runmodel.EventRecord
	for _, ev := range j.events {
		if ev.Seq > after && (limit < 1 || len(out) < limit) {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (j *memJournal) AppendRunEvent(_ context.Context, _, typ string, detail map[string]any, _ time.Time) error {
	j.add("", typ, detail)
	return nil
}

// of returns the details of the journal's events of a type.
func (j *memJournal) of(typ string) []map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []map[string]any
	for _, ev := range j.events {
		if ev.Type == typ {
			var p map[string]any
			_ = json.Unmarshal([]byte(ev.Payload), &p)
			out = append(out, p)
		}
	}
	return out
}

// recCommands records the environment of each command and succeeds.
type recCommands struct {
	mu   sync.Mutex
	envs [][]string
}

func (c *recCommands) Run(_ context.Context, _ workflow.Check, req executor.Request) executor.Result {
	c.mu.Lock()
	c.envs = append(c.envs, req.Environ)
	c.mu.Unlock()
	code := 0
	return executor.Result{Outcome: executor.OutcomeSucceeded, ExitCode: &code}
}

func envOf(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

type fixedClock struct{}

func (fixedClock) Now() time.Time { return time.Unix(1700000000, 0) }

func config(j *memJournal, c *recCommands, batch int) notify.Config {
	return notify.Config{Journal: j, Commands: c, Environ: func() []string { return nil }, StateDir: "/state",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Clock: fixedClock{}, Batch: batch}
}

func runWorkflow(on ...string) *workflow.Workflow {
	return &workflow.Workflow{Name: "w", Tasks: []workflow.Task{{ID: "a"}, {ID: "b"}},
		Notify: &workflow.Notify{Command: "true", On: on, Timeout: 5 * time.Second}}
}

// A run that ends in the setup of its own worktree, with no task failed, is
// notified with the setup's class as its reason; one whose setup succeeded
// and whose tasks are failed names them.
func TestRunReasonSetupFailed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		setup  string
		failed bool
		reason string
	}{
		"setup failed":       {setup: "failed", reason: string(executor.ClassSetupFailed)},
		"setup ok":           {setup: "ok", reason: ""},
		"task failed":        {setup: "failed", failed: true, reason: "failed: a"},
		"setup ok, a failed": {setup: "ok", failed: true, reason: "failed: a"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, c := &memJournal{}, &recCommands{}
			j.add("", "run.created", nil)
			j.add("", runmodel.EventSetupFinished, map[string]any{"result": tc.setup})
			if tc.failed {
				j.add("a", "task.failed", map[string]any{"from": "running", "to": "failed"})
			}
			j.add("", "run.failed", nil)
			notify.Start(config(j, c, 0), "r", "/work", runWorkflow("run.failed"))()
			if len(c.envs) != 1 {
				t.Fatalf("%d notifications, want 1", len(c.envs))
			}
			env := c.envs[0]
			if got := envOf(env, "GOGOL_REASON"); got != tc.reason {
				t.Errorf("GOGOL_REASON %q, want %q", got, tc.reason)
			}
			if envOf(env, "GOGOL_SUBJECT") != workflow.NotifyRun || envOf(env, "GOGOL_STATE") != "failed" ||
				envOf(env, "GOGOL_PREVIOUS_STATE") != "running" || envOf(env, "GOGOL_WORKFLOW") != "w" {
				t.Errorf("environment: %q", env)
			}
		})
	}
}

// The notifier reads the journal in batches of Config.Batch, and records a
// start and a result for each notification.
func TestBatchAndRecords(t *testing.T) {
	t.Parallel()
	j, c := &memJournal{}, &recCommands{}
	j.add("", "run.created", nil)
	for range 3 {
		j.add("a", "task.state", map[string]any{"from": "pending", "to": "running"})
	}
	j.add("b", "task.failed", map[string]any{"to": "failed", "outcome": "failed", "exit_code": 3})
	notify.Start(config(j, c, 2), "r", "/work", runWorkflow("task.failed"))()
	if len(c.envs) != 1 || envOf(c.envs[0], "GOGOL_REASON") != "failed (exit 3)" {
		t.Fatalf("notifications: %q", c.envs)
	}
	j.mu.Lock()
	reads := slices.Clone(j.reads)
	j.mu.Unlock()
	if len(reads) == 0 || slices.ContainsFunc(reads, func(n int) bool { return n != 2 }) {
		t.Errorf("reads %v, want batches of 2", reads)
	}
	started, finished := j.of(runmodel.EventNotifyStarted), j.of(runmodel.EventNotifyFinished)
	if len(started) != 1 || started[0]["event"] != float64(5) || started[0]["task"] != "b" {
		t.Errorf("started %v", started)
	}
	if len(finished) != 1 || finished[0]["result"] != notify.ResultOK || finished[0]["stdout"] != "runs/r/logs/notify.5.stdout.log" {
		t.Errorf("finished %v", finished)
	}
}

// A workflow without execution.notify starts no notifier.
func TestStartWithoutNotify(t *testing.T) {
	t.Parallel()
	j := &memJournal{}
	notify.Start(config(j, &recCommands{}, 0), "r", "/work", &workflow.Workflow{})()
	if len(j.reads) != 0 {
		t.Errorf("journal read %d times", len(j.reads))
	}
}
