//go:build unix

package agent

import (
	"errors"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
)

// TestClassify pins the order of classify's rules on an exited program:
// the exit code, a reply cut at the log cap, an unusable reply, the
// runner's error and class, a refusal that ends the turn, and last a reply
// that does not show it finished.
func TestClassify(t *testing.T) {
	const exitErr = "exit status 1"
	succeeded := executor.Result{Outcome: executor.OutcomeSucceeded}
	failed := executor.Result{Outcome: executor.OutcomeFailed, Error: exitErr}
	plain := &runner.Spec{}
	denying := &runner.Spec{Output: runner.Output{Denials: &runner.DenialsField{Path: "denials", Fail: true}}}
	noting := &runner.Spec{Output: runner.Output{Denials: &runner.DenialsField{Path: "denials"}}}
	unusable := errors.New("no result line in the stream")

	for _, tc := range []struct {
		name     string
		res      executor.Result
		spec     *runner.Spec
		r        reply
		streamed bool
		want     executor.Result
	}{
		{
			name: "a clean reply stays succeeded",
			res:  succeeded, spec: plain,
			want: succeeded,
		},
		{
			name: "a non-zero exit prefers the runner's words",
			res:  failed, spec: plain, r: reply{resp: runner.Response{Error: "invalid model"}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "invalid model (" + exitErr + ")", ErrorClass: executor.ClassUnknown},
		},
		{
			name: "a non-zero exit of a stream without its result says so",
			res:  failed, spec: plain, r: reply{err: unusable}, streamed: true,
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: unusable.Error() + " (" + exitErr + ")", ErrorClass: executor.ClassUnknown},
		},
		{
			name: "a non-zero exit keeps its own error when a json reply is unusable",
			res:  failed, spec: plain, r: reply{err: unusable},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: exitErr, ErrorClass: executor.ClassUnknown},
		},
		{
			name: "a non-zero exit takes the runner's class and its reason",
			res:  failed, spec: plain, r: reply{resp: runner.Response{Class: "transient", ClassReason: "overloaded"}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: exitErr + " [overloaded]", ErrorClass: executor.ClassTransient},
		},
		{
			name: "a reply cut at the log cap cannot be parsed",
			res:  succeeded, spec: plain, r: reply{cut: true, err: unusable, resp: runner.Response{Class: "transient"}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "reply truncated at the log size limit; it cannot be parsed", ErrorClass: executor.ClassUnknown},
		},
		{
			name: "an unusable reply fails a zero exit",
			res:  succeeded, spec: plain, r: reply{err: unusable},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "unusable reply: " + unusable.Error(), ErrorClass: executor.ClassUnknown},
		},
		{
			name: "the runner's error fails a zero exit",
			res:  succeeded, spec: plain, r: reply{resp: runner.Response{Error: "quota exceeded", Class: "budget", ClassReason: "billing"}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "quota exceeded [billing]", ErrorClass: executor.ClassBudget},
		},
		{
			name: "a class rule fails a zero exit without an error, its reason once",
			res:  succeeded, spec: plain, r: reply{resp: runner.Response{Class: "rate_limited", ClassReason: "status 429"}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "runner reported status 429", ErrorClass: executor.ClassRateLimited},
		},
		{
			name: "a refusal that ends the turn fails a zero exit as fatal",
			res:  succeeded, spec: denying, r: reply{resp: runner.Response{Denials: []string{"write a.go", "run rm"}}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "the agent was refused, which ended its turn: write a.go; run rm", ErrorClass: executor.ClassFatal},
		},
		{
			name: "a refusal explains a non-zero exit",
			res:  failed, spec: denying, r: reply{resp: runner.Response{Denials: []string{"write a.go"}}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "the agent was refused, which ended its turn: write a.go (" + exitErr + ")", ErrorClass: executor.ClassFatal},
		},
		{
			name: "a class rule keeps its class over a refusal",
			res:  succeeded, spec: denying, r: reply{resp: runner.Response{Class: "transient", ClassReason: "overloaded", Denials: []string{"write a.go"}}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "runner reported overloaded; the agent was refused, which ended its turn: write a.go", ErrorClass: executor.ClassTransient},
		},
		{
			name: "a class rule keeps its class over a refusal on a failed exit",
			res:  failed, spec: denying, r: reply{resp: runner.Response{Class: "transient", ClassReason: "overloaded", Denials: []string{"write a.go"}}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: exitErr + "; the agent was refused, which ended its turn: write a.go [overloaded]", ErrorClass: executor.ClassTransient},
		},
		{
			name: "refusals are only noted without denials.fail",
			res:  succeeded, spec: noting, r: reply{resp: runner.Response{Denials: []string{"write a.go"}}},
			want: succeeded,
		},
		{
			name: "a reply that does not show it finished fails a zero exit",
			res:  succeeded, spec: plain, r: reply{resp: runner.Response{Incomplete: "no completed event"}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "no completed event", ErrorClass: executor.ClassUnknown},
		},
		{
			name: "an unfinished reply is kept beside an earlier rule's reason",
			res:  failed, spec: plain, r: reply{resp: runner.Response{Error: "invalid model", Incomplete: "no completed event"}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "invalid model (" + exitErr + "); no completed event", ErrorClass: executor.ClassUnknown},
		},
		{
			name: "an unfinished reply already named is not repeated",
			res:  succeeded, spec: plain, r: reply{resp: runner.Response{Error: "stopped: no completed event", Incomplete: "no completed event"}},
			want: executor.Result{Outcome: executor.OutcomeFailed, Error: "stopped: no completed event", ErrorClass: executor.ClassUnknown},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.res
			classify(&res, tc.spec, tc.r, tc.streamed)
			if res.Outcome != tc.want.Outcome || res.Error != tc.want.Error || res.ErrorClass != tc.want.ErrorClass {
				t.Errorf("classify = {%s %q %s}, want {%s %q %s}", res.Outcome, res.Error, res.ErrorClass,
					tc.want.Outcome, tc.want.Error, tc.want.ErrorClass)
			}
		})
	}
}
