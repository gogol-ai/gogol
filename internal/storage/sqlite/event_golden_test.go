package sqlite

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files of event payloads and hashes")

// goldenAt is the time of the first event of every golden journal.
var goldenAt = time.Date(2026, 1, 2, 3, 4, 5, 6789, time.UTC)

// goldenJournal records one run, "r" with the tasks a and b, at fixed
// times, so that its events' bytes and hashes are the same on every run.
type goldenJournal struct {
	t   *testing.T
	ctx context.Context
	s   *Store
	n   int
}

// at is the time of the next step.
func (g *goldenJournal) at() time.Time {
	g.n++
	return goldenAt.Add(time.Duration(g.n) * time.Second)
}

func (g *goldenJournal) must(err error) {
	g.t.Helper()
	if err != nil {
		g.t.Fatal(err)
	}
}

func (g *goldenJournal) apply(tr runmodel.Transition) {
	g.t.Helper()
	tr.RunID, tr.At = "r", g.at()
	if tr.TaskID == "" {
		tr.TaskID = "a"
	}
	_, err := g.s.Transition(g.ctx, tr)
	g.must(err)
}

// start starts an attempt of task a.
func (g *goldenJournal) start(from runmodel.TaskState, sa runmodel.AttemptStart) {
	g.t.Helper()
	sa.StdoutPath, sa.StderrPath = "o", "e"
	g.apply(runmodel.Transition{From: from, To: runmodel.Running, Event: "task.running", StartAttempt: &sa})
}

// finish starts attempt 1 of task a and ends it with f.
func (g *goldenJournal) finish(to runmodel.TaskState, f runmodel.AttemptFinish) {
	g.t.Helper()
	g.start(runmodel.Pending, runmodel.AttemptStart{})
	f.N = 1
	g.apply(runmodel.Transition{From: runmodel.Running, To: to, Event: "task." + string(to), FinishAttempt: &f})
}

func (g *goldenJournal) lane(step runmodel.LaneStep) {
	g.t.Helper()
	step.RunID, step.At = "r", g.at()
	_, err := g.s.RecordLaneStep(g.ctx, step)
	g.must(err)
}

func ptr[T any](v T) *T { return &v }

// goldenRollback is a completed rollback of attempt 1.
func goldenRollback() runmodel.RollbackRecord {
	return runmodel.RollbackRecord{RolledBackAttempt: 1, BaseAttempt: 1, BaseTreeSHA256: "tree0", TreeBefore: "tree1",
		TreeAfter: "tree0", Paths: 5, Restored: 3, Removed: 2, DirsRemoved: 1, Patch: "p.patch", PatchBytes: 7}
}

func goldenUsage() *runmodel.Usage {
	return &runmodel.Usage{Input: ptr[int64](100), CacheRead: ptr[int64](0), CacheWrite: ptr[int64](30),
		Output: ptr[int64](40), Reasoning: ptr[int64](50)}
}

func goldenMeter() *runmodel.LiveMeter {
	return &runmodel.LiveMeter{UnpricedModels: []string{"m2", "m1"}, UnpricedKinds: map[string][]string{"m3": {"output", "input"}},
		UnknownModel: true, ModelConflict: true, DiscardedLines: 2, UnreadableLines: 3, NoUsage: true, ExcessMicros: 1234567}
}

func goldenRunStop() *runmodel.SpendStop {
	return &runmodel.SpendStop{Limit: runmodel.SpendLimitRun, LimitMicros: 5_000_000, EstimateMicros: 1_250_001,
		SpentMicros: 3_000_000, ExcessMicros: 0, RunningMicros: 2_100_000}
}

// goldenReports are two assumptions of the worker and one of the reviewer.
func goldenReports() (worker, reviewer *runmodel.AssumptionReport) {
	return &runmodel.AssumptionReport{Entries: []runmodel.AssumptionEntry{
			{Decision: "use <b>", Reason: "because & so", Impact: "none"},
			{Decision: "d2", Reason: "r2", Impact: "i2"}}},
		&runmodel.AssumptionReport{Entries: []runmodel.AssumptionEntry{{Decision: "d3", Reason: "r3", Impact: "i3"}}}
}

