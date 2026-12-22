//go:build unix

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
)

// exitRunner reads an agy-shaped stream and gives exit code 3 the class
// rate_limited; before that rule stands one on the reply when first is
// set, and a refused action fails the attempt.
func exitRunner(program, first string) string {
	return `name: exiting
prompt_via: stdin
custom_program: true
command: [` + program + `]
output:
  format: jsonl
  text: {path: response, where: {event: result}}
  error: {path: error, where: {event: result}}
  denials: {path: denied_actions, where: {event: result}, name: display_name, detail: [action], fail: true}
  classes:
` + first + `    - {exit_code: 3, class: rate_limited}
`
}

const quotaResult = `{"event":"result","status":"ERROR","response":"","error":"quota reached"}`

// A rule on the exit code gives the class of a program that exited by
// itself with that code, in its place among the rules; the error keeps
// what the reply reported and names the exit code.
func TestExitCodeClass(t *testing.T) {
	onReply := "    - {path: error, where: {event: result}, equals: quota reached, class: transient}\n"
	cases := []struct {
		name, first, body string
		class             executor.ErrorClass
		errHas            []string
	}{
		{"exit code gives the class", "", "echo '" + quotaResult + "'; exit 3", executor.ClassRateLimited, []string{"quota reached", "exit status 3", "exit_code=3"}},
		{"another exit code", "", "echo '" + quotaResult + "'; exit 1", executor.ClassUnknown, []string{"quota reached", "exit status 1"}},
		// The first matching rule wins, whichever kind it is.
		{"reply rule first", onReply, "echo '" + quotaResult + "'; exit 3", executor.ClassTransient, []string{"quota reached"}},
		{"reply rule first, not matching", onReply, `echo '{"event":"result","status":"ERROR","error":"other"}'; exit 3`, executor.ClassRateLimited, []string{"other", "exit_code=3"}},
		// A class rule names a cause with its own handling: it wins over a
		// failing denial, which is still named.
		{"with a denial", "", `echo '{"event":"result","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}'; exit 3`,
			executor.ClassRateLimited, []string{"Bash: command", "exit_code=3"}},
		// No reply at all: the exit code still decides.
		{"no reply", "", "exit 3", executor.ClassRateLimited, []string{"exit status 3"}},
	}
	for _, c := range cases {
		o := execute(t, context.Background(), exitRunner(fakeAgent(t, "cat >/dev/null; "+c.body), c.first), "p", nil, nil)
		if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != c.class {
			t.Errorf("%s: %+v", c.name, o.res)
			continue
		}
		for _, s := range c.errHas {
			if !strings.Contains(o.res.Error, s) {
				t.Errorf("%s: error %q lacks %q", c.name, o.res.Error, s)
			}
		}
		if o.res.ResetAt != nil {
			t.Errorf("%s: reset = %v, want none", c.name, o.res.ResetAt)
		}
	}
}

// A runner with a text reply may name an exit code too: the rule reads
// nothing from the reply.
func TestExitCodeClassOfATextRunner(t *testing.T) {
	yaml := func(program string) string {
		return "name: texty\nprompt_via: stdin\ncustom_program: true\ncommand: [" + program + "]\noutput:\n  format: text\n  classes:\n    - {exit_code: 75, class: transient}\n"
	}
	o := execute(t, context.Background(), yaml(fakeAgent(t, "cat >/dev/null; echo try later; exit 75")), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassTransient {
		t.Fatalf("res = %+v", o.res)
	}
	o = execute(t, context.Background(), yaml(fakeAgent(t, "cat >/dev/null; echo no; exit 1")), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassUnknown {
		t.Fatalf("exit 1: res = %+v", o.res)
	}
}

// An attempt gogol stopped is a timeout whatever code the program exits
// with on its way out: the rule gives it no class.
func TestExitCodeClassNotForAStoppedAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	body := `trap 'exit 3' TERM; cat >/dev/null; echo '` + quotaResult + `'; sleep 30 & wait`
	o := execute(t, ctx, exitRunner(fakeAgent(t, body), ""), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeTimeout || o.res.ErrorClass == executor.ClassRateLimited {
		t.Fatalf("res = %+v", o.res)
	}
	// And a replayed timeout recorded with that exit code.
	rp := &fakeReplayer{stdout: quotaResult + "\n", exit: 3, outcome: executor.OutcomeTimeout}
	o = execute(t, context.Background(), exitRunner("x", ""), "p", nil, &Executor{Replay: rp})
	if o.res.Outcome != executor.OutcomeTimeout || o.res.ErrorClass == executor.ClassRateLimited {
		t.Fatalf("replayed: res = %+v", o.res)
	}
}

// A replayed attempt is classified from its recorded exit code under the
// runner in force, as when it ran: with the rule rate_limited, without it
// unknown.
func TestExitCodeClassReplayed(t *testing.T) {
	withRule := exitRunner("/nonexistent/agent", "")
	without := strings.Replace(withRule, "    - {exit_code: 3, class: rate_limited}\n", "    - {exit_code: 9, class: transient}\n", 1)
	for _, c := range []struct {
		name, yaml string
		class      executor.ErrorClass
	}{
		{"with the rule", withRule, executor.ClassRateLimited},
		{"without it", without, executor.ClassUnknown},
	} {
		fr := &fakeReplayer{stdout: quotaResult + "\n", exit: 3, outcome: executor.OutcomeFailed}
		o := execute(t, context.Background(), c.yaml, "p", nil, &Executor{Replay: fr})
		if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != c.class || !strings.Contains(o.res.Error, "quota reached") {
			t.Errorf("%s: %+v", c.name, o.res)
		}
	}
	live := execute(t, context.Background(), exitRunner(fakeAgent(t, "cat >/dev/null; echo '"+quotaResult+"'; exit 3"), ""), "p", nil, nil)
	if live.res.ErrorClass != executor.ClassRateLimited {
		t.Fatalf("live: %+v", live.res)
	}
}
