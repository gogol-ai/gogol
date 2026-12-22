//go:build unix

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
)

func rateLimitRunner(program, format string) string {
	return `name: fake
prompt_via: stdin
custom_program: true
command: [` + program + `]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  error: {path: is_error, where: {type: result}}
  classes:
    - {path: status, where: {type: result}, equals: "429", class: rate_limited}
  reset_at: {path: info.reset, where: {type: limit, info.status: rejected}, format: ` + format + `}
`
}

// A rate-limited reply carries its reset time; an unreadable one gives none
// and a note; a success never has one.
func TestRateLimitedResetTime(t *testing.T) {
	limited := func(v string) string {
		return `cat >/dev/null; echo '{"type":"limit","info":{"status":"rejected","reset":` + v + `}}'; echo '{"type":"result","result":"limit","is_error":true,"status":429}'; exit 1`
	}
	before := time.Now()
	o := execute(t, context.Background(), rateLimitRunner(fakeAgent(t, limited("600")), "seconds"), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassRateLimited || o.res.ResetAt == nil {
		t.Fatalf("res = %+v", o.res)
	}
	if d := o.res.ResetAt.Sub(o.res.FinishedAt); d != 10*time.Minute || o.res.ResetAt.Before(before) {
		t.Errorf("reset %v is %v after the end %v", o.res.ResetAt, d, o.res.FinishedAt)
	}

	o = execute(t, context.Background(), rateLimitRunner(fakeAgent(t, limited(`"soon"`)), "unix"), "p", nil, nil)
	if o.res.ErrorClass != executor.ClassRateLimited || o.res.ResetAt != nil || !strings.Contains(o.files[KindNote], "rate-limit reset time") {
		t.Fatalf("unreadable: res = %+v notes = %q", o.res, o.files[KindNote])
	}

	ok := `cat >/dev/null; echo '{"type":"limit","info":{"status":"rejected","reset":600}}'; echo '{"type":"result","result":"done","is_error":false,"status":200}'`
	o = execute(t, context.Background(), rateLimitRunner(fakeAgent(t, ok), "seconds"), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.ResetAt != nil {
		t.Fatalf("success: res = %+v", o.res)
	}
}
