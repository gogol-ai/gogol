//go:build unix

package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
)

// The runner YAML ends with options; usage goes into output, so the
// mapping is spliced before options.
func withUsage(program string) string {
	y := streamRunner(program)
	i := strings.Index(y, "options:")
	return y[:i] + `  usage:
    input: {path: usage.input_tokens, where: {type: result}}
    cache_read: {path: usage.cache_read_input_tokens, where: {type: result}}
    cache_write: {path: usage.cache_creation_input_tokens, where: {type: result}}
    output: {path: usage.output_tokens, where: {type: result}}
` + y[i:]
}

// Usage is copied from the fake runner's stream.
func TestUsageCopied(t *testing.T) {
	result := `{"type":"result","is_error":false,"result":"done","session_id":"s-1","total_cost_usd":0.5,"usage":{"input_tokens":18,"cache_read_input_tokens":170243,"cache_creation_input_tokens":26133,"output_tokens":6651}}`
	agent := fakeAgent(t, `cat >/dev/null; echo '`+initLine+`'; echo '`+result+`'`)
	o := execute(t, context.Background(), withUsage(agent), "p", nil, nil)
	u := o.res.Agent.Usage
	if o.res.Outcome != executor.OutcomeSucceeded || u == nil || *u.Input != 18 || *u.CacheRead != 170243 || *u.CacheWrite != 26133 || *u.Output != 6651 || u.Reasoning != nil {
		t.Fatalf("res = %+v usage %+v", o.res, u)
	}
}

// A bad usage value gives a note and no usage; the attempt still succeeds.
func TestUsageUnreadableNote(t *testing.T) {
	result := `{"type":"result","is_error":false,"result":"done","session_id":"s-1","usage":{"input_tokens":18,"output_tokens":12.5}}`
	agent := fakeAgent(t, `cat >/dev/null; echo '`+result+`'`)
	o := execute(t, context.Background(), withUsage(agent), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Usage != nil || !strings.Contains(o.files[KindNote], "output.usage.output") {
		t.Fatalf("res = %+v notes %q", o.res, o.files[KindNote])
	}
}

// A continued cost_scope: session attempt is charged the cost increase, but
// its usage is copied as reported.
func TestUsageContinuedSessionAsReported(t *testing.T) {
	result := `{"type":"result","is_error":false,"result":"hi","session_id":"s-1","total_cost_usd":0.00125354,"usage":{"input_tokens":4,"cache_read_input_tokens":10124,"cache_creation_input_tokens":2738,"output_tokens":78}}`
	agent := fakeAgent(t, `cat >/dev/null; echo '`+result+`'`)
	counted := 0.0005653
	o := executeReq(t, context.Background(), withUsage(agent), "Do it.", map[string]string{runner.ConfigFollowupPrompt: "Again."}, nil,
		func(r *executor.Request) {
			r.Attempt, r.Iteration, r.Agent.ContinueSession, r.Agent.Feedback, r.Agent.SessionCostUSD = 2, 2, "s-1", "fb\n", &counted
		})
	if o.res.Agent.CostUSD == nil || *o.res.Agent.CostUSD != 0.00068824 || o.res.Agent.Usage == nil || *o.res.Agent.Usage.Output != 78 || *o.res.Agent.Usage.Input != 4 {
		t.Fatalf("cost %v usage %+v", o.res.Agent.CostUSD, o.res.Agent.Usage)
	}
}

// A stopped attempt has no reply to read: no usage.
func TestUsageTimeoutUnknown(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo '{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}'; sleep 5`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o := execute(t, ctx, withUsage(agent), "p", nil, nil)
	if o.res.Agent.Usage != nil {
		t.Fatalf("usage %+v", o.res.Agent.Usage)
	}
}
