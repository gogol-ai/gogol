//go:build unix

package engine_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/cli"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/clocktest"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/agent"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// End to end with the real agent executor and a fake claude program under a
// project runner that shadows claude, on a fake clock: task a is
// refused with a reset 2h ahead and waits without using its only attempt;
// an independent shell task runs meanwhile, and the orchestrator dies
// during the wait; the resumed run starts a at the reset. Task b is refused
// with a reset beyond max_rate_limit_wait, fails at once, and succeeds after
// resume --retry. No real limit was hit: the replies are synthetic.
func TestRateLimitEndToEnd(t *testing.T) {
	dir := t.TempDir()
	start := time.Now().Truncate(time.Second).UTC()
	near, far := start.Add(2*time.Hour).Unix(), start.Add(30*time.Hour).Unix()
	limitedReply := func(reset int64) string {
		return `printf '%s\n' '{"type":"system","subtype":"init","session_id":"s-1"}' ` +
			`'{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1}}' ` +
			`'{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":` + strconv.FormatInt(reset, 10) + `,"rateLimitType":"five_hour"}}' ` +
			`'{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"result":"API Error: 429","session_id":"s-1","total_cost_usd":0}'; exit 1`
	}
	script := `#!/bin/sh
cat >/dev/null
case "$GOGOL_TASK_ID/$GOGOL_ATTEMPT" in
a/1) ` + limitedReply(near) + ` ;;
b/1) ` + limitedReply(far) + ` ;;
esac
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done\n{\"verdict\":\"pass\"}","session_id":"s-2","total_cost_usd":0.001}'
`
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	builtin, err := os.ReadFile(filepath.Join("..", "runner", "builtin", "claude.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, runner.ProjectDirName), 0o755)
	os.WriteFile(filepath.Join(dir, runner.ProjectDirName, "claude.yaml"), builtin, 0o644)
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("work"), 0o644)
	wfPath := filepath.Join(dir, "wf.yaml")
	os.WriteFile(wfPath, []byte(`version: v1
name: limits
execution: {max_parallel: 1, max_agent_runs: 10}
tasks:
  - {id: a, executor: agent, runner: claude, prompt: p.md, allowed_tools: [Read], max_attempts: 1}
  - {id: b, executor: agent, runner: claude, prompt: p.md, allowed_tools: [Read], max_attempts: 1}
  - {id: s, executor: shell, command: "true", retry_safe: true, max_attempts: 2}
`), 0o644)
	f, _ := os.Open(wfPath)
	w, err := workflowfile.Parse(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	reg := runner.ForWorkflow(wfPath)
	if res, err := reg.Resolve("claude"); err != nil || res.Source != runner.SourceProject {
		t.Fatalf("claude resolves to %+v (%v), want the project runner", res, err)
	}
	if _, problems := runner.Prepare(w, dir, reg); len(problems) > 0 {
		t.Fatal(problems)
	}

	e := newEnv(t)
	// The shell task's result cannot be stored the first time: the
	// orchestrator dies while a waits.
	var crash sync.Once
	sh := fakeExec(func(ctx context.Context, req executor.Request) executor.Result {
		crash.Do(func() { e.store.set(func(runmodel.Transition) bool { return true }) })
		r, _ := (&shell.Executor{}).Execute(ctx, req)
		return r
	})
	eng := func(c *clocktest.Clock) *engine.Engine {
		x := newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: sh, workflow.ExecutorAgent: &agent.Executor{}}, e.stateDir, nil)
		x.SetClock(c)
		return x
	}
	drive := func(c *clocktest.Clock, f func() (engine.Result, error)) (engine.Result, error) {
		stop := make(chan struct{})
		defer close(stop)
		go c.FastForward(stop)
		return f()
	}

	id := engine.NewRunID(time.Now())
	c1 := clocktest.New(start)
	if _, err := drive(c1, func() (engine.Result, error) { return eng(c1).Run(context.Background(), id, w, dir) }); err == nil {
		t.Fatal("expected the orchestrator to die")
	}
	e.store.set(nil)
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.RetryWaiting, "b": runmodel.Failed, "s": runmodel.Running})
	if ev := e.lastEvent(id, "b", "task.failed"); !strings.Contains(ev, `"reason":"beyond_max_rate_limit_wait"`) {
		t.Errorf("b failed with %s", ev)
	}

	// Resumed an hour later: a still waits for its reset.
	c2 := clocktest.New(start.Add(time.Hour))
	res, err := drive(c2, func() (engine.Result, error) { return eng(c2).Resume(context.Background(), id, engine.Decisions{}) })
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("resume: res = %+v err = %v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "b": runmodel.Failed, "s": runmodel.Succeeded})
	atts := e.attempts(id, "a")
	until := time.Unix(near, 0).Add(30 * time.Second)
	if len(atts) != 2 || !atts[0].Waited() || !atts[0].WaitUntil.Equal(until) || !atts[1].StartedAt.Equal(until) {
		t.Fatalf("a attempts = %+v, want the second at %s", atts, until)
	}
	res, err = drive(c2, func() (engine.Result, error) {
		return eng(c2).Resume(context.Background(), id, engine.Decisions{Retry: []string{"b"}})
	})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: res = %+v err = %v", res, err)
	}

	var out, errb bytes.Buffer
	if code := cli.Run(context.Background(), []string{"status", id, "--state-dir", e.stateDir}, &out, &errb); code != 0 {
		t.Fatalf("status: %d %s", code, errb.String())
	}
	// a: two attempts, one waited; agent runs: a 1, b 2.
	if !regexp.MustCompile(`(?m)^a\s+succeeded\s+1/1 \+1 waited\s`).MatchString(out.String()) || !strings.Contains(out.String(), "agent runs 3/10") {
		t.Errorf("status:\n%s", out.String())
	}
	out.Reset()
	if code := cli.Run(context.Background(), []string{"logs", id, "a", "--attempt", "1", "--state-dir", e.stateDir}, &out, &errb); code != 0 {
		t.Fatalf("logs: %d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "# rate limited: resets ") || !strings.Contains(out.String(), ", waited until ") {
		t.Errorf("logs:\n%s", out.String())
	}
}
