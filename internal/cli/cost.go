//go:build unix

package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// costTotal sums reported attempt costs and estimated ones; a
// cost neither reported nor estimated is unknown, never zero, and makes the
// total a lower bound. It also sums the token usage of the agent runs it
// counts, and how many reported none.
type costTotal struct {
	sum       float64
	unknown   bool
	estimated bool
	tokens    tokenTotal
}

// tokenTotal sums known token usage over agent runs (attempts and reviews).
type tokenTotal struct {
	input, cacheRead, cacheWrite, output int64
	reported, missing                    int
	cacheKnown                           bool
	// inputPartial, outputPartial and cachePartial: a run that reported
	// usage left that count unknown (or, for the cache, left the cache read
	// unknown while another run knew it), so the sum is a lower bound.
	inputPartial, outputPartial, cachePartial bool
}

func (t *tokenTotal) add(u *executor.Usage) {
	if u == nil {
		t.missing++
		return
	}
	t.reported++
	t.inputPartial = t.inputPartial || u.Input == nil
	t.outputPartial = t.outputPartial || u.Output == nil
	if t.reported > 1 && t.cacheKnown != (u.CacheRead != nil) {
		t.cachePartial = true
	}
	t.input += tokens(u.Input)
	t.cacheRead += tokens(u.CacheRead)
	t.cacheWrite += tokens(u.CacheWrite)
	t.output += tokens(u.Output)
	t.cacheKnown = t.cacheKnown || u.CacheRead != nil
}

// lowerBound marks a sum that leaves out a count some run did not report.
func lowerBound(s string, partial bool) string {
	if partial {
		return "≥" + s
	}
	return s
}

// String is the run's Tokens line, e.g. "196.4k in (170.2k cached, 26.1k
// cache write) / 6.7k out"; empty when no agent run reported usage.
func (t tokenTotal) String() string {
	if t.reported == 0 {
		return ""
	}
	line := tokenLineBounds(t.input, t.cacheRead, t.cacheWrite, t.output, t.cacheKnown,
		t.inputPartial || t.cachePartial, t.outputPartial, t.cachePartial)
	switch t.missing {
	case 0:
	case 1:
		line += "; 1 agent run reported no usage"
	default:
		line += fmt.Sprintf("; %d agent runs reported no usage", t.missing)
	}
	return line
}

// tokens is a known token count, or 0 for an unknown one.
func tokens(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// tokenLine formats token counts: "in" is every input token,
// cached included; "cached" is the cache read, shown when known; cache write
// only above zero.
func tokenLine(input, cacheRead, cacheWrite, output int64, cacheKnown bool) string {
	return tokenLineBounds(input, cacheRead, cacheWrite, output, cacheKnown, false, false, false)
}

// tokenLineBounds is tokenLine for a sum over several runs: inPartial,
// outPartial and cachePartial mark a figure that is only a lower bound
// because some run did not report that count, shown as "≥".
func tokenLineBounds(input, cacheRead, cacheWrite, output int64, cacheKnown, inPartial, outPartial, cachePartial bool) string {
	in := input + cacheRead + cacheWrite
	var cache []string
	if cacheKnown {
		cache = append(cache, lowerBound(fmtTokens(cacheRead), cachePartial)+" cached")
	}
	if cacheWrite > 0 {
		cache = append(cache, fmtTokens(cacheWrite)+" cache write")
	}
	line := lowerBound(fmtTokens(in), inPartial) + " in"
	if len(cache) > 0 {
		line += " (" + strings.Join(cache, ", ") + ")"
	}
	return line + " / " + lowerBound(fmtTokens(output), outPartial) + " out"
}

// usageLine formats one agent run's usage for logs, with its reasoning
// tokens when known and above zero.
func usageLine(u *executor.Usage) string {
	line := tokenLine(tokens(u.Input), tokens(u.CacheRead), tokens(u.CacheWrite), tokens(u.Output), u.CacheRead != nil)
	if u.Input == nil || u.Output == nil {
		var unknown []string
		if u.Input == nil {
			unknown = append(unknown, "input")
		}
		if u.Output == nil {
			unknown = append(unknown, "output")
		}
		line += " (" + strings.Join(unknown, " and ") + " not reported)"
	}
	if r := tokens(u.Reasoning); r > 0 {
		line += ", " + fmtTokens(r) + " reasoning"
	}
	return line
}

// fmtTokens abbreviates a token count: exact below 1000, then one decimal
// with k or M ("196.4k", "1.2M").
func fmtTokens(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 999_950:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1e6)
}

