package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// checkJudgedDecisions refuses decisions that would overtake a judgement: any
// decision about a task whose open attempt has one, and
// while any has one, the decisions that commit on a branch.
func checkJudgedDecisions(runID string, d Decisions, pending map[string]bool) error {
	if len(pending) == 0 {
		return nil
	}
	names := make([]string, 0, len(pending))
	for id := range pending {
		names = append(names, id)
	}
	sort.Strings(names)
	for _, list := range []struct {
		flag string
		ids  []string
	}{{"--retry", d.Retry}, {"--fail", d.Fail}, {"--approve", d.Approve}, {"--reject", d.Reject}, {"--accept-changes", d.AcceptChanges}} {
		for _, id := range list.ids {
			if pending[id] {
				return fmt.Errorf("%s %s: its last attempt was judged before gogol stopped, and a resume completes it from that judgement; run `gogol resume %s` without a decision for %q first",
					list.flag, id, runID, id)
			}
		}
	}
	for _, f := range d.Assumptions {
		if pending[f.Task] {
			return fmt.Errorf("decisions on the assumptions of %s: its last attempt was judged before gogol stopped; run `gogol resume %s` without a decision for %q first", f.Task, runID, f.Task)
		}
	}
	if len(d.Approve) > 0 || len(d.AcceptChanges) > 0 || len(d.Assumptions) > 0 {
		return fmt.Errorf("the judged attempts of %s are not completed yet, and an approval, accepted changes or a decision on assumptions would commit on the run's branch first; run `gogol resume %s` without these decisions first",
			strings.Join(names, ", "), runID)
	}
	return nil
}

// completeJudged completes the judged open attempts of the run's Running
// tasks in the order of their task.judged events: settle
// publishes and finishes one; stop reports whether the orchestration
// failed and nothing more may be done.
func (c *coordinator) eachJudged(ctx context.Context, runID string, wf *workflow.Workflow, info map[string]*taskInfo,
	settle func(wr workerResult, j rules.Judgement, sum string), stop func() bool) error {
	open, err := c.store.OpenAttempts(ctx, runID)
	if err != nil {
		return fmt.Errorf("load open attempts: %w", err)
	}
	byTask := map[string]runmodel.AttemptRecord{}
	for _, a := range open {
		if ti := info[a.TaskID]; ti != nil && ti.state == runmodel.Running && a.Judgement != "" {
			byTask[a.TaskID] = a
		}
	}
	if len(byTask) == 0 {
		return nil
	}
	evs, err := c.store.Events(ctx, runID)
	if err != nil {
		return fmt.Errorf("load the journal: %w", err)
	}
	// Every pending judgement is checked against its task.judged before
	// any is applied: a judgement that is not the one the journal recorded
	// is never published or finished from.
	var order []string
	sums := map[string]string{}
	for _, ev := range evs {
		if a, ok := byTask[ev.TaskID]; ok && ev.Type == runmodel.EventJudged && !containsID(order, ev.TaskID) {
			if eventAttempt(ev) == a.N {
				order = append(order, ev.TaskID)
				sums[ev.TaskID] = eventRecordSum(ev)
			}
		}
	}
	for id := range byTask {
		if !containsID(order, id) {
			return fmt.Errorf("task %q: its open attempt has a judgement but the journal has no task.judged for it", id)
		}
	}
	judged := map[string]rules.Judgement{}
	for _, id := range order {
		a := byTask[id]
		if got := rules.RecordSHA256(a.Judgement); got != sums[id] {
			return fmt.Errorf("task %q attempt %d: the stored judgement (sha256 %s) is not the one task.judged recorded (%s); nothing was completed", id, a.N, got, sums[id])
		}
		j, err := rules.ParseJudgement(a.Judgement)
		if err != nil {
			return fmt.Errorf("task %q attempt %d: %w", id, a.N, err)
		}
		if j.Task != id || j.Attempt != a.N {
			return fmt.Errorf("task %q attempt %d: its judgement is for task %q attempt %d", id, a.N, j.Task, j.Attempt)
		}
		if _, ok := wf.Task(id); !ok {
			return fmt.Errorf("task %q is not in the run's workflow", id)
		}
		judged[id] = j
	}
	for _, id := range order {
		a, j := byTask[id], judged[id]
		c.log.Info("completing a judged attempt", "run", runID, "task", id, "attempt", a.N)
		settle(resultOf(j, a.ID), j, sums[id])
		if stop() {
			return nil
		}
	}
	return nil
}

// eventRecordSum is the record_sha256 an event's payload names.
func eventRecordSum(ev runmodel.EventRecord) string {
	var p struct {
		Sum string `json:"record_sha256"`
	}
	_ = json.Unmarshal([]byte(ev.Payload), &p)
	return p.Sum
}

// eventAttempt is the attempt an event's payload names, 0 when none.
func eventAttempt(ev runmodel.EventRecord) int {
	var p struct {
		Attempt int `json:"attempt"`
	}
	_ = json.Unmarshal([]byte(ev.Payload), &p)
	return p.Attempt
}
