//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// status and logs of rate-limit waits and failures, with a fixed
// clock and time zone.
func TestRateLimitStatusAndLogs(t *testing.T) {
	zone := time.FixedZone("Z+2", 2*3600)
	today := time.Date(2026, 12, 11, 15, 0, 0, 0, zone)
	saved := now
	now = func() time.Time { return today }
	t.Cleanup(func() { now = saved })

	ctx := context.Background()
	dir := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w, err := workflowfile.Parse(strings.NewReader(`version: v1
name: limits
tasks:
  - {id: waits, executor: agent, runner: claude, prompt: p.md}
  - {id: retries, executor: agent, runner: claude, prompt: p.md, max_attempts: 2, retry_delay: 1m}
  - {id: beyond, executor: agent, runner: claude, prompt: p.md}
  - {id: none, executor: agent, runner: claude, prompt: p.md}
`))
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := json.Marshal(w)
	const id = "20261211-150000-abcdef"
	if err := db.CreateRun(ctx, runmodel.NewRun{ID: id, Name: "limits", WorkDir: dir, Snapshot: snap, SHA256: "x",
		TaskIDs: []string{"waits", "retries", "beyond", "none"}, At: today}); err != nil {
		t.Fatal(err)
	}
	at := func(h, m, s int, day int) time.Time { return time.Date(2026, 12, day, h, m, s, 0, zone) }
	finish := func(task string, to runmodel.TaskState, fin runmodel.AttemptFinish, next *time.Time, waited time.Duration) {
		t.Helper()
		if _, err := db.Transition(ctx, runmodel.Transition{RunID: id, TaskID: task, From: runmodel.Pending, To: runmodel.Running,
			Event: "task.running", At: today, StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
			t.Fatal(err)
		}
		fin.N, fin.Outcome = 1, executor.OutcomeFailed
		if _, err := db.Transition(ctx, runmodel.Transition{RunID: id, TaskID: task, From: runmodel.Running, To: to,
			Event: "task." + string(to), At: today, FinishAttempt: &fin, Task: runmodel.TaskChanges{NextRetryAt: next, RateLimitWaited: waited}}); err != nil {
			t.Fatal(err)
		}
	}
	reset, until := at(16, 0, 0, 11), at(16, 0, 30, 11)
	// waits: waited 1h earlier, now 1h0m30s more would be 2h0m30s; the
	// stored cumulative is what status shows.
	finish("waits", runmodel.RetryWaiting, runmodel.AttemptFinish{ErrorClass: executor.ClassRateLimited, Error: "API Error: 429",
		ResetAt: &reset, WaitUntil: &until}, &until, time.Hour)
	next := today.Add(time.Minute)
	finish("retries", runmodel.RetryWaiting, runmodel.AttemptFinish{ErrorClass: executor.ClassTransient}, &next, 0)
	tomorrow := at(9, 0, 0, 12)
	finish("beyond", runmodel.Failed, runmodel.AttemptFinish{ErrorClass: executor.ClassRateLimited, Error: "API Error: 429", ResetAt: &tomorrow}, nil, 0)
	finish("none", runmodel.Failed, runmodel.AttemptFinish{ErrorClass: executor.ClassRateLimited, Error: "API Error: 429"}, nil, 0)
	db.Close()

	var out, errb bytes.Buffer
	if code := Run(ctx, []string{"status", id, "--state-dir", dir}, &out, &errb); code != ExitOK {
		t.Fatalf("status: %d %s", code, errb.String())
	}
	st := out.String()
	for _, want := range []string{
		"waiting for rate limit reset until 16:00:30 (waited 1h0m of 6h0m)",
		"retry at ",
		"failed (rate_limited): API Error: 429",
		"limit resets 2026-12-12 09:00:00; beyond max_rate_limit_wait 6h0m",
		"gogol resume " + id + " --retry beyond   # after 2026-12-12 09:00:00",
		"0/1 +1 waited",
	} {
		if !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
	if strings.Contains(st, "--retry none") {
		t.Errorf("hint for a task without a reset:\n%s", st)
	}

	for task, want := range map[string]string{
		"waits":  "# rate limited: resets 16:00:00, waited until 16:00:30\n",
		"beyond": "# rate limited: resets 2026-12-12 09:00:00, not waited for\n",
		"none":   "# rate limited: no reset time reported\n",
	} {
		out.Reset()
		if code := Run(ctx, []string{"logs", id, task, "--state-dir", dir}, &out, &errb); code != ExitOK {
			t.Fatalf("logs %s: %d %s", task, code, errb.String())
		}
		if !strings.Contains(out.String(), want) {
			t.Errorf("logs %s lacks %q:\n%s", task, want, out.String())
		}
	}
}
