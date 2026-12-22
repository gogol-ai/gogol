//go:build unix

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
)

// denyingRunner reads an agy-shaped stream: a refused action ends the turn
// with status SUCCESS, an empty response and denied_actions.
func denyingRunner(program string, fail bool) string {
	f := ""
	if fail {
		f = ", fail: true"
	}
	return `name: denying
prompt_via: stdin
custom_program: true
command: [` + program + `]
output:
  format: jsonl
  text: {path: response, where: {event: result}}
  error: {path: error, where: {event: result}}
  completed: {path: status, where: {event: result}, equals: SUCCESS}
  denials: {path: denied_actions, where: {event: result}, name: display_name, detail: [action]` + f + `}
  classes:
    - {path: error, where: {event: result}, equals: quota, class: rate_limited}
`
}

const refusedResult = `{"event":"result","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}`

func TestDenialFailsAttempt(t *testing.T) {
	cases := []struct {
		name, body string
		fail       bool
		outcome    executor.Outcome
		class      executor.ErrorClass
		errHas     []string
	}{
		// The recorded shape: a refusal ends the turn and reads as success.
		{"refused command", "echo '" + refusedResult + "'", true, executor.OutcomeFailed, executor.ClassFatal, []string{"refused", "Bash: command"}},
		// Without fail the denial is recorded and the outcome is as before.
		{"without fail", "echo '" + refusedResult + "'", false, executor.OutcomeSucceeded, "", nil},
		// A class rule names a cause with its own handling: it wins, and
		// the refused action is still named.
		{"rate limit", `echo '{"event":"result","status":"ERROR","error":"quota","denied_actions":[{"action":"command","display_name":"Bash"}]}'`,
			true, executor.OutcomeFailed, executor.ClassRateLimited, []string{"quota", "Bash: command"}},
		// The denial says why the turn ended: it wins over the error value,
		// which is kept.
		{"error value", `echo '{"event":"result","status":"ERROR","error":"turn ended","denied_actions":[{"action":"command","display_name":"Bash"}]}'`,
			true, executor.OutcomeFailed, executor.ClassFatal, []string{"Bash: command", "turn ended"}},
		// And over the exit code.
		{"exit code", `echo '{"event":"result","status":"ERROR","denied_actions":[{"action":"command","display_name":"Bash"}]}'; exit 1`,
			true, executor.OutcomeFailed, executor.ClassFatal, []string{"Bash: command", "exit"}},
	}
	for _, c := range cases {
		o := execute(t, context.Background(), denyingRunner(fakeAgent(t, "cat >/dev/null; "+c.body), c.fail), "p", nil, nil)
		if o.res.Outcome != c.outcome || o.res.ErrorClass != c.class {
			t.Errorf("%s: %+v", c.name, o.res)
			continue
		}
		for _, s := range c.errHas {
			if !strings.Contains(o.res.Error, s) {
				t.Errorf("%s: error %q lacks %q", c.name, o.res.Error, s)
			}
		}
		if len(o.res.Agent.Denials) != 1 || o.res.Agent.Denials[0] != "Bash: command" {
			t.Errorf("%s: denials = %q", c.name, o.res.Agent.Denials)
		}
	}
}

// A timeout before the turn ends stays a timeout, whatever the stream
// already showed.
func TestDenialAndTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	body := `cat >/dev/null; echo '{"event":"step_update","denied_actions":[{"action":"command","display_name":"Bash"}]}'; sleep 30; echo '` + refusedResult + `'`
	o := execute(t, ctx, denyingRunner(fakeAgent(t, body), true), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeTimeout || o.res.ErrorClass == executor.ClassFatal {
		t.Fatalf("res = %+v", o.res)
	}
	// A replayed timeout with the whole refused result in its stream.
	rp := &fakeReplayer{stdout: refusedResult + "\n", outcome: executor.OutcomeTimeout}
	o = execute(t, context.Background(), denyingRunner("x", true), "p", nil, &Executor{Replay: rp})
	if o.res.Outcome != executor.OutcomeTimeout {
		t.Fatalf("replayed: res = %+v", o.res)
	}
}
