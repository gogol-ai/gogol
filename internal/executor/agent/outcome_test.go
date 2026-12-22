//go:build unix

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/procrun"
)

// deltaAgentRunner reads a Gemini-style stream: joined chunks, a result
// that must say success, forbidden plan-mode tools, and a rate-limit rule.
func deltaAgentRunner(program string) string {
	return `name: deltas
prompt_via: stdin
custom_program: true
command: [` + program + `]
output:
  format: jsonl
  text: {path: content, where: {type: message, role: assistant}, join: true, restart: {type: tool_result}}
  error: {path: error.message, where: {type: result}}
  completed: {path: status, where: {type: result}, equals: success}
  forbidden_tools: {path: tool_name, where: {type: tool_use}, names: [exit_plan_mode]}
  classes:
    - {path: error.type, where: {type: result}, equals: rate_limit, class: rate_limited}
`
}

const chunk = `echo '{"type":"message","role":"assistant","content":"Done."}'`

func TestCompletedDecidesLast(t *testing.T) {
	cases := []struct {
		name, body string
		outcome    executor.Outcome
		class      executor.ErrorClass
		errHas     string
	}{
		{"success", chunk + `; echo '{"type":"result","status":"success"}'`, executor.OutcomeSucceeded, "", ""},
		{"no result, exit 0", chunk, executor.OutcomeFailed, executor.ClassUnknown, "without a type=result line"},
		{"error status without a message", chunk + `; echo '{"type":"result","status":"error"}'`, executor.OutcomeFailed, executor.ClassUnknown, `status="error"`},
		// A class rule wins over the completion field, and the missing
		// completion is kept beside it.
		{"rate limit", chunk + `; echo '{"type":"result","status":"error","error":{"type":"rate_limit"}}'`, executor.OutcomeFailed, executor.ClassRateLimited, "error.type=rate_limit"},
		// A non-zero exit keeps its own class, with the reason added.
		{"exit 2 without result", chunk + `; exit 2`, executor.OutcomeFailed, executor.ClassUnknown, "without a type=result line"},
	}
	for _, c := range cases {
		o := execute(t, context.Background(), deltaAgentRunner(fakeAgent(t, "cat >/dev/null; "+c.body)), "p", nil, nil)
		if o.res.Outcome != c.outcome || o.res.ErrorClass != c.class || !strings.Contains(o.res.Error, c.errHas) {
			t.Errorf("%s: %+v", c.name, o.res)
		}
		if c.outcome == executor.OutcomeSucceeded && o.res.Agent.Reply != "Done." {
			t.Errorf("%s: reply %q", c.name, o.res.Agent.Reply)
		}
	}
}

// A timeout without a result stays a timeout: the completion field never
// turns it into an ordinary failure.
func TestTimeoutWithoutResultStaysTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	o := execute(t, ctx, deltaAgentRunner(fakeAgent(t, "cat >/dev/null; "+chunk+"; sleep 30")), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeTimeout || strings.Contains(o.res.Error, "type=result") {
		t.Fatalf("res = %+v", o.res)
	}
}

// A forbidden tool stops the program as soon as it is printed, and the
// attempt fails as fatal even though the program would go on to report
// success; it is not a cancellation, a timeout or a stall.
func TestForbiddenToolStopsAtOnce(t *testing.T) {
	body := `cat >/dev/null; trap '' TERM; echo '{"type":"tool_use","tool_name":"exit_plan_mode"}'; sleep 30; echo '{"type":"result","status":"success"}'`
	start := time.Now()
	o := execute(t, context.Background(), deltaAgentRunner(fakeAgent(t, body)), "p", nil, &Executor{})
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassFatal || !strings.Contains(o.res.Error, "exit_plan_mode") {
		t.Fatalf("res = %+v", o.res)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("took %v: the program was not stopped at once", d)
	}
	if !strings.Contains(o.files[KindNote], "which its runner forbids") {
		t.Errorf("notes = %q", o.files[KindNote])
	}
}

