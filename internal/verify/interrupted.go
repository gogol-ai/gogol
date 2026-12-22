package verify

import (
	"context"
	"fmt"
	"sort"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// RollbackPending is the detail of a task whose interrupted attempt's
// rollback has no outcome at the end of the journal.
const RollbackPending = "rollback pending"

// interruptedRollbacks checks the rollback of each stored-eligible attempt
// of task that was interrupted before it was judged: at most
// one intent, after the interruption and without a judgement; at most one
// outcome, naming the intent; each outcome adjacent to the task's
// transition out of Interrupted, to the state it implies; no attempt
// started while the rollback is pending; the stored record equal to the
// events. A rollback still pending makes the task not verifiable.
//
// Whether an attempt is eligible is read from the journal too: the
// task.running event that started it says so, and the stored column must
// agree, so that clearing it cannot take an attempt out of these checks.
func interruptedRollbacks(p *Plan, task string) []Item {
	var out []Item
	for _, a := range p.Attempts[task] {
		started, rollbackEvents := false, false
		for _, e := range p.Events {
			if e.Task != task {
				continue
			}
			if n, ok := e.Int("attempt"); !ok || n != a.N {
				continue
			}
			switch {
			case e.Type == "task.running":
				started = started || e.P["rollback_eligible"] == true
			case e.Type == runmodel.EventRollbackIntent || e.Type == runmodel.EventRollbackFailed || e.Type == runmodel.EventRollbackAbandoned,
				e.Type == runmodel.EventRolledBack && e.Str("cause") == runmodel.RollbackCauseInterrupted:
				rollbackEvents = true
			}
		}
		if started != a.Eligible() {
			out = append(out, Item{Task: task, What: fmt.Sprintf("attempt %d rollback_eligible", a.N), Recorded: fmt.Sprint(started),
				Now: fmt.Sprint(a.Eligible()), Kind: KindMismatch, Contrib: Mismatch, Count: CountRecord,
				Detail: "the stored eligibility of the attempt disagrees with the task.running event that started it"})
		}
		if started || a.Eligible() || rollbackEvents {
			out = append(out, interruptedRollback(p, task, a)...)
		}
	}
	return out
}

func isOutcome(typ string) bool {
	return typ == runmodel.EventRolledBack || typ == runmodel.EventRollbackFailed || typ == runmodel.EventRollbackAbandoned
}

func interruptedRollback(p *Plan, task string, a runmodel.AttemptRecord) []Item {
	var out []Item
	what := fmt.Sprintf("attempt %d interrupted rollback", a.N)
	bad := func(field, recorded, now, detail string) {
		w := what
		if field != "" {
			w += " " + field
		}
		out = append(out, Item{Task: task, What: w, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
			Contrib: Mismatch, Count: CountRecord})
	}
	interruption, intent, outcome := -1, -1, -1
	var intents, outcomes []Event
	for _, e := range p.Events {
		if e.Task != task {
			continue
		}
		n, ok := e.Int("attempt")
		if !ok || n != a.N {
			continue
		}
		switch {
		case e.Type == "task.interrupted" && e.Has("outcome") && interruption < 0:
			interruption = e.Index
		case e.Type == runmodel.EventRollbackIntent:
			intents = append(intents, e)
		case isOutcome(e.Type) && (e.Type != runmodel.EventRolledBack || e.Str("cause") == runmodel.RollbackCauseInterrupted):
			outcomes = append(outcomes, e)
		}
	}
	if len(intents) > 1 {
		bad("intent", fmt.Sprintf("seq %d", intents[0].Seq), fmt.Sprintf("seq %d", intents[1].Seq), "the journal records more than one rollback intent for the attempt")
	}
	if len(outcomes) > 1 {
		bad("outcome", outcomes[0].Type+fmt.Sprintf(" (seq %d)", outcomes[0].Seq), outcomes[1].Type+fmt.Sprintf(" (seq %d)", outcomes[1].Seq),
			"the journal records more than one outcome for the attempt's rollback")
	}
	class := ""
	if interruption >= 0 {
		class = p.Events[interruption].Str("error_class")
	}
	if len(intents) > 0 {
		in := intents[0]
		intent = in.Index
		switch {
		case a.Judgement != "":
			bad("intent", "unjudged attempt", "judged", "a rollback intent was recorded for a judged attempt")
		case interruption < 0 || in.Index < interruption:
			bad("intent", "after the interruption", fmt.Sprintf("seq %d", in.Seq), "the rollback intent does not follow the event that interrupted the attempt")
		}
	}
	r := a.InterruptedRollback
	if len(outcomes) > 0 {
		o := outcomes[0]
		outcome = o.Index
		seq, _ := o.Int("intent_seq")
		switch {
		case intent >= 0 && int64(seq) != intents[0].Seq:
			bad("intent_seq", fmt.Sprint(intents[0].Seq), fmt.Sprint(seq), o.Type+" names another intent than the attempt's")
		case intent >= 0 && o.Index < intent:
			bad("outcome", "after the intent", fmt.Sprintf("seq %d", o.Seq), o.Type+" precedes the intent it names")
		case intent < 0 && o.Type != runmodel.EventRollbackAbandoned:
			bad("outcome", "an intent", "none", o.Type+" without a rollback intent")
		case intent < 0 && seq != 0:
			bad("intent_seq", "0", fmt.Sprint(seq), "an abandonment without intent names an intent")
		case intent < 0 && class != string(executor.ClassBranchMoved) && class != string(executor.ClassCheckpointMissing):
			bad("outcome", "branch_moved or checkpoint_missing", class, "an abandonment without intent follows another interruption")
		}
		out = append(out, outcomeVsTransition(p, task, what, a, o)...)
		out = append(out, outcomeVsRecord(task, what, a, o, intents, class)...)
	} else if r != nil && r.Outcome != "" {
		bad("outcome", "absent", r.Outcome, "the attempt's record names a rollback outcome the journal does not record")
	}
	if intent >= 0 {
		out = append(out, recordVsIntent(task, what, r, intents[0])...)
	}
	if intent < 0 && r != nil && r.IntentSeq != 0 {
		bad("intent", "absent", fmt.Sprintf("seq %d", r.IntentSeq), "the attempt's record names a rollback intent the journal does not record")
	}

	// Pending from the intent, or from an interruption that stopped before
	// one, until the outcome.
	start := intent
	if start < 0 && (class == string(executor.ClassBranchMoved) || class == string(executor.ClassCheckpointMissing)) && a.Judgement == "" {
		start = interruption
	}
	if start < 0 {
		return out
	}
	end := outcome
	if end < 0 {
		end = len(p.Events)
	}
	for _, e := range p.Events[start:end] {
		if e.Task == task && e.Type == "task.running" {
			n, _ := e.Int("attempt")
			bad("pending", "no attempt started", fmt.Sprintf("attempt %d (seq %d)", n, e.Seq), "an attempt of the task started while the rollback was pending")
		}
	}
	if outcome < 0 {
		out = append(out, Item{Task: task, What: what, Kind: KindCannotVerify, Contrib: Unverifiable,
			Detail: RollbackPending + ": the interrupted attempt is neither rolled back nor abandoned; resume, or resume with --fail " + task})
	}
	return out
}

// outcomeVsTransition checks that o is appended in the transaction that
// moves the task out of Interrupted, to the state its kind implies.
func outcomeVsTransition(p *Plan, task, what string, a runmodel.AttemptRecord, o Event) []Item {
	var out []Item
	prev := Event{}
	if o.Index > 0 {
		prev = p.Events[o.Index-1]
	}
	want := "task.failed"
	ok := prev.Task == task && prev.Type == want
	if o.Type == runmodel.EventRolledBack {
		want = "task.pending or task.failed"
		ok = prev.Task == task && (prev.Type == "task.pending" || prev.Type == "task.failed")
	}
	if !ok {
		out = append(out, Item{Task: task, What: what + " transition", Recorded: want, Now: prev.Type, Kind: KindMismatch,
			Detail: o.Type + " is not adjacent to the task's transition out of Interrupted", Contrib: Mismatch, Count: CountRecord})
	}
	if o.Type == runmodel.EventRollbackFailed && (a.ErrorClass != executor.ClassRollbackFailed || prev.Str("error_class") != string(executor.ClassRollbackFailed)) {
		out = append(out, Item{Task: task, What: what + " class", Recorded: string(executor.ClassRollbackFailed), Now: string(a.ErrorClass), Kind: KindMismatch,
			Detail: "a failed rollback leaves the attempt with class rollback_failed", Contrib: Mismatch, Count: CountRecord})
	}
	return out
}

// recordVsIntent compares the stored record with the intent that started
// the rollback: the checkpoint (branch, head, what HEAD named), the copy's
// tree and the cause, all of which the record must have.
func recordVsIntent(task, what string, r *runmodel.RollbackRecord, in Event) []Item {
	var out []Item
	bad := func(field, recorded, now string) {
		out = append(out, Item{Task: task, What: what + " " + field, Recorded: recorded, Now: now, Kind: KindMismatch,
			Detail: "the stored rollback record disagrees with its intent's journal event", Contrib: Mismatch, Count: CountRecord})
	}
	if r == nil {
		bad("record", runmodel.EventRollbackIntent, "absent")
		return out
	}
	cp := runmodel.Checkpoint{}
	if r.Checkpoint != nil {
		cp = *r.Checkpoint
	}
	for _, f := range []struct{ key, now string }{
		{"checkpoint_branch", cp.Branch}, {"checkpoint_head", cp.Head}, {"checkpoint_HEAD", cp.HEAD},
		{"base_tree_sha256", r.BaseTreeSHA256}, {"cause", r.Cause},
	} {
		want := in.Str(f.key)
		if want == "" || want != f.now {
			bad(f.key, want, f.now)
		}
	}
	return out
}

// outcomeVsRecord compares the attempt's stored interrupted rollback
// record with its outcome event (and the intent's heads).
func outcomeVsRecord(task, what string, a runmodel.AttemptRecord, o Event, intents []Event, class string) []Item {
	var out []Item
	bad := func(field, recorded, now, detail string) {
		out = append(out, Item{Task: task, What: what + " " + field, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
			Contrib: Mismatch, Count: CountRecord})
	}
	const vs = "the stored rollback record disagrees with its journal event"
	r := a.InterruptedRollback
	if r == nil {
		bad("record", o.Type, "absent", "the attempt has no stored interrupted rollback record")
		return out
	}
	want := map[string]string{runmodel.EventRolledBack: runmodel.RollbackDone, runmodel.EventRollbackFailed: runmodel.RollbackFailedOutcome,
		runmodel.EventRollbackAbandoned: runmodel.RollbackAbandonedOutcome}[o.Type]
	if r.Outcome != want {
		bad("outcome", want, r.Outcome, vs)
	}
	if seq, _ := o.Int("intent_seq"); int64(seq) != r.IntentSeq {
		bad("intent_seq", fmt.Sprint(seq), fmt.Sprint(r.IntentSeq), vs)
	}
	intentHead := ""
	if len(intents) > 0 {
		intentHead = intents[0].Str("checkpoint_head")
	}
	recordHead := ""
	if r.Checkpoint != nil {
		recordHead = r.Checkpoint.Head
	}
	switch o.Type {
	case runmodel.EventRolledBack:
		for _, f := range []struct{ key, now string }{
			{"tree_before", r.TreeBefore}, {"tree_after", r.TreeAfter}, {"base_tree_sha256", r.BaseTreeSHA256},
			{"rolled_back_attempt", fmt.Sprint(r.RolledBackAttempt)}, {"base_attempt", fmt.Sprint(r.BaseAttempt)},
			{"restored", fmt.Sprint(r.Restored)}, {"removed", fmt.Sprint(r.Removed)}, {"observed_head", r.ObservedHead},
			{"checkpoint_head", recordHead},
		} {
			rec := o.Str(f.key)
			if n, ok := o.Int(f.key); ok {
				rec = fmt.Sprint(n)
			}
			if rec != f.now {
				bad(f.key, rec, f.now, vs)
			}
		}
		if r.RolledBackAttempt != a.N {
			bad("rolled_back_attempt", fmt.Sprint(a.N), fmt.Sprint(r.RolledBackAttempt), "the record undid another attempt than the one it is stored on")
		}
		if o.Str("observed_head") != o.Str("checkpoint_head") || o.Str("checkpoint_head") != intentHead {
			bad("observed_head", o.Str("checkpoint_head"), o.Str("observed_head"), "the branch was not at the checkpoint's head when the rollback was decided")
		}
		if r.TreeAfter == "" || r.TreeAfter != r.BaseTreeSHA256 {
			bad("tree_after", short12(r.BaseTreeSHA256), short12(r.TreeAfter), "a completed rollback left another tree than the attempt's copy")
		}
	case runmodel.EventRollbackAbandoned:
		head := o.Str("checkpoint_head")
		switch {
		case class == string(executor.ClassCheckpointMissing) && head != "":
			bad("checkpoint_head", "none", short12(head), "an abandonment after checkpoint_missing names a checkpoint head")
		case len(intents) > 0 && head != intentHead:
			bad("checkpoint_head", short12(intentHead), short12(head), "the abandonment names another checkpoint head than the intent")
		case head != recordHead:
			bad("checkpoint_head", short12(head), short12(recordHead), vs)
		}
	}
	return out
}

// checkInterruptedHeads checks each completed interrupted rollback against
// git: the task's next recorded commit holds the
// checkpoint's head, equal to it or a descendant of it. Otherwise the
// branch lost it: previous_commit_missing, a finding about the branch's
// history, not a failed rollback.
func (v *verifier) checkInterruptedHeads(ctx context.Context) error {
	if v.run.Worktree == nil {
		return nil
	}
	tasks := make([]string, 0, len(v.p.Attempts))
	for task := range v.p.Attempts {
		tasks = append(tasks, task)
	}
	sort.Strings(tasks)
	for _, task := range tasks {
		atts := v.p.Attempts[task]
		if !v.inTask(task) {
			continue
		}
		for i, a := range atts {
			// The checkpoint's head as the journal has it: the record's is
			// compared with it by the lifecycle checks.
			head := ""
			for _, e := range v.p.Events {
				if n, ok := e.Int("attempt"); e.Task == task && ok && n == a.N && e.Type == runmodel.EventRolledBack && e.Str("cause") == runmodel.RollbackCauseInterrupted {
					head = e.Str("checkpoint_head")
					break
				}
			}
			if head == "" {
				continue
			}
			var next *runmodel.AttemptRecord
			for j := i + 1; j < len(atts); j++ {
				if atts[j].CommitSHA != "" {
					next = &atts[j]
					break
				}
			}
			if next == nil {
				continue
			}
			ok := next.CommitSHA == head
			if !ok {
				in, err := v.git.IsAncestor(ctx, v.top, head, next.CommitSHA)
				if err != nil {
					return err
				}
				ok = in
			}
			if !ok {
				v.rep.Add(Item{Task: task, What: fmt.Sprintf("attempt %d interrupted rollback", a.N), Recorded: "checkpoint " + short12(head),
					Now: "commit " + short12(next.CommitSHA), Kind: KindMismatch, Contrib: Mismatch, Count: CountTree,
					Detail: fmt.Sprintf("previous_commit_missing: the checkpoint's head is not in the history of attempt %d's run commit: the branch was rewritten after the rollback", next.N)})
			}
		}
	}
	return nil
}
