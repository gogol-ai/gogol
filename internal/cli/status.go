//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func (e *env) status(ctx context.Context, args []string) int {
	c := e.newCommand("status", false)
	asJSON := c.fs.Bool("json", false, "write machine-readable run status")
	pos, code, ok := e.args(c, args, 1, "status <run-id> [--json]")
	if !ok {
		return code
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	if *asJSON {
		return e.printStatusJSON(ctx, sqliteReader{s}, stateDir, pos[0])
	}
	code = e.printStatus(ctx, s, stateDir, pos[0], true)
	if run, err := s.GetRun(ctx, pos[0]); err == nil && code == ExitOK {
		if line := landHint(ctx, s, run); line != "" {
			fmt.Fprintf(e.stdout, "\n%s\n", line)
		}
	}
	return code
}

// statusStore is what gogol status reads of a run.
type statusStore interface {
	GetRun(context.Context, string) (runmodel.RunRecord, error)
	TaskRuns(context.Context, string) ([]runmodel.TaskRecord, error)
	Attempts(context.Context, string, string) ([]runmodel.AttemptRecord, error)
	Checks(context.Context, int64) ([]runmodel.CheckRecord, error)
	Outputs(context.Context, int64) ([]runmodel.OutputRecord, error)
	Events(context.Context, string) ([]runmodel.EventRecord, error)
	Assumptions(context.Context, string, string) ([]runmodel.Assumption, error)
	Lanes(context.Context, string) ([]runmodel.LaneRecord, error)
	JournalSummary(context.Context, string) (total, old int, head string, err error)
	landStore
}

// printStatus writes a run's status to stdout: gatherStatus, then render.
func (e *env) printStatus(ctx context.Context, s statusStore, stateDir, runID string, journalHead bool) int {
	v, err := gatherStatus(ctx, s, stateDir, runID, journalHead)
	if err != nil {
		return e.fail("%v", err)
	}
	v.render(e.stdout)
	return ExitOK
}

// statusView is what gogol status shows of a run, read from the store by
// gatherStatus and written by render. Its texts are as read: render makes
// the task details, warnings and decisions printable and writes the
// notes as they are.
type statusView struct {
	runID, workflow, status string
	started                 time.Time
	finished                *time.Time
	// notes are the lines under the run's header: replay, worktree,
	// landing, pushes, pull requests, verification, setup, pruning,
	// sandbox, rollbacks, halt and journal.
	notes []string
	// agents: the workflow has agent tasks, so the table has a cost column
	// and the cost and token totals are shown.
	agents   bool
	tasks    []statusRow
	cost     costTotal
	replayed bool
	limits   engine.BudgetLimits
	budget   engine.Budget
	// meterWarnings are what the live spend stop did not cover.
	meterWarnings []string
	// excessUSD is the measured excess the stop hints count.
	excessUSD float64
	stopped   []stoppedTask
	refused   []runmodel.TaskRecord
	limited   []rateLimitHint
	waiting   []waitingTask
}

// statusRow is one task's row of the status table.
type statusRow struct {
	task     string
	state    runmodel.TaskState
	attempts string
	cost     string // agent workflows only; empty for a shell task
	detail   string
}