// interrupted ends attempt 1 of task a as interrupted, with an intent to
// roll it back.
func (g *goldenJournal) interrupted(rec *runmodel.RollbackRecord) {
	g.t.Helper()
	g.finish(runmodel.Interrupted, runmodel.AttemptFinish{Outcome: runmodel.OutcomeUnknown, InterruptedRollback: rec})
}

// outcome ends the rollback of attempt 1 of task a with the event typ.
func (g *goldenJournal) outcome(to runmodel.TaskState, typ, outcome string, detail map[string]any) {
	g.t.Helper()
	rec := intentRecord(1)
	rec.Outcome = outcome
	g.apply(runmodel.Transition{From: runmodel.Interrupted, To: to, Event: "task." + string(to),
		Attempts: runmodel.AttemptChanges{RollbackOutcome: &runmodel.RollbackOutcome{N: 1, Event: typ, Record: rec, Detail: detail}}})
}

// goldenCases are the journals whose bytes and hashes are kept: every
// event the store completes, with each optional key present and absent.
var goldenCases = []struct {
	name string
	run  runmodel.NewRun // what differs from the default run
	do   func(g *goldenJournal)
}{
	{name: "run created", do: func(*goldenJournal) {}},
	{name: "run created from a file", run: runmodel.NewRun{Name: "a <b> & c", WorkflowFile: "wf/x.yaml", WorkflowFileSHA256: "f11e"},
		do: func(*goldenJournal) {}},
	{name: "run created by a replay", run: runmodel.NewRun{Replay: &runmodel.ReplayMarker{Cassette: "ca55", SourceRun: "src", AllowPromptDrift: true}},
		do: func(*goldenJournal) {}},
	{name: "run created by a strict replay", run: runmodel.NewRun{Replay: &runmodel.ReplayMarker{Cassette: "ca55", SourceRun: "src"}},
		do: func(*goldenJournal) {}},
	{name: "run events", do: func(g *goldenJournal) {
		g.must(g.s.SetRunLimits(g.ctx, "r", ptr(2.5), ptr(3), map[string]any{"max_spend_usd": 2.5, "max_agent_runs": 3}, g.at()))
		g.must(g.s.AppendRunEvent(g.ctx, "r", "run.protocol", map[string]any{"judgement": 1}, g.at()))
		g.must(g.s.AppendTaskEvent(g.ctx, "r", "a", "task.note", nil, g.at()))
		g.must(g.s.SetRunStatus(g.ctx, "r", runmodel.RunSucceeded, g.at()))
	}},
	{name: "transition without an attempt", do: func(g *goldenJournal) {
		g.apply(runmodel.Transition{From: runmodel.Pending, To: runmodel.Blocked, Event: "task.blocked"})
	}},
	{name: "keys of the caller", do: func(g *goldenJournal) {
		// The caller's keys replace from and to, and are replaced by what
		// the transition itself records.
		g.apply(runmodel.Transition{From: runmodel.Pending, To: runmodel.Running, Event: "task.running",
			Detail:       map[string]any{"to": "caller", "attempt": 99, "refusal": "caller", "why": "<x>", "list": []string{"b", "a"}},
			StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}})
		g.apply(runmodel.Transition{From: runmodel.Running, To: runmodel.Failed, Event: "task.failed",
			Detail:        map[string]any{"from": "caller", "attempt": 99, "outcome": "caller", "error_class": "caller", "cost_usd": 9, "tree_sha256": "caller"},
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: runmodel.OutcomeFailed, ErrorClass: runmodel.ClassUnmet}})
	}},
	{name: "refusal", do: func(g *goldenJournal) {
		g.apply(runmodel.Transition{From: runmodel.Pending, To: runmodel.Failed, Event: "task.failed",
			Detail: map[string]any{"error_class": "budget", "refusal": "caller"},
			Task: runmodel.TaskChanges{Refusal: &runmodel.Refusal{Kind: runmodel.RefusedSpend, LimitUSD: 5, SpentUSD: 4.5,
				ReservedUSD: 0.25, NeededUSD: 1, ExcessUSD: 0.1}}})
	}},
	{name: "started", do: func(g *goldenJournal) {
		g.start(runmodel.Pending, runmodel.AttemptStart{Iteration: 1})
	}},
	{name: "started with everything", do: func(g *goldenJournal) {
		g.start(runmodel.Pending, runmodel.AttemptStart{})
		g.apply(runmodel.Transition{From: runmodel.Running, To: runmodel.Pending, Event: "task.pending",
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: runmodel.OutcomeFailed}})
		id, err := g.attemptID(1)
		g.must(err)
		g.start(runmodel.Pending, runmodel.AttemptStart{Iteration: 2, ContinuedSession: "s-1", RollbackFrom: 1, RollbackEligible: true,
			Inputs: []runmodel.InputLink{{Name: "z.out", ProducerAttemptID: id}, {Name: "result", ProducerAttemptID: id}}})
	}},
	{name: "finished", do: func(g *goldenJournal) {
		g.finish(runmodel.Succeeded, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded})
	}},
	{name: "finished with columns the event leaves out", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeFailed, Error: "text", Truncated: true, LeftRunning: true,
			NotStarted: true, SessionID: "s", Denials: []string{"Bash"}, Artifacts: []runmodel.ArtifactRecord{{Kind: "k", Path: "p", Size: 1}},
			// Measured, but not a stall.
			StallTimeout: time.Minute, Silence: time.Second})
	}},
	{name: "finished with a verdict and checks", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, ExitCode: ptr(0), CostUSD: ptr(0.1 + 0.2),
			Verdict: runmodel.VerdictPass, VerdictReason: "all <good> & done", ErrorClass: runmodel.ClassUnmet,
			Checks: []runmodel.CheckRecord{
				{N: 1, Name: "test", Command: "go test", Outcome: runmodel.OutcomeFailed, ExitCode: ptr(2), StartedAt: goldenAt, FinishedAt: goldenAt, Error: "e"},
				{N: 2, Name: "lint", Command: "lint", Outcome: runmodel.OutcomeTimeout, StartedAt: goldenAt, FinishedAt: goldenAt}}})
	}},
	{name: "finished with a verdict without a reason", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, ExitCode: ptr(7), Verdict: runmodel.VerdictFail, CostUSD: ptr(0.0)})
	}},
	{name: "finished with violations", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, ErrorClass: runmodel.ClassViolation,
			Violations: []snapshot.Violation{{Path: "x"}, {Path: "y"}}})
	}},
	{name: "finished with a result that does not match", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, ErrorClass: runmodel.ClassSchemaUnmet,
			ResultCheck: &runmodel.ResultCheck{Kind: runmodel.ResultMismatch, Violations: []runmodel.ResultViolation{{Path: "$.a", Rule: "r"}}}})
	}},
	{name: "finished without a result", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, ErrorClass: runmodel.ClassSchemaUnmet,
			ResultCheck: &runmodel.ResultCheck{Kind: runmodel.ResultMissing, Detail: "none"}})
	}},
	{name: "stalled", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeTimeout, ErrorClass: runmodel.ClassStalled,
			StallTimeout: 90*time.Second + 500*time.Millisecond, Silence: 91*time.Second + 234567891*time.Nanosecond})
	}},
	{name: "stalled at a whole second", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeTimeout, ErrorClass: runmodel.ClassStalled,
			StallTimeout: time.Minute, Silence: time.Minute + 400*time.Microsecond})
	}},
	{name: "spend stop at the task's limit", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeFailed, ErrorClass: runmodel.ClassBudget,
			SpendStop: &runmodel.SpendStop{Limit: runmodel.SpendLimitTask, LimitMicros: 1_000_000, EstimateMicros: 1_000_001, SpentMicros: 9},
			LiveMeter: &runmodel.LiveMeter{}})
	}},
	{name: "spend stop at the run's limit with a live meter", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeFailed, ErrorClass: runmodel.ClassBudget,
			SpendStop: goldenRunStop(), LiveMeter: goldenMeter()})
	}},
	{name: "usage and estimate", do: func(g *goldenJournal) {
		g.finish(runmodel.Succeeded, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, Usage: goldenUsage(), CostEstimateMicros: ptr[int64](1_234_567)})
	}},
	{name: "usage known in part and an estimate of nothing", do: func(g *goldenJournal) {
		g.finish(runmodel.Succeeded, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, Usage: &runmodel.Usage{Output: ptr[int64](4)},
			CostEstimateMicros: ptr[int64](0)})
	}},
	{name: "usage without counts", do: func(g *goldenJournal) {
		g.finish(runmodel.Succeeded, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, Usage: &runmodel.Usage{}})
	}},
	{name: "rate limit", do: func(g *goldenJournal) {
		zone := time.FixedZone("east", 3*3600)
		g.finish(runmodel.RetryWaiting, runmodel.AttemptFinish{Outcome: runmodel.OutcomeFailed, ErrorClass: runmodel.ClassRateLimited,
			ResetAt: ptr(goldenAt.Add(time.Hour).In(zone)), WaitUntil: ptr(goldenAt.Truncate(time.Second).Add(2 * time.Hour).In(zone))})
	}},
	{name: "rate limit without a wait", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeFailed, ErrorClass: runmodel.ClassRateLimited,
			ResetAt: ptr(goldenAt.Add(time.Hour))})
	}},
	{name: "anchor with a new commit", do: func(g *goldenJournal) {
		g.finish(runmodel.Succeeded, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, TreeSHA256: "tree1", CommitSHA: "c1", CommitNew: true,
			PreviousCommitMissing: "c0"})
	}},
	{name: "anchor with an existing commit", do: func(g *goldenJournal) {
		g.finish(runmodel.Succeeded, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, TreeSHA256: "tree1", CommitSHA: "c1"})
	}},
	{name: "unrecorded commit", do: func(g *goldenJournal) {
		g.finish(runmodel.Interrupted, runmodel.AttemptFinish{Outcome: runmodel.OutcomeUnknown, CommitSHA: "c1", CommitNew: true, UnrecordedCommit: true})
	}},
	{name: "review with a verdict", do: func(g *goldenJournal) {
		g.finish(runmodel.Succeeded, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, TreeSHA256: "tree1",
			Review: &runmodel.ReviewRecord{Runner: "claude", Model: "m", Outcome: runmodel.OutcomeSucceeded, ExitCode: ptr(0),
				Verdict: runmodel.VerdictPass, Reason: "ok", CostUSD: ptr(0.07), Usage: goldenUsage(), CostEstimateMicros: ptr[int64](70_001),
				StartedAt: goldenAt, FinishedAt: goldenAt, TreeSHA256: "reviewed", BaseAttempt: 1, BaseTreeSHA256: "tree0",
				AttemptChangedPaths: 2, BetweenChangedPaths: ptr(1),
				Violations: []snapshot.Violation{{Path: "x"}, {Path: "y"}, {Path: "z"}}, SpendStop: goldenRunStop(), LiveMeter: goldenMeter()}})
	}},
	{name: "review without a verdict", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded,
			Review: &runmodel.ReviewRecord{Runner: "claude", Outcome: runmodel.OutcomeTimeout, ErrorClass: runmodel.ClassStalled, Error: "e",
				StartedAt: goldenAt, TreeSHA256: "reviewed", BaseTreeSHA256: "unused", LiveMeter: &runmodel.LiveMeter{}}})
	}},
	{name: "rollback before the work", do: func(g *goldenJournal) {
		r := goldenRollback()
		g.finish(runmodel.Succeeded, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, Rollback: &r})
	}},
	{name: "rollback that failed", do: func(g *goldenJournal) {
		r := goldenRollback()
		r.TreeAfter, r.Errors = "", []runmodel.RollbackError{{Path: "x", Error: "e"}, {Path: "y", Error: "e"}}
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeInfraError, ErrorClass: runmodel.ClassRollbackFailed, Rollback: &r})
	}},
	{name: "interrupted rollback done", do: func(g *goldenJournal) {
		rec := intentRecord(1)
		g.interrupted(&rec)
		// The attempt, the intent's number and the cause are the store's.
		g.outcome(runmodel.Pending, runmodel.EventRolledBack, runmodel.RollbackDone,
			map[string]any{"restored": 3, "removed": 1, "attempt": 99, "intent_seq": 99, "cause": "caller"})
	}},
	{name: "interrupted rollback failed after a later intent", do: func(g *goldenJournal) {
		g.interrupted(nil)
		rec := intentRecord(1)
		rec.Checkpoint = nil
		_, err := g.s.RecordRollbackIntent(g.ctx, "r", "a", 1, rec, g.at())
		g.must(err)
		g.outcome(runmodel.Failed, runmodel.EventRollbackFailed, runmodel.RollbackFailedOutcome, map[string]any{"failed_step": "restore"})
	}},
	{name: "interrupted rollback abandoned without an intent", do: func(g *goldenJournal) {
		g.interrupted(nil)
		g.outcome(runmodel.Failed, runmodel.EventRollbackAbandoned, runmodel.RollbackAbandonedOutcome, nil)
	}},
	{name: "assumptions accepted", do: func(g *goldenJournal) {
		w, r := goldenReports()
		g.finish(runmodel.NeedsHuman, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, WaitCause: runmodel.WaitAssumptions,
			Assumptions: w, ReviewAssumptions: r, AssumptionsState: runmodel.AssumptionOpen})
		g.must(g.s.DecideAssumptions(g.ctx, []runmodel.AssumptionDecisions{{
			Decisions: []runmodel.AssumptionDecision{{ID: "a1.1", Accept: true}, {ID: "a1.2", Accept: true}, {ID: "r1.1", Accept: true}},
			Decided:   map[string]any{"attempt": 1, "accepted": []string{"a1.1", "a1.2", "r1.1"}},
			Then: runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.NeedsHuman, To: runmodel.Succeeded,
				Event: "task.assumptions_accepted", At: g.at()}}}))
	}},
	{name: "assumptions reported empty", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded,
			Assumptions: &runmodel.AssumptionReport{}, ReviewAssumptions: &runmodel.AssumptionReport{}})
	}},
	{name: "assumptions list invalid", do: func(g *goldenJournal) {
		g.finish(runmodel.Failed, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, ErrorClass: runmodel.ClassSchemaUnmet,
			AssumptionsCheck: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 2, Field: "reason", Problem: "empty"}})
	}},
	{name: "changes to a finished attempt", do: func(g *goldenJournal) {
		g.finish(runmodel.NeedsHuman, runmodel.AttemptFinish{Outcome: runmodel.OutcomeSucceeded, WaitCause: runmodel.WaitAgent})
		g.apply(runmodel.Transition{From: runmodel.NeedsHuman, To: runmodel.Failed, Event: "task.rejected",
			Detail: map[string]any{"attempt": 1, "error_class": "caller"},
			Attempts: runmodel.AttemptChanges{Class: &runmodel.AttemptClass{N: 1, Class: runmodel.ClassUnmet},
				Anchor: &runmodel.AttemptAnchor{N: 1, CommitSHA: "c1", CommitNew: true, ApprovedTree: "tree2"},
				Probe:  &runmodel.AttemptProbe{N: 1, Record: runmodel.ProbeRecord{ID: "p", Command: "c", Result: runmodel.ProbeNotDone}}}})
	}},
	{name: "outputs", do: func(g *goldenJournal) {
		g.start(runmodel.Pending, runmodel.AttemptStart{})
		g.apply(runmodel.Transition{From: runmodel.Running, To: runmodel.Succeeded, Event: "task.succeeded",
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: runmodel.OutcomeSucceeded, ErrorClass: runmodel.ClassUnknown},
			Attempts: runmodel.AttemptChanges{Class: &runmodel.AttemptClass{N: 1, Class: runmodel.ClassUnmet},
				Outputs: &runmodel.AttemptOutputs{N: 1, Records: []runmodel.OutputRecord{
					{Name: "z.txt", Kind: runmodel.OutputFile, Path: "p1", Size: 12, SHA256: "aa"},
					{Name: "result", Kind: runmodel.OutputResult, Path: "p2", Size: 2, SHA256: "bb", JSON: "{}"}}}}})
	}},
	{name: "outputs without records", do: func(g *goldenJournal) {
		g.start(runmodel.Pending, runmodel.AttemptStart{})
		g.apply(runmodel.Transition{From: runmodel.Running, To: runmodel.Succeeded, Event: "task.succeeded",
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: runmodel.OutcomeSucceeded},
			Attempts:      runmodel.AttemptChanges{Outputs: &runmodel.AttemptOutputs{N: 1}}})
	}},
	{name: "probe and judgement", do: func(g *goldenJournal) {
		g.start(runmodel.Pending, runmodel.AttemptStart{})
		g.must(g.s.RecordJudgement(g.ctx, "r", "a", 1, `{}`, map[string]any{"attempt": 1, "sha256": "j"}, g.at()))
		g.apply(runmodel.Transition{From: runmodel.Running, To: runmodel.Interrupted, Event: "task.interrupted",
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: runmodel.OutcomeUnknown}})
		p := runmodel.ProbeRecord{ID: "p", Command: "c", Result: runmodel.ProbeNotDone, ExitCode: ptr(1), StartedAt: goldenAt, FinishedAt: goldenAt}
		g.must(g.s.RecordProbe(g.ctx, "r", "a", runmodel.AttemptProbe{N: 1, Record: p}, map[string]any{"attempt": 1, "probe": p.Payload()}, g.at()))
	}},
	{name: "setup", do: func(g *goldenJournal) {
		id, err := g.s.RecordSetup(g.ctx, "r", "", runmodel.EventSetupStarted, map[string]any{"dir": "."}, g.at())
		g.must(err)
		_, err = g.s.RecordSetup(g.ctx, "r", "", runmodel.EventSetupProcess, map[string]any{"setup_id": id, "pgid": 7}, g.at())
		g.must(err)
		_, err = g.s.RecordSetup(g.ctx, "r", "", runmodel.EventSetupFinished, map[string]any{"setup_id": id, "outcome": "succeeded"}, g.at())
		g.must(err)
	}},
	{name: "lanes", do: func(g *goldenJournal) {
		lane := &runmodel.LaneRecord{RunID: "r", TaskID: "a", Generation: 1, State: runmodel.LaneActive, Path: "p", Branch: "b", ExpectedTip: "t"}
		g.start(runmodel.Pending, runmodel.AttemptStart{})
		// The step's transition, its own events, the tree and the halt, in
		// that order.
		g.lane(runmodel.LaneStep{Lane: lane,
			Transition: &runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Running, Event: "task.attempt_finished",
				At: goldenAt, FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: runmodel.OutcomeSucceeded}},
			Events: []runmodel.StepEvent{{TaskID: "a", Type: runmodel.EventLaneIntent, Detail: runmodel.IntentDetail(*lane)}},
			Tree:   &runmodel.ExpectedTree{TreeSHA256: "tree1", Tip: "tip1"},
			Halt: &runmodel.Halt{Reason: runmodel.HaltRunTreeChanged, Task: "a", At: goldenAt, Judged: true,
				Paths: []string{"x"}}})
		// A stored halt keeps its first cause: no second event.
		g.lane(runmodel.LaneStep{Halt: &runmodel.Halt{Reason: runmodel.HaltMergeConflict, Task: "b"}})
		// Cleared and set again in one step.
		g.lane(runmodel.LaneStep{ClearHalt: true, Halt: &runmodel.Halt{Reason: runmodel.HaltMergeConflict, Task: "b"}})
		g.lane(runmodel.LaneStep{ClearHalt: true})
		g.lane(runmodel.LaneStep{ClearHalt: true}) // nothing to clear: no event
	}},
}