// A forbidden tool also wins over a deadline or cancellation that the
// process level reported first, which happens when the two race: the
// stream showed the call, and that is the outcome. A replayed timeout
// stands in for the race.
func TestForbiddenToolWinsOverTimeout(t *testing.T) {
	for _, out := range []executor.Outcome{executor.OutcomeTimeout, executor.OutcomeCancelled} {
		rp := &fakeReplayer{stdout: `{"type":"tool_use","tool_name":"exit_plan_mode"}` + "\n", outcome: out}
		o := execute(t, context.Background(), deltaAgentRunner("x"), "p", nil, &Executor{Replay: rp})
		if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassFatal || !strings.Contains(o.res.Error, "exit_plan_mode") {
			t.Fatalf("%s: res = %+v", out, o.res)
		}
	}
}

// resultGuardRunner stops only on a forbidden call that succeeded.
func resultGuardRunner(program string) string {
	return `name: guard
prompt_via: stdin
custom_program: true
command: [` + program + `]
output:
  format: jsonl
  text: {path: content, where: {type: message, role: assistant}, join: true, restart: {type: tool_result}}
  completed: {path: status, where: {type: result}, equals: success}
  forbidden_tools:
    path: tool_name
    where: {type: tool_use}
    names: [exit_plan_mode]
    id: tool_id
    result: {where: {type: tool_result, status: success}, id: tool_id}
`
}

// A refused call of a forbidden tool is harmless: the review finishes. One
// that succeeded stops the program at once, as fatal.
func TestForbiddenToolOnResult(t *testing.T) {
	refused := `cat >/dev/null; echo '{"type":"tool_use","tool_name":"exit_plan_mode","tool_id":"x"}'; echo '{"type":"tool_result","tool_id":"x","status":"error"}'; ` +
		chunk + `; echo '{"type":"result","status":"success"}'`
	o := execute(t, context.Background(), resultGuardRunner(fakeAgent(t, refused)), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "Done." {
		t.Fatalf("refused call: %+v", o.res)
	}
	ran := `cat >/dev/null; trap '' TERM; echo '{"type":"tool_use","tool_name":"exit_plan_mode","tool_id":"x"}'; echo '{"type":"tool_result","tool_id":"x","status":"success"}'; sleep 30; echo '{"type":"result","status":"success"}'`
	start := time.Now()
	o = execute(t, context.Background(), resultGuardRunner(fakeAgent(t, ran)), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassFatal || !strings.Contains(o.res.Error, "exit_plan_mode") {
		t.Fatalf("successful call: %+v", o.res)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("took %v", d)
	}
}

// A stream line over the line limit cannot be checked for forbidden
// tools, so the attempt fails as fatal even though the program reports
// success (fail closed).
func TestUncheckedLineFailsClosed(t *testing.T) {
	pad := strings.Repeat("x", 300)
	body := `cat >/dev/null; echo '{"type":"tool_use","tool_name":"exit_plan_mode","pad":"` + pad + `"}'; ` + chunk + `; echo '{"type":"result","status":"success"}'`
	o := execute(t, context.Background(), deltaAgentRunner(fakeAgent(t, body)), "p", nil, &Executor{MaxLogBytes: 200})
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassFatal || !strings.Contains(o.res.Error, "could not be checked") {
		t.Fatalf("res = %+v", o.res)
	}
}

// After a forbidden tool, the reply's own reasons are kept in the error
// beside it, and the class stays fatal.
func TestForbiddenKeepsReplyReasons(t *testing.T) {
	body := `cat >/dev/null; echo '{"type":"tool_use","tool_name":"exit_plan_mode"}'; echo '{"type":"result","status":"error","error":{"type":"rate_limit","message":"slow down"}}'`
	o := execute(t, context.Background(), deltaAgentRunner(fakeAgent(t, body)), "p", nil, &Executor{})
	if o.res.ErrorClass != executor.ClassFatal {
		t.Fatalf("res = %+v", o.res)
	}
	for _, want := range []string{"exit_plan_mode", "slow down", "error.type=rate_limit", `status="error"`} {
		if !strings.Contains(o.res.Error, want) {
			t.Errorf("error %q lacks %q", o.res.Error, want)
		}
	}
}

// A timed-out jsonl runner without forbidden_tools reads its last line
// without a newline for usage, but calls no live callback for it: the
// program has ended.
func TestTimeoutLastLineNoLiveCallback(t *testing.T) {
	prog := fakeAgent(t, `cat >/dev/null
echo '{"type":"assistant","message":{"id":"m1","model":"m","usage":{"input_tokens":2,"output_tokens":1}}}'
printf '{"type":"assistant","message":{"id":"m2","model":"m","usage":{"input_tokens":5,"output_tokens":5}}}'
sleep 30`)
	meter := &fakeMeter{}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	o := executeReq(t, ctx, liveRunnerYAML(prog), "go", nil, nil, func(r *executor.Request) { r.Agent.Spend = meter })
	if o.res.Outcome != executor.OutcomeTimeout {
		t.Fatalf("res = %+v", o.res)
	}
	meter.mu.Lock()
	defer meter.mu.Unlock()
	if len(meter.seen) != 1 {
		t.Errorf("%d live callbacks, want 1 (the last line came after the end)", len(meter.seen))
	}
	if meter.ended == nil || meter.ended.Lines != 2 {
		t.Errorf("ended %+v: the last line must still count", meter.ended)
	}
}

// A line too long to check stops the agent at once, not when it ends: the
// program would go on for 30 more seconds after it.
func TestUncheckedLineStopsAtOnce(t *testing.T) {
	pad := strings.Repeat("x", 300)
	body := `cat >/dev/null; trap '' TERM; echo '{"type":"tool_use","tool_name":"exit_plan_mode","pad":"` + pad + `"}'; sleep 30; touch "$PWD/went-on"; ` + chunk + `; echo '{"type":"result","status":"success"}'`
	start := time.Now()
	o := execute(t, context.Background(), deltaAgentRunner(fakeAgent(t, body)), "p", nil, &Executor{MaxLogBytes: 200})
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("took %v: the agent was not stopped at the long line", d)
	}
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassFatal || o.res.ExitCode != nil ||
		!strings.Contains(o.res.Error, "could not be checked") || strings.Count(o.res.Error, "could not be checked") != 1 {
		t.Fatalf("res = %+v", o.res)
	}
	if _, err := os.Stat(filepath.Join(o.req.WorkDir, "went-on")); err == nil {
		t.Fatal("the agent went on after the long line")
	}
}

// stopReplayer replays a recorded stop for a forbidden tool (no exit code,
// failed, fatal) over the given stream.
type stopReplayer struct{ stdout, reason string }

func (f *stopReplayer) Replay(_ context.Context, req executor.Request, _ string, cmd procrun.Command) Replayed {
	os.MkdirAll(filepath.Dir(req.StdoutPath), 0o755)
	os.WriteFile(req.StdoutPath, []byte(f.stdout), 0o644)
	os.WriteFile(req.StderrPath, nil, 0o644)
	if cmd.StdoutSink != nil {
		cmd.StdoutSink.Write([]byte(f.stdout))
	}
	now := time.Now()
	return Replayed{Cassette: "0123456789abcdef",
		Result: executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassFatal, Error: f.reason, StartedAt: now, FinishedAt: now}}
}

