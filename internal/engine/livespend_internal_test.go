package engine

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// liveSpec is a runner whose live usage names models (withModel) or not,
// and that can pass a model.
func liveConfig(t testing.TB, withModel bool, model, capUSD string) map[string]string {
	t.Helper()
	y := `name: fake
custom_program: true
prompt_via: stdin
command: [fake, "{@model}"]
options:
  model: [--model, "{model}"]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  live_usage:
    where: {type: assistant}
    id: id
    input: u.in
    cache_read: u.cr
    cache_write: u.cw
    output: u.out
`
	if withModel {
		y += "    model: model\n"
	}
	s, err := runner.Decode(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(s)
	cfg := map[string]string{runner.ConfigRunnerSpec: string(b)}
	if model != "" {
		cfg[workflow.ConfigModel] = model
	}
	if capUSD != "" {
		cfg[workflow.ConfigMaxBudgetUSD] = capUSD
	}
	return cfg
}

func mu(v float64) micros { return toMicros(v) }

// usage of one model.
func one(model string, c executor.LiveCounts) executor.LiveUsage {
	return executor.LiveUsage{Models: map[string]executor.LiveCounts{model: c}, Lines: 1}
}

// "Live estimate from the operator's prices".
func TestLiveEstimate(t *testing.T) {
	t.Parallel()
	prices := map[string]workflow.TokenPrice{
		"m-small": {Input: 1_000_000, Output: 5_000_000},
		"m-large": {Input: 3_000_000, Output: 15_000_000},
	}
	u := executor.LiveUsage{Models: map[string]executor.LiveCounts{
		"m-large": {Input: 100000, Output: 2000},
		"m-small": {Input: 50000, Output: 1000},
	}}
	if got, notes := liveEstimate(prices, u, true, "", false); got != 385000 || notes.unknownModel || len(notes.unpricedModels) > 0 {
		t.Errorf("priced by the line's model: %d %+v", got, notes)
	}
	// Model without a price.
	got, notes := liveEstimate(prices, one("m-other", executor.LiveCounts{Input: 1e6, Output: 1e6}), true, "", false)
	if got != 0 || len(notes.unpricedModels) != 1 || notes.unpricedModels[0] != "m-other" {
		t.Errorf("unpriced model: %d %+v", got, notes)
	}
	// Cache price missing: input and output are priced, cache is noted.
	got, notes = liveEstimate(prices, one("m-large", executor.LiveCounts{Input: 1000, CacheRead: 50000, CacheWrite: 1, Output: 100}), true, "", false)
	if got != 4500 || strings.Join(notes.unpricedKinds["m-large"], ",") != "cache_read,cache_write" {
		t.Errorf("cache price missing: %d %+v", got, notes)
	}
	// A kind not reported is not noted.
	_, notes = liveEstimate(prices, one("m-large", executor.LiveCounts{Input: 1000, Output: 100}), true, "", false)
	if len(notes.unpricedKinds) != 0 {
		t.Errorf("kind not reported: %+v", notes)
	}
	// Mapping without a model: priced as the model an estimate would use.
	noModel := one("", executor.LiveCounts{Input: 100000, Output: 2000})
	if got, _ := liveEstimate(prices, noModel, false, "m-large", true); got != 330000 {
		t.Errorf("mapping without a model: %d", got)
	}
	// ... and none where an estimate has none.
	if got, notes := liveEstimate(prices, noModel, false, "", false); got != 0 || !notes.unknownModel {
		t.Errorf("no model passed: %d %+v", got, notes)
	}
	// Declared model missing on a line: never the task's model.
	if got, notes := liveEstimate(prices, noModel, true, "m-large", true); got != 0 || !notes.unknownModel {
		t.Errorf("declared model missing: %d %+v", got, notes)
	}
	// Beyond the range: the largest amount.
	huge := map[string]workflow.TokenPrice{"m": {Input: 1_000_000_000, Output: 1_000_000_000}}
	if got, _ := liveEstimate(huge, one("m", executor.LiveCounts{Input: runner.MaxUsageCount, Output: runner.MaxUsageCount}), true, "", false); got != math.MaxInt64 {
		t.Errorf("beyond the range: %d", got)
	}
}

// liveEstimate equals estimate whenever estimate gives a figure for one
// model, and never decreases when a count grows.
func TestLiveEstimateMatchesEstimate(t *testing.T) {
	t.Parallel()
	cr, cw := int64(125_000), int64(3_750_000)
	prices := map[string]workflow.TokenPrice{"m": {Input: 3_000_000, Output: 15_000_000, CacheRead: &cr, CacheWrite: &cw}}
	i64 := func(v int64) *int64 { return &v }
	for _, c := range []executor.LiveCounts{
		{Input: 4, CacheRead: 10124, CacheWrite: 2738, Output: 78},
		{Input: 1, Output: 1},
		{Input: 999_999, CacheRead: 7, Output: 333_333},
		{},
	} {
		want, ok := estimate(prices, "m", true, nil, &executor.Usage{Input: i64(c.Input), CacheRead: i64(c.CacheRead), CacheWrite: i64(c.CacheWrite), Output: i64(c.Output)})
		got, _ := liveEstimate(prices, one("m", c), true, "", false)
		if !ok || got != want {
			t.Errorf("%+v: live %d, estimate %d (%v)", c, got, want, ok)
		}
		prev := got
		for _, grow := range []executor.LiveCounts{{Input: 1}, {CacheRead: 1}, {CacheWrite: 1}, {Output: 1}} {
			c2 := executor.LiveCounts{Input: c.Input + grow.Input, CacheRead: c.CacheRead + grow.CacheRead,
				CacheWrite: c.CacheWrite + grow.CacheWrite, Output: c.Output + grow.Output}
			if g, _ := liveEstimate(prices, one("m", c2), true, "", false); g < prev {
				t.Errorf("%+v -> %+v: fell from %d to %d", c, c2, prev, g)
			}
		}
	}
}

// pricesPerMicro make one input token cost one micro-USD, so that a usage's
// input count is its estimate in micro-USD.
var pricesPerMicro = map[string]workflow.TokenPrice{"m": {Input: 1_000_000, Output: 0}}

func costOf(v float64) executor.LiveUsage {
	return one("m", executor.LiveCounts{Input: int64(mu(v))})
}

func newLive(limit float64, spent, excess float64) *liveSpend {
	return newLiveSpend(testRunners(), pricesPerMicro, BudgetLimits{SpendUSD: limit}, Budget{spent: mu(spent)}, mu(excess))
}

func agentTask(t testing.TB, cfg map[string]string) workflow.Task {
	return workflow.Task{ID: "x", Executor: workflow.ExecutorAgent, Config: cfg}
}

// "Stop at the task's cap".
func TestStopAtTaskCap(t *testing.T) {
	t.Parallel()
	ls := newLive(0, 0, 0)
	m := ls.attempt(1, agentTask(t, liveConfig(t, true, "", "2"))).workMeter()
	if m == nil {
		t.Fatal("not metered")
	}
	if s := m.Observe(costOf(1.96)); s != nil {
		t.Fatalf("stopped at 1.96: %+v", s)
	}
	if s := m.Observe(costOf(2)); s != nil {
		t.Fatalf("stopped at exactly the cap: %+v", s)
	}
	s := m.Observe(costOf(2.03))
	if s == nil || s.Limit != executor.SpendLimitTask || s.LimitMicros != 2_000_000 || s.EstimateMicros != 2_030_000 {
		t.Fatalf("stop = %+v", s)
	}
	// Review metered on its own: 0.30 of its cap 0.5 goes on, though the
	// work cost 1.80.
	task := agentTask(t, liveConfig(t, true, "", "2"))
	task.Review = &workflow.Review{Config: liveConfig(t, true, "", "0.5")}
	as := ls.attempt(2, task)
	cost := 1.80
	rm := as.reviewMeter(task, &cost)
	if rm == nil || rm.Observe(costOf(0.30)) != nil {
		t.Fatal("review stopped on the work's cost")
	}
	if s := rm.Observe(costOf(0.52)); s == nil || s.Limit != executor.SpendLimitTask || s.LimitMicros != 500_000 {
		t.Fatalf("review stop = %+v", s)
	}
}

// Not metered: a runner without live usage, or no limit at all.
func TestMeterNeedsRunnerAndLimit(t *testing.T) {
	t.Parallel()
	ls := newLive(0, 0, 0)
	if m := ls.attempt(1, agentTask(t, liveConfig(t, true, "", ""))).workMeter(); m != nil {
		t.Error("metered without a cap or a run limit")
	}
	if m := ls.attempt(2, agentTask(t, map[string]string{workflow.ConfigMaxBudgetUSD: "2"})).workMeter(); m != nil {
		t.Error("metered without a runner")
	}
	ls = newLive(10, 0, 0)
	if m := ls.attempt(3, agentTask(t, liveConfig(t, true, "", ""))).workMeter(); m == nil {
		t.Error("not metered under a run limit")
	}
}

// "Stop at the run's limit".
func TestStopAtRunLimit(t *testing.T) {
	t.Parallel()
	ls := newLive(20, 16.30, 0)
	cfg := liveConfig(t, true, "", "2")
	a := ls.attempt(1, agentTask(t, cfg)).workMeter()
	b := ls.attempt(2, agentTask(t, cfg)).workMeter()
	if a.Observe(costOf(1.90)) != nil || b.Observe(costOf(1.75)) != nil {
		t.Fatal("stopped before the limit was passed")
	}
	s := b.Observe(costOf(1.85))
	if s == nil || s.Limit != executor.SpendLimitRun || s.LimitMicros != 20_000_000 || s.SpentMicros != 16_300_000 ||
		s.RunningMicros != 3_750_000 || s.EstimateMicros != 1_850_000 {
		t.Fatalf("stop = %+v", s)
	}
	// Only the run whose line crossed is stopped: a's next line decides a.
	if a.Observe(costOf(1.90)) == nil {
		t.Error("a's own next line goes on although the run is still over")
	}

	// Within the reservation: 14 + 3 x 2 is the limit, never above it.
	ls = newLive(20, 14, 0)
	for i := range 3 {
		m := ls.attempt(int64(i+1), agentTask(t, cfg)).workMeter()
		if s := m.Observe(costOf(2)); s != nil {
			t.Fatalf("within the reservation: %+v", s)
		}
	}

	// Limit raised on resume: the limit in force is the one given.
	ls = newLiveSpend(testRunners(), pricesPerMicro, EffectiveLimits(runmodel.RunRecord{MaxSpendUSD: ptr(40.0)}, &workflow.Workflow{MaxSpendUSD: 20}), Budget{spent: mu(30)}, 0)
	m := ls.attempt(1, agentTask(t, cfg)).workMeter()
	if m.Observe(costOf(1.9)) != nil {
		t.Error("compared with the snapshot's limit, not the one given on resume")
	}

	// An unmetered attempt beside a metered one adds nothing while it runs.
	ls = newLive(4, 0, 0)
	ls.attempt(1, agentTask(t, map[string]string{workflow.ConfigMaxBudgetUSD: "2"}))
	m = ls.attempt(2, agentTask(t, cfg)).workMeter()
	if m.Observe(costOf(2)) != nil {
		t.Error("an unmetered attempt counted")
	}
}

func ptr[T any](v T) *T { return &v }

// "What the run's limit is compared with" and "Measured excess is recorded".
func TestRunLimitKeepsOvershoot(t *testing.T) {
	t.Parallel()
	cfg := liveConfig(t, true, "", "5")
	ls := newLive(10, 0, 0)
	b := Budget{}
	task := agentTask(t, cfg)
	asA, asB := ls.attempt(1, task), ls.attempt(2, task)
	a, bm := asA.workMeter(), asB.workMeter()
	if a.Observe(costOf(4)) != nil || bm.Observe(costOf(3)) != nil {
		t.Fatal("stopped early")
	}
	// A is stopped at its cap at 8 and ends without a reported cost.
	if s := a.Observe(costOf(8)); s == nil || s.Limit != executor.SpendLimitTask {
		t.Fatalf("A not stopped at its cap: %+v", s)
	}
	lm := a.End(costOf(8), false)
	if lm == nil || lm.ExcessMicros != 3_000_000 {
		t.Fatalf("A's excess = %+v", lm)
	}
	b.startAttempt(task)
	b.startAttempt(task)
	b.endAttempt(task, nil, nil, false)
	ls.endAttempt(1, b.spent, micros(lm.ExcessMicros))
	// 5 + 3 + 3 > 10: B is stopped by its next line.
	s := bm.Observe(costOf(3))
	if s == nil || s.Limit != executor.SpendLimitRun || s.SpentMicros != 5_000_000 || s.ExcessMicros != 3_000_000 || s.RunningMicros != 3_000_000 {
		t.Fatalf("B = %+v", s)
	}

	// A reported cost replaces the estimate: no excess.
	m := ls.attempt(3, task).workMeter()
	m.Observe(costOf(5.40))
	if lm := m.End(costOf(5.40), true); lm != nil && lm.ExcessMicros != 0 {
		t.Errorf("excess with a reported cost: %+v", lm)
	}
	// Below its cap: none.
	m = ls.attempt(4, task).workMeter()
	m.Observe(costOf(3.10))
	if lm := m.End(costOf(3.10), false); lm != nil && lm.ExcessMicros != 0 {
		t.Errorf("excess below the cap: %+v", lm)
	}

	// An earlier attempt of unknown cost counts as its cap in spent.
	ls = newLive(14, 12.50, 0) // 10.00 (timed out, cap 10) + 2.50 reported
	m = ls.attempt(1, agentTask(t, liveConfig(t, true, "", "2"))).workMeter()
	if s := m.Observe(costOf(1.60)); s == nil || s.Limit != executor.SpendLimitRun {
		t.Errorf("not stopped for the run's limit: %+v", s)
	}
}

// "Live figure of a running attempt".
func TestLiveFigureOfReview(t *testing.T) {
	t.Parallel()
	codex := map[string]string{workflow.ConfigMaxBudgetUSD: "2"} // no live usage
	claude := liveConfig(t, true, "", "")

	// Unmetered work that reported 1.40, metered review at 0.20: 1.60.
	ls := newLive(10, 0, 0)
	task := agentTask(t, codex)
	task.Review = &workflow.Review{Config: liveConfig(t, true, "", "0.5")}
	as := ls.attempt(1, task)
	if as.workMeter() != nil {
		t.Fatal("codex work metered")
	}
	cost := 1.40
	rm := as.reviewMeter(task, &cost)
	rm.Observe(costOf(0.20))
	if got := ls.figures[1]; got != mu(1.60) {
		t.Errorf("figure = %v, want 1.60", got.usd())
	}

	// Review stopped for the run's limit by its work's cost.
	ls = newLive(10, 8, 0)
	task = agentTask(t, liveConfig(t, true, "", "1.5"))
	task.Review = &workflow.Review{Config: liveConfig(t, true, "", "0.5")}
	as = ls.attempt(1, task)
	cost = 1.90
	rm = as.reviewMeter(task, &cost)
	if s := rm.Observe(costOf(0.11)); s == nil || s.Limit != executor.SpendLimitRun {
		t.Fatalf("review not stopped: %+v", s)
	}

	// Work without a reported cost: the larger of its cap and its estimate.
	ls = newLive(100, 0, 0)
	task = agentTask(t, liveConfig(t, true, "", "2"))
	task.Review = &workflow.Review{Config: claude}
	as = ls.attempt(1, task)
	as.workMeter().Observe(costOf(0.90))
	rm = as.reviewMeter(task, nil)
	rm.Observe(costOf(0.20))
	if got := ls.figures[1]; got != mu(2.20) {
		t.Errorf("figure = %v, want 2.20", got.usd())
	}
	// Above its cap the estimate is the base.
	ls = newLive(100, 0, 0)
	as = ls.attempt(1, task)
	as.workMeter().Observe(costOf(2.5))
	as.reviewMeter(task, nil).Observe(costOf(0.20))
	if got := ls.figures[1]; got != mu(2.70) {
		t.Errorf("figure = %v, want 2.70", got.usd())
	}
}

// The sequence of decisions line by line on a recorded stream, and on one
// that names two models for a message: a stop taken on a line is not
// contradicted by a later figure.
func TestStopDecisionSequence(t *testing.T) {
	t.Parallel()
	prices := map[string]workflow.TokenPrice{"m-large": {Input: 3_000_000, Output: 15_000_000}, "m-small": {Input: 1_000_000, Output: 5_000_000}}
	ls := newLiveSpend(testRunners(), prices, BudgetLimits{}, Budget{}, 0)
	m := ls.attempt(1, agentTask(t, liveConfig(t, true, "", "0.5"))).workMeter()
	data := strings.Join([]string{
		`{"type":"assistant","id":"m1","model":"m-large","u":{"in":200000,"out":0}}`,
		`{"type":"assistant","id":"m1","model":"m-small","u":{"in":200000,"out":10}}`,
	}, "\n") + "\n"
	s, _ := runner.Decode(strings.NewReader("name: fake\ncustom_program: true\nprompt_via: stdin\ncommand: [fake]\noutput:\n  format: jsonl\n  text: {path: result, where: {type: result}}\n  live_usage: {where: {type: assistant}, id: id, model: model, input: u.in, output: u.out}\n"))
	r := runner.NewStreamReader(s.Output, 0)
	var stops []*executor.SpendStop
	r.OnLiveUsage(func(u executor.LiveUsage) { stops = append(stops, m.Observe(u)) })
	r.Write([]byte(data))
	if len(stops) != 2 || stops[0] == nil || stops[0].EstimateMicros != 600_000 {
		t.Fatalf("first line: %+v", stops)
	}
	if stops[1] == nil || stops[1].EstimateMicros < stops[0].EstimateMicros {
		t.Errorf("second line contradicts the stop: %+v", stops[1])
	}
	u, _ := r.LiveUsage()
	if lm := m.End(u, false); lm == nil || !lm.ModelConflict || lm.ExcessMicros != 100_150 {
		t.Errorf("end = %+v", lm)
	}

	// The recorded claude stream, priced per line: the decision sequence
	// never goes from stop back to go once the cap is passed.
	cl, _ := runner.New("", "").Resolve("claude")
	b, _ := json.Marshal(cl.Spec)
	cfg := map[string]string{runner.ConfigRunnerSpec: string(b), workflow.ConfigMaxBudgetUSD: "0.0005"}
	cr, cw := int64(100_000), int64(1_250_000)
	ls = newLiveSpend(testRunners(), map[string]workflow.TokenPrice{"claude-haiku-5-5": {Input: 1_000_000, Output: 5_000_000, CacheRead: &cr, CacheWrite: &cw}}, BudgetLimits{}, Budget{}, 0)
	m = ls.attempt(1, agentTask(t, cfg)).workMeter()
	r = runner.NewStreamReader(cl.Spec.Output, 0)
	var seq []bool
	r.OnLiveUsage(func(u executor.LiveUsage) { seq = append(seq, m.Observe(u) != nil) })
	r.Write(readFixture(t, "claude-stream-resume.jsonl"))
	// Message 1: 2 in, 3761 read, 2602 written, 16 out = 0.0036345 > 0.0005.
	if len(seq) != 2 || !seq[0] || !seq[1] {
		t.Errorf("decisions = %v", seq)
	}
}

// Meters observing concurrently while the coordinator changes spent.
func TestMetersConcurrently(t *testing.T) {
	t.Parallel()
	ls := newLive(1000, 0, 0)
	cfg := liveConfig(t, true, "", "100")
	var wg sync.WaitGroup
	for i := range 8 {
		m := ls.attempt(int64(i+1), agentTask(t, cfg)).workMeter()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 200 {
				m.Observe(costOf(float64(j) / 100))
			}
			m.End(costOf(2), false)
		}()
	}
	for i := range 200 {
		ls.endAttempt(int64(100+i), mu(float64(i)), 0)
		_ = ls.fits(BudgetLimits{SpendUSD: 1000}, Budget{spent: mu(float64(i))}, agentTask(t, cfg))
	}
	wg.Wait()
}

