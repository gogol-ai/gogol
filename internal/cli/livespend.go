//go:build unix

package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// liveEstimateNote marks a figure of the live spend stop as gogol's.
const liveEstimateNote = "gogol's estimate from the stream's token usage and execution.token_prices"

// stopText describes a spend stop for logs: the limit passed, the live
// estimate, and that the run counts at its cap (capUSD, the work's or the
// review's).
func stopText(d runmodel.SpendStopDetail, capUSD float64) string {
	var s string
	if d.Limit == executor.SpendLimitRun {
		s = fmt.Sprintf("gogol stopped it for the run's spend limit %s", money(d.LimitUSD))
		if d.SpentUSD != nil && d.ExcessUSD != nil && d.RunningUSD != nil {
			s += fmt.Sprintf(": %s spent + %s measured excess + %s live in running attempts passed it",
				money(*d.SpentUSD), money(*d.ExcessUSD), money(*d.RunningUSD))
		}
		s += fmt.Sprintf("; its own live estimate was %s (%s)", money(d.EstimateUSD), liveEstimateNote)
	} else {
		s = fmt.Sprintf("gogol stopped it at its max_budget_usd %s: its live estimate was %s (%s)",
			money(d.LimitUSD), money(d.EstimateUSD), liveEstimateNote)
	}
	if capUSD > 0 {
		s += fmt.Sprintf("; it counts as its cap, %s, in the run budget", money(capUSD))
	}
	return s
}

var kindNames = map[string]string{"input": "input", "cache_read": "cache read", "cache_write": "cache write", "output": "output"}

// meterNotes are the sentences of what a meter could not see, for logs and
// status; none for nil.
func meterNotes(m *runmodel.LiveMeterDetail) []string {
	if m == nil {
		return nil
	}
	var out []string
	if m.NoUsage {
		out = append(out, "no live usage was read from its stream: it ran without a working live spend stop")
	}
	for _, model := range m.UnpricedModels {
		out = append(out, fmt.Sprintf("tokens of %s were not priced (no entry in execution.token_prices) and not metered", model))
	}
	models := make([]string, 0, len(m.UnpricedKinds))
	for model := range m.UnpricedKinds {
		models = append(models, model)
	}
	sort.Strings(models)
	for _, model := range models {
		var kinds []string
		for _, k := range m.UnpricedKinds[model] {
			if n, ok := kindNames[k]; ok {
				kinds = append(kinds, n)
			} else {
				kinds = append(kinds, k)
			}
		}
		out = append(out, fmt.Sprintf("%s tokens of %s were not priced (no price in execution.token_prices) and not metered", joinAnd(kinds), model))
	}
	if m.UnknownModel {
		out = append(out, "tokens of messages that named no model were not priced and not metered")
	}
	partial := false
	if m.ModelConflict {
		out = append(out, "a message named its model in conflict; its tokens were priced as the first name it gave")
		partial = true
	}
	if n := m.DiscardedUsageLines; n > 0 {
		out = append(out, fmt.Sprintf("%s with usage that could not be read (no message id, or a count that is not a whole number) were not metered", countNoun(n, "line")))
		partial = true
	}
	if n := m.UnreadableStreamLines; n > 0 {
		out = append(out, fmt.Sprintf("%s of the stream could not be read (not JSON, or over the line limit)", countNoun(n, "line")))
		partial = true
	}
	if partial {
		out = append(out, "the live spend stop saw only part of its spending")
	}
	return out
}

// joinAnd joins words as "a", "a and b", "a, b and c".
func joinAnd(ws []string) string {
	if len(ws) <= 1 {
		return strings.Join(ws, "")
	}
	return strings.Join(ws[:len(ws)-1], ", ") + " and " + ws[len(ws)-1]
}

// stopHint is the command that continues after a spend stop of task (the
// attempt's or its review's), with what the operator should know: a retry
// keeps the cap and the prices; at the run's limit, a limit that covers
// spent, reserved, the measured excess and the task's next attempt.
func stopHint(runID, task string, d runmodel.SpendStopDetail, b engine.Budget, excessUSD, attemptCapUSD float64) string {
	if d.Limit == executor.SpendLimitRun {
		need := math.Ceil((b.Spent()+b.Reserved()+excessUSD+attemptCapUSD)*100-1e-6) / 100
		return fmt.Sprintf("gogol resume %s --max-spend-usd <at least %s> --retry %s", runID, money(need), task)
	}
	return fmt.Sprintf("gogol resume %s --retry %s   # the retry keeps the cap of %s and the token prices the run stored when it started; another cap takes a new run",
		runID, task, money(d.LimitUSD))
}

// stoppedTask is a task whose latest attempt or review gogol stopped for
// its spending, with the caps its next attempt counts.
type stoppedTask struct {
	task   string
	stop   runmodel.SpendStopDetail
	capUSD float64
}

// taskDef is task's definition in the run's snapshot; zero when none.
func taskDef(run runmodel.RunRecord, taskID string) workflow.Task {
	var wf workflow.Workflow
	if json.Unmarshal(run.Snapshot, &wf) != nil {
		return workflow.Task{}
	}
	t, _ := wf.Task(taskID)
	return t
}
