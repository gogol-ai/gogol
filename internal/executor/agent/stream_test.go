//go:build unix

package agent

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
)

// streamRunner maps a claude-shaped stream as the built-in claude runner
// does: every field from the line with type "result".
func streamRunner(program string) string {
	return `name: fake
prompt_via: stdin
custom_program: true
command: [` + program + `, "{@resume}"]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  session: {path: session_id, where: {type: result}}
  cost: {path: total_cost_usd, where: {type: result}}
  cost_scope: session
  error: {path: is_error, where: {type: result}}
  classes:
    - {path: subtype, where: {type: result}, equals: error_max_budget_usd, class: budget}
    - {path: api_error_status, where: {type: result}, equals: "429", class: transient}
options:
  resume: [--resume, "{session}"]
`
}

const (
	initLine   = `{"type":"system","subtype":"init","session_id":"s-1"}`
	userLine   = `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + "0123456789abcdef0123456789abcdef" + `"}]},"session_id":"s-1"}`
	resultLine = `{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"s-1","total_cost_usd":0.5}`
)

// streamFile writes a stream of about size bytes of user events between
// first and last, and returns its path.
func streamFile(t *testing.T, size int, first, last string) string {
	t.Helper()
	var b bytes.Buffer
	b.WriteString(first + "\n")
	for b.Len() < size {
		b.WriteString(userLine + "\n")
	}
	if last != "" {
		b.WriteString(last + "\n")
	}
	p := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A stream three times the log cap is read in full; the log keeps the cap
// and the end of the stream is kept as the tail.
func TestStreamLargerThanCap(t *testing.T) {
	stream := streamFile(t, 30<<20, initLine, resultLine)
	agent := fakeAgent(t, `cat >/dev/null; cat `+stream)
	o := execute(t, context.Background(), streamRunner(agent), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "done" || o.res.Agent.SessionID != "s-1" ||
		o.res.Agent.CostUSD == nil || *o.res.Agent.CostUSD != 0.5 || !o.res.Truncated {
		t.Fatalf("res = %+v", o.res)
	}
	if st, err := os.Stat(o.req.StdoutPath); err != nil || st.Size() != 10<<20 {
		t.Fatalf("log = %v, %v", st, err)
	}
	tail := o.files[KindStreamTail]
	if len(tail) == 0 || len(tail) > runner.TailBytes || !strings.HasSuffix(tail, resultLine+"\n") ||
		!strings.HasPrefix(tail, userLine) {
		t.Fatalf("tail: %d bytes", len(tail))
	}
	if !strings.Contains(o.files[KindNote], "stream-tail.jsonl") {
		t.Errorf("notes = %q", o.files[KindNote])
	}
}

// A stream that fits the log records no tail and no note.
func TestSmallStreamHasNoTail(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo '`+initLine+`'; echo '`+resultLine+`'`)
	o := execute(t, context.Background(), streamRunner(agent), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "done" {
		t.Fatalf("res = %+v", o.res)
	}
	if _, ok := o.files[KindStreamTail]; ok {
		t.Error("tail recorded")
	}
	if _, ok := o.files[KindNote]; ok {
		t.Errorf("notes = %q", o.files[KindNote])
	}
}

// A json reply cut at the cap still fails (unknown).
func TestJSONReplyCutAtCapStillFails(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; printf '{"result":"%0500d","is_error":false}' 0`)
	o := execute(t, context.Background(), jsonRunner(agent), "p", nil, &Executor{MaxLogBytes: 100})
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassUnknown || !strings.Contains(o.res.Error, "truncated") {
		t.Fatalf("res = %+v", o.res)
	}
	if _, ok := o.files[KindStreamTail]; ok {
		t.Error("tail recorded for a json runner")
	}
}

// A stream without its result is unknown, whatever its exit code and text,
// and nothing else in it is read.
func TestStreamWithoutResult(t *testing.T) {
	assistant := `{"type":"assistant","message":{"content":[{"type":"text","text":"rate limit reached"}]},"session_id":"s-1","subtype":"error_max_budget_usd","api_error_status":429}`
	big := `{"type":"result","is_error":false,"result":"` + strings.Repeat("x", 5000) + `","session_id":"s-1"}`
	for _, c := range []struct {
		name, body string
		exit       bool
		note       string
	}{
		{"exit 0", `echo '` + initLine + `'`, false, ""},
		{"non-zero exit", `echo '` + initLine + `'; exit 3`, true, ""},
		{"empty stdout", `echo 'error: requires --verbose' >&2; exit 1`, true, ""},
		{"rate-limit words", `echo '` + initLine + `'; echo '` + assistant + `'`, false, ""},
		{"result over the limit", `echo '` + initLine + `'; echo '` + big + `'`, false, "1 line(s) of the reply were over the line limit"},
	} {
		agent := fakeAgent(t, "cat >/dev/null; "+c.body)
		o := execute(t, context.Background(), streamRunner(agent), "p", nil, &Executor{MaxLogBytes: 4096})
		if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassUnknown ||
			!strings.Contains(o.res.Error, "the stream ended without a type=result line") {
			t.Errorf("%s: res = %+v", c.name, o.res)
		}
		if c.exit && !strings.Contains(o.res.Error, "exit status") {
			t.Errorf("%s: error %q does not keep the exit status", c.name, o.res.Error)
		}
		if o.res.Agent.SessionID != "" || o.res.Agent.CostUSD != nil {
			t.Errorf("%s: read session %q, cost %v from a partial stream", c.name, o.res.Agent.SessionID, o.res.Agent.CostUSD)
		}
		if !strings.Contains(o.files[KindNote], c.note) {
			t.Errorf("%s: notes = %q", c.name, o.files[KindNote])
		}
	}
}

// A typed failure in the stream gives its class.
func TestStreamTypedFailure(t *testing.T) {
	budget := `{"type":"result","subtype":"error_max_budget_usd","is_error":true,"session_id":"s-1","total_cost_usd":0.05}`
	agent := fakeAgent(t, `cat >/dev/null; echo '`+initLine+`'; echo '`+budget+`'; exit 1`)
	o := execute(t, context.Background(), streamRunner(agent), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassBudget {
		t.Fatalf("res = %+v", o.res)
	}
}

// A non-JSON line is counted in the notes.
func TestStreamNonJSONLineNoted(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo 'warning: something'; echo '`+resultLine+`'`)
	o := execute(t, context.Background(), streamRunner(agent), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || !strings.Contains(o.files[KindNote], "1 non-JSON line(s)") {
		t.Fatalf("res = %+v notes %q", o.res, o.files[KindNote])
	}
}

// A continued attempt resumes the session and is charged the increase of
// the session's cumulative cost, as with the recorded claude streams.
func TestStreamContinuedSessionCost(t *testing.T) {
	result := `{"type":"result","is_error":false,"result":"hi","session_id":"s-1","total_cost_usd":0.00125354}`
	after := `{"type":"system","subtype":"task_summary","session_id":"other"}`
	agent := fakeAgent(t, `cat >/dev/null; echo "$@" > "$PWD/args"; echo '`+initLine+`'; echo '`+result+`'; echo '`+after+`'`)
	counted := 0.0005653
	o := executeReq(t, context.Background(), streamRunner(agent), "Do it.", map[string]string{runner.ConfigFollowupPrompt: "Again."}, nil,
		func(r *executor.Request) {
			r.Attempt, r.Iteration, r.Agent.ContinueSession, r.Agent.Feedback, r.Agent.SessionCostUSD = 2, 2, "s-1", "fb\n", &counted
		})
	args, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "args"))
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.SessionID != "s-1" || strings.TrimSpace(string(args)) != "--resume s-1" {
		t.Fatalf("res = %+v args %q", o.res, args)
	}
	if o.res.Agent.CostUSD == nil || *o.res.Agent.CostUSD != 0.00068824 {
		t.Fatalf("cost = %v", o.res.Agent.CostUSD)
	}
}
