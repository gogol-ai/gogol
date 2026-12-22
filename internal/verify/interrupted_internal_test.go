package verify

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The lifecycle of an interrupted attempt's rollback against the journal, on
// crafted plans.
func TestInterruptedRollbackLifecycle(t *testing.T) {
	t.Parallel()
	yes := true
	const head, tree = "c0ffee", "t1"
	cp := &runmodel.Checkpoint{Branch: "b", Head: head, HEAD: "b"}
	intent := func(float64) Event {
		return ev(runmodel.EventRollbackIntent, "g", "attempt", 1.0, "checkpoint_branch", "b", "checkpoint_head", head, "checkpoint_HEAD", "b",
			"observed_head", head, "base_tree_sha256", tree, "cause", "interrupted")
	}
	interrupted := func(class string) Event {
		e := ev("task.interrupted", "g", "attempt", 1.0, "outcome", "unknown")
		if class != "" {
			e.P["error_class"] = class
		}
		return e
	}
	rolled := func(seq float64) Event {
		return ev(runmodel.EventRolledBack, "g", "attempt", 1.0, "intent_seq", seq, "cause", "interrupted", "checkpoint_head", head,
			"observed_head", head, "tree_before", "t0", "tree_after", tree, "base_tree_sha256", tree, "rolled_back_attempt", 1.0,
			"base_attempt", 1.0, "restored", 1.0, "removed", 0.0)
	}
	abandoned := func(seq float64, cph string) Event {
		return ev(runmodel.EventRollbackAbandoned, "g", "attempt", 1.0, "intent_seq", seq, "cause", "interrupted", "checkpoint_head", cph)
	}
	done := &runmodel.RollbackRecord{Cause: "interrupted", Outcome: runmodel.RollbackDone, IntentSeq: 3, Checkpoint: cp, ObservedHead: head,
		TreeBefore: "t0", TreeAfter: tree, BaseTreeSHA256: tree, RolledBackAttempt: 1, BaseAttempt: 1, Restored: 1}
	att := func(rec *runmodel.RollbackRecord, class executor.ErrorClass) []runmodel.AttemptRecord {
		a := runmodel.AttemptRecord{N: 1, Outcome: executor.OutcomeUnknown, PGID: 9, RollbackEligible: &yes, InterruptedRollback: rec, ErrorClass: class}
		return []runmodel.AttemptRecord{a}
	}
	running := ev("task.running", "g", "attempt", 1.0, "rollback_eligible", true)
	withRecord := func(f func(r *runmodel.RollbackRecord)) []runmodel.AttemptRecord {
		r := *done
		f(&r)
		return att(&r, "")
	}
	full := func() []Event {
		return []Event{running, interrupted(""), intent(3), ev("task.pending", "g"), rolled(3)}
	}
	for _, c := range []struct {
		name   string
		evs    []Event
		atts   []runmodel.AttemptRecord
		kind   string // "" no finding, else the kind of the first finding
		detail string
	}{
		{"rolled back", []Event{running, interrupted(""), intent(3), ev("task.pending", "g"), rolled(3)}, att(done, ""), "", ""},
		{"duplicate intent", []Event{running, interrupted(""), intent(3), intent(4), ev("task.pending", "g"), rolled(3)}, att(done, ""),
			KindMismatch, "more than one rollback intent"},
		{"completion and abandonment", []Event{running, interrupted(""), intent(3), ev("task.pending", "g"), rolled(3), ev("task.failed", "g"), abandoned(3, head)},
			att(done, ""), KindMismatch, "more than one outcome"},
		{"wrong intent_seq", []Event{running, interrupted(""), intent(3), ev("task.pending", "g"), rolled(7)}, att(done, ""),
			KindMismatch, "names another intent"},
		{"attempt started while pending", []Event{running, interrupted(""), intent(3), ev("task.running", "g", "attempt", 2.0), ev("task.pending", "g"), rolled(3)},
			att(done, ""), KindMismatch, "started while the rollback was pending"},
		{"outcome not adjacent", []Event{running, interrupted(""), intent(3), ev("task.pending", "g"), ev("run.resumed", ""), rolled(3)}, att(done, ""),
			KindMismatch, "not adjacent"},
		{"open intent", []Event{running, interrupted(""), intent(3)}, att(&runmodel.RollbackRecord{Cause: "interrupted", IntentSeq: 3, Checkpoint: cp, BaseTreeSHA256: tree}, ""),
			KindCannotVerify, RollbackPending},
		{"pending at branch_moved", []Event{running, interrupted("branch_moved")}, att(nil, executor.ClassBranchMoved), KindCannotVerify, RollbackPending},
		{"pending at checkpoint_missing", []Event{running, interrupted("checkpoint_missing")}, att(nil, executor.ClassCheckpointMissing), KindCannotVerify, RollbackPending},
		{"abandoned at checkpoint_missing", []Event{running, interrupted("checkpoint_missing"), ev("task.failed", "g"), abandoned(0, "")},
			att(&runmodel.RollbackRecord{Cause: "interrupted", Outcome: runmodel.RollbackAbandonedOutcome}, executor.ClassCheckpointMissing), "", ""},
		{"abandonment with a head after checkpoint_missing", []Event{running, interrupted("checkpoint_missing"), ev("task.failed", "g"), abandoned(0, head)},
			att(&runmodel.RollbackRecord{Cause: "interrupted", Outcome: runmodel.RollbackAbandonedOutcome}, executor.ClassCheckpointMissing), KindMismatch, "names a checkpoint head"},
		{"rolled back without intent", []Event{running, interrupted("branch_moved"), ev("task.pending", "g"), rolled(0)}, att(done, executor.ClassBranchMoved),
			KindMismatch, "without a rollback intent"},
		{"failed without its class", []Event{running, interrupted(""), intent(3), ev("task.failed", "g"),
			ev(runmodel.EventRollbackFailed, "g", "attempt", 1.0, "intent_seq", 3.0, "cause", "interrupted")},
			att(&runmodel.RollbackRecord{Cause: "interrupted", Outcome: runmodel.RollbackFailedOutcome, IntentSeq: 3, Checkpoint: cp, BaseTreeSHA256: tree}, ""), KindMismatch, "rollback_failed"},
		{"eligibility cleared", full(), func() []runmodel.AttemptRecord { a := att(done, ""); a[0].RollbackEligible = nil; return a }(),
			KindMismatch, "stored eligibility"},
		{"eligibility set without the event", []Event{ev("task.running", "g", "attempt", 1.0), interrupted("")}, att(nil, ""),
			KindMismatch, "stored eligibility"},
		{"checkpoint head edited", full(), withRecord(func(r *runmodel.RollbackRecord) {
			r.Checkpoint = &runmodel.Checkpoint{Branch: "b", Head: "forged", HEAD: "b"}
		}),
			KindMismatch, "intent's journal event"},
		{"checkpoint removed", full(), withRecord(func(r *runmodel.RollbackRecord) { r.Checkpoint = nil }), KindMismatch, "intent's journal event"},
		{"copy's tree edited", []Event{running, interrupted(""), intent(3)}, att(&runmodel.RollbackRecord{Cause: "interrupted", IntentSeq: 3, Checkpoint: cp, BaseTreeSHA256: "forged"}, ""),
			KindMismatch, "intent's journal event"},
		{"abandoned at branch_moved", []Event{running, interrupted("branch_moved"), ev("task.failed", "g"), abandoned(0, head)},
			att(&runmodel.RollbackRecord{Cause: "interrupted", Outcome: runmodel.RollbackAbandonedOutcome, Checkpoint: cp}, executor.ClassBranchMoved), "", ""},
		{"abandonment's head not stored", []Event{running, interrupted("branch_moved"), ev("task.failed", "g"), abandoned(0, head)},
			att(&runmodel.RollbackRecord{Cause: "interrupted", Outcome: runmodel.RollbackAbandonedOutcome}, executor.ClassBranchMoved), KindMismatch, "disagrees with its journal event"},
		{"edited record", []Event{running, interrupted(""), intent(3), ev("task.pending", "g"), rolled(3)},
			att(func() *runmodel.RollbackRecord { r := *done; r.TreeAfter = "forged"; return &r }(), ""), KindMismatch, "disagrees with its journal event"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for i := range c.evs {
				c.evs[i].Index, c.evs[i].Seq = i, int64(i+1)
			}
			p := &Plan{Events: c.evs, Attempts: map[string][]runmodel.AttemptRecord{"g": c.atts}}
			items := interruptedRollbacks(p, "g")
			if c.kind == "" {
				if len(items) != 0 {
					t.Fatalf("items %+v", items)
				}
				return
			}
			found := false
			for _, it := range items {
				if it.Kind == c.kind && strings.Contains(it.Detail, c.detail) {
					found = true
				}
			}
			if !found {
				t.Fatalf("no %s %q in %+v", c.kind, c.detail, items)
			}
		})
	}
}