// "Amounts too large to hold" and task 5.7's bounds.
func TestAmountsTooLarge(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   float64
		want micros
	}{
		{9.223372036854e12, toMicros(9.223372036854e12)},
		{9.3e12, maxMicros},
		{math.Inf(1), maxMicros},
		{math.NaN(), maxMicros},
		{-1, 0},
		{2.03, 2_030_000},
	} {
		if got := toMicros(c.in); got != c.want {
			t.Errorf("toMicros(%v) = %d, want %d", c.in, got, c.want)
		}
	}
	if satAdd(maxMicros, 1) != maxMicros || satAdd(maxMicros/2, maxMicros/2, 5) != maxMicros || satAdd(1, 2) != 3 {
		t.Error("satAdd wraps")
	}
	// An estimate beyond the range stops at the cap.
	huge := map[string]workflow.TokenPrice{"m": {Input: 1_000_000_000, Output: 1_000_000_000}}
	ls := newLiveSpend(testRunners(), huge, BudgetLimits{}, Budget{}, 0)
	m := ls.attempt(1, agentTask(t, liveConfig(t, true, "", "2"))).workMeter()
	s := m.Observe(one("m", executor.LiveCounts{Input: runner.MaxUsageCount, Output: runner.MaxUsageCount}))
	if s == nil || s.Limit != executor.SpendLimitTask || s.EstimateMicros != math.MaxInt64 {
		t.Fatalf("beyond the range: %+v", s)
	}
	// A sum beyond the range passes the run's limit and refuses a start;
	// nothing wraps to a small or negative figure.
	ls = newLiveSpend(testRunners(), pricesPerMicro, BudgetLimits{SpendUSD: 1e9}, Budget{spent: maxMicros - 10}, maxMicros-10)
	m = ls.attempt(1, agentTask(t, liveConfig(t, true, "", "2"))).workMeter()
	if s := m.Observe(costOf(0.5)); s == nil || s.Limit != executor.SpendLimitRun || s.SpentMicros <= 0 {
		t.Fatalf("sum beyond the range: %+v", s)
	}
	if r := ls.fits(BudgetLimits{SpendUSD: 1e9}, Budget{spent: maxMicros - 10}, agentTask(t, liveConfig(t, true, "", "2"))); r == nil {
		t.Error("a start fits a sum beyond the range")
	}
	// A limit at the top of the range: nothing wraps.
	ls = newLiveSpend(testRunners(), pricesPerMicro, BudgetLimits{SpendUSD: math.Inf(1)}, Budget{}, 0)
	m = ls.attempt(1, agentTask(t, liveConfig(t, true, "", "2"))).workMeter()
	if s := m.Observe(costOf(1)); s != nil {
		t.Errorf("an infinite limit stops: %+v", s)
	}
	// A limit that is itself the largest amount is passed by a sum that
	// saturated, at the run's limit, at a cap and before a start.
	big := BudgetLimits{SpendUSD: 1e300}
	ls = newLiveSpend(testRunners(), huge, big, Budget{}, 0)
	m = ls.attempt(1, agentTask(t, liveConfig(t, true, "", ""))).workMeter() // no cap: only the run's limit can stop it
	if s := m.Observe(one("m", executor.LiveCounts{Input: runner.MaxUsageCount, Output: runner.MaxUsageCount})); s == nil || s.Limit != executor.SpendLimitRun {
		t.Errorf("a saturated sum does not pass a limit of the largest amount: %+v", s)
	}
	ls = newLiveSpend(testRunners(), huge, BudgetLimits{}, Budget{}, 0)
	m = ls.attempt(1, agentTask(t, liveConfig(t, true, "", "1e300"))).workMeter()
	if s := m.Observe(one("m", executor.LiveCounts{Input: runner.MaxUsageCount, Output: runner.MaxUsageCount})); s == nil || s.Limit != executor.SpendLimitTask {
		t.Errorf("a saturated estimate does not pass a cap of the largest amount: %+v", s)
	}
	ls = newLiveSpend(testRunners(), pricesPerMicro, big, Budget{spent: maxMicros}, 1)
	if r := ls.fits(big, Budget{spent: maxMicros}, agentTask(t, liveConfig(t, true, "", "2"))); r == nil {
		t.Error("a start fits a saturated sum under a limit of the largest amount")
	}
	if r := budgetFits(big, Budget{spent: maxMicros}, agentTask(t, liveConfig(t, true, "", "2"))); r == nil {
		t.Error("budgetFits lets a start through a saturated sum")
	}
	// The budget saturates: nothing it adds wraps, a negative cost is no
	// cost, and taking a reservation back from a saturated figure keeps it.
	var b Budget
	for _, c := range []float64{1e20, 9e12, 9e12} {
		b.addSpent(0, &c)
	}
	if b.spent != maxMicros || b.unknown {
		t.Errorf("spent = %d unknown %v", b.spent, b.unknown)
	}
	neg := -5.0
	b = Budget{}
	b.addSpent(toMicros(2), &neg)
	if b.spent != toMicros(2) || !b.unknown {
		t.Errorf("negative cost: spent = %d unknown %v", b.spent, b.unknown)
	}
	if satSub(maxMicros, 5) != maxMicros || satSub(3, 5) != 0 || satSub(5, 3) != 2 {
		t.Error("satSub")
	}
	// A cap that does not fit is the largest amount, never wrapped.
	if got := toMicros(capUSD(map[string]string{workflow.ConfigMaxBudgetUSD: "1e400"})); got != maxMicros {
		t.Errorf("cap 1e400 = %d", got)
	}
}