// fmtEstimate formats an estimated cost in micro-USD, marked "~".
func fmtEstimate(micros int64) string { return "~" + fmtUSD(float64(micros)/1e6) }

// costPart is the COST cell entry of one agent run: its reported cost, its
// estimate marked "~", or "-".
func (c *costTotal) costPart(cost *float64, estimate *int64) string {
	switch {
	case cost != nil:
		c.sum += *cost
		return fmtUSD(*cost)
	case estimate != nil:
		c.sum += float64(*estimate) / 1e6
		c.estimated = true
		return fmtEstimate(*estimate)
	}
	c.unknown = true
	return "-"
}

// add accounts for a task's finished attempts and returns their costs,
// e.g. "-, $0.50"; a review's cost follows its attempt's, e.g.
// "$0.50+$0.25", and an estimate is marked "~", e.g.
// "$0.50+~$0.03".
func (c *costTotal) add(atts []runmodel.AttemptRecord) string {
	var parts []string
	for _, a := range atts {
		if a.Outcome == "" {
			continue // in progress
		}
		if a.CostUSD == nil && a.CostEstimateMicros == nil && a.Usage == nil && a.PGID == 0 {
			continue // the program never started: nothing was spent
		}
		part := c.costPart(a.CostUSD, a.CostEstimateMicros)
		c.tokens.add(a.Usage)
		if r := a.Review; r != nil && r.Outcome != executor.OutcomeUnknown {
			part += "+" + c.costPart(r.CostUSD, r.CostEstimateMicros)
			c.tokens.add(r.Usage)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

func (c costTotal) String() string {
	switch {
	case c.unknown && c.sum == 0 && !c.estimated:
		return "unknown (not reported by the runner)"
	case c.unknown && c.estimated:
		return "≥ " + fmtUSD(c.sum) + " (some attempts or reviews did not report a cost, shown as -; includes estimated costs, marked ~, from execution.token_prices)"
	case c.unknown:
		return "≥ " + fmtUSD(c.sum) + " (some attempts or reviews did not report a cost, shown as -)"
	case c.estimated:
		return "~" + fmtUSD(c.sum) + " (includes estimated costs, marked ~, from execution.token_prices)"
	}
	return fmtUSD(c.sum)
}

// estimateNote is the logs line of an estimated cost, e.g.
// "~$0.03 (estimated from execution.token_prices, model gpt-x; not reported
// by the runner)".
func estimateNote(micros int64, model string) string {
	return fmt.Sprintf("%s (estimated from execution.token_prices, model %s; not reported by the runner)", fmtEstimate(micros), printable(model))
}

// taskCaps are the capabilities of a task's executor in a run's snapshot,
// all off when unknown.
func taskCaps(run runmodel.RunRecord, taskID string) workflow.Capabilities {
	var wf workflow.Workflow
	if json.Unmarshal(run.Snapshot, &wf) != nil {
		return workflow.Capabilities{}
	}
	t, _ := wf.Task(taskID)
	return t.Caps()
}

// taskModel is the model a task of a run's snapshot sets; "" when unknown.
func taskModel(run runmodel.RunRecord, taskID string) string {
	var wf workflow.Workflow
	if json.Unmarshal(run.Snapshot, &wf) != nil {
		return ""
	}
	t, _ := wf.Task(taskID)
	return t.Config[workflow.ConfigModel]
}