// attemptID is the row id of attempt n of task a.
func (g *goldenJournal) attemptID(n int) (int64, error) {
	atts, err := g.s.Attempts(g.ctx, "r", "a")
	if err != nil {
		return 0, err
	}
	for _, a := range atts {
		if a.N == n {
			return a.ID, nil
		}
	}
	return 0, fmt.Errorf("no attempt %d", n)
}

// The journal is a hash chain: the payload bytes of every event, and so
// its hash, are part of the stored format. The golden file holds them as
// stored, a section per case. A difference means that new journals are not
// written as earlier versions wrote them; update it
// (go test ./internal/storage/sqlite -run TestEventsGolden -update) only for
// a deliberate change of what an event says.
func TestEventsGolden(t *testing.T) {
	t.Parallel()
	var cases []goldenCase
	for _, c := range goldenCases {
		cases = append(cases, goldenCase{c.name, func(t *testing.T) string { return goldenEvents(t, c.run, c.do) }})
	}
	compareGolden(t, "events.golden", cases)
}

// goldenCase is a section of a golden file: a journal, as text.
type goldenCase struct {
	name   string
	events func(t *testing.T) string
}

// compareGolden compares every case with its section of testdata/file, or
// with -update writes the file: a section per case, in their order. A case
// that -run leaves out keeps the section it has.
func compareGolden(t *testing.T, file string, cases []goldenCase) {
	t.Helper()
	path := filepath.Join("testdata", file)
	b, err := os.ReadFile(path)
	if err != nil && !(*updateGolden && errors.Is(err, fs.ErrNotExist)) {
		t.Fatal(err)
	}
	sections := goldenSections(string(b))
	if !*updateGolden && len(sections) != len(cases) {
		t.Errorf("%s has %d sections for %d cases", path, len(sections), len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.events(t)
			if *updateGolden {
				sections[c.name] = got
			} else if want := sections[c.name]; got != want {
				t.Errorf("events are not those of %s\ngot:\n%s\nwant:\n%s", path, got, want)
			}
		})
	}
	if *updateGolden && !t.Failed() {
		var all strings.Builder
		for _, c := range cases {
			if body, ok := sections[c.name]; ok {
				fmt.Fprintf(&all, "## %s\n%s", c.name, body)
			}
		}
		if err := os.WriteFile(path, []byte(all.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// goldenSections are the sections of a golden file by name. Only a line
// that starts with "## " opens one: an event's text may hold the same
// characters, but never at the start of a line, since goldenText indents
// the payload and JSON escapes its line breaks.
func goldenSections(text string) map[string]string {
	sections := map[string]string{}
	name, open := "", false
	for line := range strings.Lines(text) {
		if h, ok := strings.CutPrefix(line, "## "); ok {
			name, open = strings.TrimSuffix(h, "\n"), true
			sections[name] = ""
		} else if open {
			sections[name] += line
		}
	}
	return sections
}

func TestGoldenSections(t *testing.T) {
	t.Parallel()
	got := goldenSections("## a\n1 x\n  {\"text\":\"## Heading\"}\n## b\n2 y\n")
	if len(got) != 2 || got["a"] != "1 x\n  {\"text\":\"## Heading\"}\n" || got["b"] != "2 y\n" {
		t.Errorf("sections = %q", got)
	}
}

// goldenText renders a journal as a golden file holds it, after checking
// its chain: sequence number, time, task and type, then the payload, then
// the hash.
func goldenText(t *testing.T, entries []journal.Entry) string {
	t.Helper()
	if rep := journal.Verify(entries); rep.Break != nil {
		t.Fatalf("chain broken at %s", rep.Break)
	}
	var b strings.Builder
	for _, e := range entries {
		task := "-"
		if e.TaskID != nil {
			task = *e.TaskID
		}
		fmt.Fprintf(&b, "%d %s %s %s\n  %s\n  %s\n", e.Seq, e.At, task, e.Type, e.Payload, *e.Hash)
	}
	return b.String()
}

// goldenEvents creates the run, does do to it and returns its events.
func goldenEvents(t *testing.T, r runmodel.NewRun, do func(*goldenJournal)) string {
	t.Helper()
	g := &goldenJournal{t: t, ctx: context.Background(), s: open(t, filepath.Join(t.TempDir(), "state.db"))}
	r.ID, r.WorkDir, r.Snapshot, r.SHA256, r.TaskIDs, r.At = "r", "/tmp", []byte(`{}`), "abc", []string{"a", "b"}, goldenAt
	if r.Name == "" {
		r.Name = "wf"
	}
	g.must(g.s.CreateRun(g.ctx, r))
	do(g)
	entries, err := g.s.ChainEntries(g.ctx, "r")
	g.must(err)
	return goldenText(t, entries)
}