// "No start after a measured overshoot".
func TestStartAfterOvershoot(t *testing.T) {
	t.Parallel()
	cfg := liveConfig(t, true, "", "2")
	b := Budget{spent: mu(5)}
	ls := newLiveSpend(testRunners(), pricesPerMicro, BudgetLimits{SpendUSD: 10}, b, mu(7))
	r := ls.fits(BudgetLimits{SpendUSD: 10}, b, agentTask(t, cfg))
	if r == nil || r.Kind != runmodel.RefusedSpend || r.ExcessUSD != 7 || r.SpentUSD != 5 || r.NeededUSD != 2 {
		t.Fatalf("refusal = %+v", r)
	}
	if !strings.Contains(r.String(), "7.00 measured above the caps") {
		t.Errorf("text = %q", r.String())
	}
	// Unmetered tasks too.
	if ls.fits(BudgetLimits{SpendUSD: 10}, b, agentTask(t, map[string]string{workflow.ConfigMaxBudgetUSD: "2"})) == nil {
		t.Error("an unmetered task starts")
	}
	// A higher limit covers it.
	if r := ls.fits(BudgetLimits{SpendUSD: 14}, b, agentTask(t, cfg)); r != nil {
		t.Errorf("refused under 14: %+v", r)
	}
	// No excess: nothing added.
	ls = newLiveSpend(testRunners(), pricesPerMicro, BudgetLimits{SpendUSD: 10}, b, 0)
	if r := ls.fits(BudgetLimits{SpendUSD: 10}, Budget{spent: mu(9.5)}, agentTask(t, cfg)); r != nil {
		t.Errorf("refused without an excess: %+v", r)
	}
}