// gatherStatus reads what gogol status shows of a run from s: the notes
// under the run's header, then one row per task.
func gatherStatus(ctx context.Context, s statusStore, stateDir, runID string, journalHead bool) (*statusView, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	var wf workflow.Workflow
	if err := json.Unmarshal(run.Snapshot, &wf); err != nil {
		return nil, fmt.Errorf("decode workflow snapshot: %w", err)
	}
	tasks, err := s.TaskRuns(ctx, runID)
	if err != nil {
		return nil, err
	}
	g := &statusGather{ctx: ctx, s: s, stateDir: stateDir, run: run, wf: &wf, state: map[string]runmodel.TaskState{},
		anchors: anchorState{stateDir: stateDir}}
	for _, t := range tasks {
		g.state[t.TaskID] = t.State
	}
	// What the latest attempt of each all_done or always_run task started
	// on, from its task.running event. Read only if one exists.
	for _, t := range wf.Tasks {
		if t.Rule() == workflow.TriggerAllDone {
			evs, _ := s.Events(ctx, runID)
			g.starts = triggerStarts(evs)
			break
		}
	}

	v := &statusView{runID: run.ID, workflow: run.Name, status: runStatusLabel(stateDir, run),
		started: run.CreatedAt, finished: run.FinishedAt, replayed: run.Replay != nil}
	v.notes = g.notes(journalHead)
	if ls, err := s.Lanes(ctx, runID); err == nil {
		g.lanes = latestLanes(ls)
	}

	// Agent workflows get a cost column: every attempt's reported cost, "-"
	// where none was reported. Shell-only workflows keep their old table.
	for _, t := range wf.Tasks {
		v.agents = v.agents || t.Caps().Metered
	}
	// What the live spend stop recorded of each attempt (its completion
	// event): stops and meter notes.
	if wf.LiveSpendStop {
		if evs, err := s.Events(ctx, runID); err == nil {
			g.meters, v.excessUSD = runmodel.CompletionMeters(evs), engine.MeasuredExcessUSD(evs)
		}
	}
	agentAtts := map[string][]runmodel.AttemptRecord{}
	for _, t := range tasks {
		f := g.facts(t)
		if f.def.Caps().Metered {
			agentAtts[t.TaskID] = f.atts
		}
		v.tasks = append(v.tasks, g.row(v, f))
	}
	v.limits, v.budget = engine.EffectiveLimits(run, &wf), engine.BudgetFrom(&wf, agentAtts)
	return v, nil
}

// statusGather is what gatherStatus has read of a run, for its notes and
// its rows.
type statusGather struct {
	ctx      context.Context
	s        statusStore
	stateDir string
	run      runmodel.RunRecord
	wf       *workflow.Workflow
	state    map[string]runmodel.TaskState // each task's state, by id
	starts   map[string]triggerStart       // of all_done and always_run tasks
	lanes    map[string]runmodel.LaneRecord
	meters   map[runmodel.AttemptKey]runmodel.AttemptMeters
	anchors  anchorState
}

// notes are the lines under the run's header: replay, worktree, landing,
// pushes, pull requests, verification, setup, pruning, sandbox, rollbacks,
// halt and, with journalHead, the journal.
func (g *statusGather) notes(journalHead bool) []string {
	ctx, s, run := g.ctx, g.s, g.run
	var notes []string
	note := func(line string) {
		if line != "" {
			notes = append(notes, line)
		}
	}
	note(replayLine(run))
	if run.Worktree != nil {
		_, statErr := os.Stat(run.Worktree.Root)
		note(worktreeLine(*run.Worktree, statErr != nil))
		note(landedLine(ctx, s, run))
		notes = append(notes, pushedLines(ctx, s, run.ID)...)
		notes = append(notes, prLines(ctx, s, run.ID)...)
	}
	note(verifiedLine(ctx, s, run))
	if evs, err := s.Events(ctx, run.ID); err == nil {
		note(setupLine(run, g.wf, evs))
		note(prunedLine(g.stateDir, run, evs))
	}
	note(sandboxLine(g.wf))
	notes = append(notes, g.rollbackLines()...)
	if run.Halt != nil {
		notes = append(notes, haltLine(run.ID, run.Halt))
	}
	if journalHead {
		// The stored head, not recomputed: gogol journal checks it.
		if total, old, head, err := s.JournalSummary(ctx, run.ID); err == nil {
			notes = append(notes, journalLine("Journal: ", total, old, head))
		}
	}
	return notes
}

// rollbackLines are about interrupted attempts' rollbacks:
// eligibility, and each pending one with what the operator can do.
func (g *statusGather) rollbackLines() []string {
	latest := map[string]runmodel.AttemptRecord{}
	var pending []string
	ls, _ := g.s.Lanes(g.ctx, g.run.ID)
	for _, t := range g.wf.Tasks {
		atts, _ := g.s.Attempts(g.ctx, g.run.ID, t.ID)
		if len(atts) > 0 {
			latest[t.ID] = atts[len(atts)-1]
		}
		if line := engine.PendingRollbackStatus(g.ctx, gitrepo.New(), g.stateDir, g.run, ls, t, atts); line != "" {
			pending = append(pending, line)
		}
	}
	return append(eligibilityLines(g.ctx, g.run, g.wf, latest), pending...)
}

