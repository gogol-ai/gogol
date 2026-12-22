//go:build unix

package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
)

func liveRunnerYAML(program string) string {
	return `name: fake
prompt_via: stdin
custom_program: true
command: [` + program + `]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  cost: {path: total_cost_usd, where: {type: result}}
  live_usage:
    where: {type: assistant}
    id: message.id
    model: message.model
    input: message.usage.input_tokens
    output: message.usage.output_tokens
`
}

// The script prints recorded-shaped assistant lines slowly, then a result.
const slowAssistant = `cat >/dev/null
echo '{"type":"assistant","message":{"id":"m1","model":"m","usage":{"input_tokens":2,"output_tokens":16}}}'
sleep 0.2
echo '{"type":"assistant","message":{"id":"m2","model":"m","usage":{"input_tokens":2,"output_tokens":1}}}'
sleep 0.2
echo '{"type":"assistant","message":{"id":"m3","model":"m","usage":{"input_tokens":2,"output_tokens":1}}}'
sleep 0.2
echo '{"type":"result","result":"done","total_cost_usd":0.5,"usage":{"input_tokens":6,"output_tokens":78}}'`

// fakeMeter stops at its stopAt-th usage line (0: never) and records what
// it saw.
type fakeMeter struct {
	mu      sync.Mutex
	stopAt  int
	seen    []executor.LiveUsage
	ended   *executor.LiveUsage
	costRep bool
}

func (m *fakeMeter) Observe(u executor.LiveUsage) *executor.SpendStop {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seen = append(m.seen, u)
	if m.stopAt > 0 && len(m.seen) >= m.stopAt {
		return &executor.SpendStop{Limit: executor.SpendLimitTask, LimitMicros: 1, EstimateMicros: int64(len(m.seen))}
	}
	return nil
}

func (m *fakeMeter) End(u executor.LiveUsage, costReported bool) *executor.LiveMeter {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ended, m.costRep = &u, costReported
	return &executor.LiveMeter{ExcessMicros: 7}
}

func TestSpendStopOfAgentRun(t *testing.T) {
	prog := fakeAgent(t, slowAssistant)
	meter := &fakeMeter{stopAt: 2}
	o := executeReq(t, context.Background(), liveRunnerYAML(prog), "go", nil, nil, func(r *executor.Request) { r.Agent.Spend = meter })
	res := o.res
	if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassBudget || res.Agent.SpendStop == nil || res.Agent.SpendStop.EstimateMicros != 2 {
		t.Fatalf("res = %+v", res)
	}
	// Nothing from the partial stream.
	if res.Agent.CostUSD != nil || res.Agent.Usage != nil || res.Agent.SessionID != "" || res.Agent.Reply != "" {
		t.Errorf("read from the partial stream: %+v", res)
	}
	if meter.ended == nil || meter.costRep || meter.ended.Models["m"].Output < 17 {
		t.Errorf("meter end: %+v reported %v", meter.ended, meter.costRep)
	}
	if res.Agent.LiveMeter == nil || res.Agent.LiveMeter.ExcessMicros != 7 {
		t.Errorf("live meter = %+v", res.Agent.LiveMeter)
	}
	if !strings.Contains(o.files[KindNote], "gogol stopped the agent for its spending") {
		t.Errorf("notes: %q", o.files[KindNote])
	}

	// Without a meter the same script runs to its end.
	o = executeReq(t, context.Background(), liveRunnerYAML(prog), "go", nil, nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "done" || o.res.Agent.CostUSD == nil || o.res.Agent.SpendStop != nil || o.res.Agent.LiveMeter != nil {
		t.Fatalf("unmetered: %+v", o.res)
	}
	// A meter that never stops sees every line, and its end learns the cost
	// was reported.
	meter = &fakeMeter{}
	o = executeReq(t, context.Background(), liveRunnerYAML(prog), "go", nil, nil, func(r *executor.Request) { r.Agent.Spend = meter })
	if o.res.Outcome != executor.OutcomeSucceeded || len(meter.seen) != 3 || !meter.costRep || meter.ended.Models["m"] != (executor.LiveCounts{Input: 6, Output: 18}) {
		t.Fatalf("metered to the end: %+v, seen %d, %+v", o.res, len(meter.seen), meter.ended)
	}
	// A runner without live_usage is never metered.
	meter = &fakeMeter{stopAt: 1}
	noLive := strings.Split(liveRunnerYAML(prog), "  live_usage:")[0]
	o = executeReq(t, context.Background(), noLive, "go", nil, nil, func(r *executor.Request) { r.Agent.Spend = meter })
	if o.res.Outcome != executor.OutcomeSucceeded || len(meter.seen) != 0 || meter.ended != nil {
		t.Fatalf("runner without live usage: %+v", o.res)
	}
}

// A replay is never metered: two attempts replayed at the same time whose
// usage together would pass any limit are stopped by neither, and the meter
// sees nothing; what the recording's end says of the meter is passed on.
func TestReplayIsNeverMetered(t *testing.T) {
	stream := `{"type":"assistant","message":{"id":"m1","model":"m","usage":{"input_tokens":2000000,"output_tokens":16}}}` + "\n" +
		`{"type":"result","result":"done","total_cost_usd":0.5}` + "\n"
	meter := &fakeMeter{stopAt: 1}
	var wg sync.WaitGroup
	outs := make([]outcome, 2)
	for i := range outs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fr := &fakeReplayer{stdout: stream, outcome: executor.OutcomeSucceeded}
			outs[i] = executeReq(t, context.Background(), liveRunnerYAML("/nonexistent/agent"), "p", nil, &Executor{Replay: fr},
				func(r *executor.Request) { r.Agent.Spend = meter })
		}()
	}
	wg.Wait()
	for i, o := range outs {
		if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.SpendStop != nil || o.res.Agent.LiveMeter != nil || o.res.Agent.Reply != "done" {
			t.Errorf("replay %d: %+v", i, o.res)
		}
	}
	if len(meter.seen) != 0 || meter.ended != nil {
		t.Errorf("the meter saw %d lines, ended %v", len(meter.seen), meter.ended)
	}
}

// A usage line the program wrote without a newline before it timed out
// reaches the meter's end, so its excess counts it.
func TestTimedOutLastUsageLine(t *testing.T) {
	prog := fakeAgent(t, `cat >/dev/null
echo '{"type":"assistant","message":{"id":"m1","model":"m","usage":{"input_tokens":2,"output_tokens":1}}}'
printf '%s' '{"type":"assistant","message":{"id":"m2","model":"m","usage":{"input_tokens":5,"output_tokens":900}}}'
sleep 10`)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	meter := &fakeMeter{}
	o := executeReq(t, ctx, liveRunnerYAML(prog), "go", nil, nil, func(r *executor.Request) {
		r.Agent.Spend = meter
		r.KillGrace = 0
	})
	if o.res.Outcome != executor.OutcomeTimeout && o.res.Outcome != executor.OutcomeCancelled {
		t.Fatalf("outcome %s", o.res.Outcome)
	}
	if meter.ended == nil || meter.ended.Models["m"] != (executor.LiveCounts{Input: 7, Output: 901}) {
		t.Fatalf("meter end: %+v", meter.ended)
	}
}