// The measured excess is derived from the completion events: the first
// event with an outcome of each attempt.
func TestMeasuredExcessFromEvents(t *testing.T) {
	t.Parallel()
	ev := func(task, typ string, d map[string]any) runmodel.EventRecord {
		b, _ := json.Marshal(d)
		return runmodel.EventRecord{TaskID: task, Type: typ, Payload: string(b)}
	}
	evs := []runmodel.EventRecord{
		ev("a", "task.running", map[string]any{"attempt": 1}),
		ev("a", "task.failed", map[string]any{"attempt": 1, "outcome": "timeout", runmodel.EventLiveMeter: map[string]any{"excess_usd": 1.2}}),
		ev("a", "task.failed", map[string]any{"attempt": 1, "outcome": "failed", runmodel.EventLiveMeter: map[string]any{"excess_usd": 99}}),
		ev("b", "task.needs_human", map[string]any{"attempt": 1, "outcome": "failed",
			runmodel.EventLiveMeter: map[string]any{"excess_usd": 0.5}, runmodel.EventReviewLiveMeter: map[string]any{"excess_usd": 0.25}}),
		ev("", "run.started", map[string]any{"outcome": "x"}),
	}
	if got := measuredExcess(evs); got != mu(1.95) {
		t.Errorf("excess = %v, want 1.95", got.usd())
	}
}

func readFixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "runner", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}