// taskFacts is what a task's row is made from.
type taskFacts struct {
	t    runmodel.TaskRecord
	def  workflow.Task
	atts []runmodel.AttemptRecord
	// last is the latest attempt if it finished, with its checks; nil for
	// a task adopted by its done_if probe, which has no evidence to show.
	last    *runmodel.AttemptRecord
	checks  []runmodel.CheckRecord
	assumed []runmodel.Assumption // of a task under assumption approval
}

// facts reads what task t's row is made from.
func (g *statusGather) facts(t runmodel.TaskRecord) *taskFacts {
	f := &taskFacts{t: t}
	f.def, _ = g.wf.Task(t.TaskID)
	f.atts, _ = g.s.Attempts(g.ctx, g.run.ID, t.TaskID)
	if len(f.atts) > 0 && f.atts[len(f.atts)-1].Outcome != "" {
		f.last = &f.atts[len(f.atts)-1]
		f.checks, _ = g.s.Checks(g.ctx, f.last.ID)
	}
	if f.def.UnderAssumptionApproval() {
		f.assumed, _ = g.s.Assumptions(g.ctx, g.run.ID, t.TaskID)
	}
	return f
}

// row is task f's row of the table. What its state calls for elsewhere in
// the view (a waiting task, a rate limit, a spend stop, a refusal, a meter
// warning) is added to v, and its cost to v's totals.
func (g *statusGather) row(v *statusView, f *taskFacts) statusRow {
	detail := g.stateDetail(v, f)
	g.addMeters(v, f)
	detail = g.decorate(v, f, detail)
	row := statusRow{task: f.t.TaskID, state: f.t.State, detail: detail}
	if !v.agents {
		row.attempts = taskAttemptsCell(f.t.Attempts, f.def)
	} else {
		row.attempts = agentAttemptsCell(f.atts, f.def)
		if f.def.Caps().Metered {
			row.cost = v.cost.add(f.atts)
		}
	}
	return row
}

// stateDetail is what task f's state says in its row's detail.
func (g *statusGather) stateDetail(v *statusView, f *taskFacts) string {
	t, def, last := f.t, f.def, f.last
	detail := ""
	switch t.State {
	case runmodel.Blocked:
		var bad []string
		for _, d := range blockingDependencies(def, g.state) {
			bad = append(bad, d+" ("+string(g.state[d])+")")
		}
		detail = "blocked by " + strings.Join(bad, ", ")
	case runmodel.Interrupted:
		detail = "outcome unknown; operator decision required"
		if last != nil && (last.ErrorClass == executor.ClassBranchMoved || last.ErrorClass == executor.ClassCommitMissing) {
			// Judged, its run commit not published: the
			// evidence is known, the branch is not what it was judged on.
			detail = last.Error + "; not retried automatically; operator decision required"
		}
		if pa := runmodel.ProbedAttempt(f.atts); def.DoneIf != nil && pa != nil && pa.Probe != nil {
			// What its done_if probe last answered.
			detail = joinDetail("done_if: "+probeText(*pa.Probe), detail)
		}
	case runmodel.NeedsHuman:
		w := waitingTask{task: t.TaskID, under: def.UnderAssumptionApproval()}
		if last != nil {
			detail = waitingReason(*last)
			if last.WaitCause == runmodel.WaitAssumptions {
				w.open = openAssumptions(f.assumed, last.N)
				detail = fmt.Sprintf("waits for a decision on %s", countNoun(len(w.open), "assumption"))
			}
		}
		w.line = t.TaskID + ": " + detail
		v.waiting = append(v.waiting, w)
	case runmodel.RetryWaiting:
		if last != nil && last.ErrorClass == executor.ClassStalled {
			// Why it waits: a stall says which limit stopped it.
			detail = failureDetail(*last, def)
		}
		if rl := rateLimitDetail(t, def, last); rl != "" {
			// Waiting for a reported reset, not for retry_delay.
			detail = rl
		} else if t.NextRetryAt != nil && !endedIteration(def, last) {
			detail = joinDetail(detail, "retry at "+fmtTime(*t.NextRetryAt))
		}
	case runmodel.Pending:
		if d, st := awaitedUpstream(g.wf, g.state, def.DependsOn, map[string]bool{}); d != "" {
			detail = "waits for " + d + " (" + st + ")"
		}
	case runmodel.Succeeded:
		if pa := adoptedAttempt(def, t.State, f.atts); pa != nil {
			// Adopted by its done_if probe: no attempt finished,
			// so there is no evidence and no anchor to show.
			detail = fmt.Sprintf("adopted: done_if passed (attempt %d)", pa.N)
			f.last, last = nil, nil
		}
		if last != nil {
			detail = evidence(*last, f.checks, len(def.Checks) > 0)
			if n := acceptedIn(f.assumed, last.N); n > 0 {
				// It succeeded by the operator's acceptance of what it
				// assumed: the evidence is a pass all the same.
				detail += fmt.Sprintf(", %s accepted", countNoun(n, "assumption"))
			}
			if outs, _ := g.s.Outputs(g.ctx, last.ID); len(outs) > 0 {
				detail = joinDetail(detail, fmt.Sprintf("outputs %d", len(outs)))
			}
		}
	case runmodel.Failed, runmodel.Cancelled:
		if last != nil {
			detail = failureDetail(*last, def)
		} else if t.State == runmodel.Cancelled {
			detail = "cancelled before it started"
		}
		if rl := rateLimitDetail(t, def, last); rl != "" {
			detail = joinDetail(detail, rl)
			v.limited = append(v.limited, rateLimitHint{t.TaskID, *last.ResetAt})
		}
	}
	return detail
}