// A replayed stop keeps its class and reason even when the replayed stream
// no longer shows the forbidden call (scrubbed, or edited) and reports
// success; with the call, the reason is not doubled.
func TestReplayedStopKeepsFatal(t *testing.T) {
	reason := "the agent called exit_plan_mode, which its runner forbids (output.forbidden_tools); it was stopped"
	clean := `{"type":"message","role":"assistant","content":"Done."}` + "\n" + `{"type":"result","status":"success"}` + "\n"
	for _, c := range []struct{ name, stdout string }{
		{"call gone", clean},
		{"call shown", `{"type":"tool_use","tool_name":"exit_plan_mode"}` + "\n" + clean},
	} {
		for _, runner := range []string{deltaAgentRunner("x"), jsonlNoGuard} {
			o := execute(t, context.Background(), runner, "p", nil, &Executor{Replay: &stopReplayer{stdout: c.stdout, reason: reason}})
			if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassFatal || strings.Count(o.res.Error, "exit_plan_mode") != 1 {
				t.Errorf("%s: res = %+v", c.name, o.res)
			}
		}
	}
}

// jsonlNoGuard maps the same stream without forbidden_tools.
const jsonlNoGuard = `name: plain
prompt_via: stdin
custom_program: true
command: [x]
output:
  format: jsonl
  text: {path: content, where: {type: message, role: assistant}}
`