// addMeters adds to v what the live spend stop recorded of task f's last
// attempt: a stop that failed it, and what its meters could not see.
func (g *statusGather) addMeters(v *statusView, f *taskFacts) {
	t, last := f.t, f.last
	if last == nil {
		return
	}
	am := g.meters[runmodel.AttemptKey{Task: t.TaskID, Attempt: last.N}]
	work, review := engine.CapsUSD(f.def)
	if t.Refusal == nil && (t.State == runmodel.Failed || t.State == runmodel.NeedsHuman) {
		if am.SpendStop != nil {
			v.stopped = append(v.stopped, stoppedTask{t.TaskID, *am.SpendStop, work + review})
		} else if am.ReviewSpendStop != nil {
			v.stopped = append(v.stopped, stoppedTask{t.TaskID, *am.ReviewSpendStop, work + review})
		}
	}
	for _, n := range meterNotes(am.LiveMeter) {
		v.meterWarnings = append(v.meterWarnings, t.TaskID+": "+n)
	}
	for _, n := range meterNotes(am.ReviewLiveMeter) {
		v.meterWarnings = append(v.meterWarnings, t.TaskID+" (review): "+n)
	}
}

// decorate adds to the detail of task f's state what holds whatever the
// state: a budget refusal, its loop, its trigger, its review, its
// assumptions, its anchor, refused actions and its lane.
func (g *statusGather) decorate(v *statusView, f *taskFacts, detail string) string {
	t, def, last := f.t, f.def, f.last
	if t.State == runmodel.Failed && t.Refusal != nil {
		// The attempt that was refused is the failure; what the last
		// attempt did is history.
		v.refused = append(v.refused, t)
		detail = "budget: refused, " + t.Refusal.String()
	}
	if loop := loopDetail(def, t.State, f.atts); loop != "" {
		detail = joinDetail(loop, detail)
	}
	if trig := triggerDetail(def, g.starts[t.TaskID], len(f.atts) > 0); trig != "" {
		detail = joinDetail(trig, detail)
	}
	if rv := reviewDetail(def, last); rv != "" {
		detail = joinDetail(detail, rv)
	}
	if last != nil {
		if c := assumptionCounts(f.assumed, t.State, last.N); c != "" {
			detail = joinDetail(detail, c)
		}
	}
	if a := anchorDetail(g.ctx, &g.anchors, g.run, t.State, last); a != "" {
		detail = joinDetail(detail, a)
	}
	if last != nil && len(last.Denials) > 0 {
		// Refused actions explain a failure or a thin result: the agent may
		// have needed a tool the workflow did not allow.
		detail = joinDetail(detail, deniedSummary(last.Denials))
	}
	if l, ok := g.lanes[t.TaskID]; ok {
		detail = joinDetail(detail, laneDetail(g.run.ID, l))
	}
	return detail
}
