package group

// The names and the payloads of the events a store appends to a group's journal with a
// change it applies. What an event says is decided here; the store sets the
// ids it gave (of an operation, of an intent) and serializes the result.
// The journal is a hash chain over the serialized payloads, so a key or a
// value's type is part of the stored format, as is a missing list: null for
// members, [] for the other lists.

// Types of the events of a group's journal.
const (
	EventCreated              = "group.created"
	EventOperationStarted     = "operation.started"
	EventOperationEnded       = "operation.ended"
	EventLaunchFailed         = "launch.failed"
	EventResultRecorded       = "result.recorded"
	EventResultReconciled     = "result.reconciled"
	EventRunReplaced          = "run.replaced"
	EventLandingChecked       = "landing.checked"
	EventLandingIntended      = "landing.intended"
	EventLandingExpectedHead  = "landing.expected_head"
	EventLandingStopped       = "landing.stopped"
	EventLandingAbandoned     = "landing.abandoned"
	EventMemberLandingStarted = "member.landing_started"
	EventMemberLandingEnded   = "member.landing_ended"
	EventMemberLanded         = "member.landed"
	EventLanded               = "group.landed"
	EventLandedOutsideIntent  = "group.landed_outside_intent"
)

// OperationEndedEvent is the event that ends o: launch.failed for an
// operation whose launch failed, and otherwise operation.ended.
func OperationEndedEvent(o Operation) string {
	if o.LaunchFailed() {
		return EventLaunchFailed
	}
	return EventOperationEnded
}

// ResultEvent is the event that records r: result.reconciled for a result
// read from the member's state, and otherwise result.recorded.
func ResultEvent(r Result) string {
	if r.Reconciled {
		return EventResultReconciled
	}
	return EventResultRecorded
}

// LandedEvent is the event that ends the landing of the group in state:
// group.landed_outside_intent when it did not go as intended, and otherwise
// group.landed.
func LandedEvent(state string) string {
	if state == LandingOutside {
		return EventLandedOutsideIntent
	}
	return EventLanded
}

// CreatedDetail is the payload of group.created.
func CreatedDetail(g Group) map[string]any {
	var members []map[string]any
	for _, m := range g.Members {
		members = append(members, map[string]any{"id": m.ID, "dir": m.Dir, "workflow": m.Workflow, "depends_on": orEmpty(m.DependsOn)})
	}
	return map[string]any{"name": g.Name, "file": g.FilePath, "file_sha256": g.FileSHA256, "members": members}
}

// OperationStartedDetail is the payload of operation.started.
func OperationStartedDetail(o Operation) map[string]any {
	m := map[string]any{"operation": o.ID, "kind": o.Kind, "number": o.Number, "run_id": o.RunID, "lock_file": o.LockFile}
	if o.Check {
		m["check"] = true
	}
	if o.Kind == KindLaunch {
		m["workflow_sha256"] = o.WorkflowSHA256
		m["dependencies"] = orEmpty(o.Deps)
	}
	return m
}

// RunReplacedDetail is the payload of run.replaced for the launch o.
func RunReplacedDetail(o Operation) map[string]any {
	return map[string]any{"replaced": o.Replaces, "by": o.RunID, "operation": o.ID}
}

// OperationEndedDetail is the payload of operation.ended, and of
// launch.failed for an operation whose launch failed.
func OperationEndedDetail(o Operation) map[string]any {
	m := map[string]any{"operation": o.ID, "kind": o.Kind, "run_id": o.RunID, "outcome": o.Outcome,
		"receipt": map[string]any{"begin": o.ReceiptBegin, "end": o.ReceiptEnd}}
	if o.ExitCode != nil {
		m["exit_code"] = *o.ExitCode
	}
	if o.LaunchFailed() {
		m["leftover"] = o.Leftover
	}
	return m
}

// ResultDetail is the payload of result.recorded and result.reconciled.
func ResultDetail(r Result) map[string]any {
	return map[string]any{"run_id": r.RunID, "status": r.Status, "journal_head": r.JournalHead,
		"branch_tip": r.BranchTip, "tree_sha256": r.Tree, "dir": r.Dir, "marks": r.Marks}
}

// IntentDetail is the payload of landing.intended.
func IntentDetail(in Intent) map[string]any {
	var members []map[string]any
	for _, m := range in.Members {
		members = append(members, map[string]any{"member": m.Member, "run_id": m.RunID, "branch": m.Branch, "expected_head": m.ExpectedHead})
	}
	return map[string]any{"intent": in.ID, "mode": in.Mode, "no_sandbox": in.NoSandbox, "members": members}
}

// IntentClosedDetail is the payload of the event that closes or abandons an
// intent: the caller's keys and the intent.
func IntentClosedDetail(intent int64, detail map[string]any) map[string]any {
	m := map[string]any{}
	for k, v := range detail {
		m[k] = v
	}
	m["intent"] = intent
	return m
}

// ExpectedHeadDetail is the payload of landing.expected_head.
func ExpectedHeadDetail(intent int64, head string) map[string]any {
	return map[string]any{"intent": intent, "expected_head": head}
}

// LandingStartedDetail is the payload of member.landing_started.
func LandingStartedDetail(intent, operation int64) map[string]any {
	return map[string]any{"intent": intent, "operation": operation}
}

// LandingEndedDetail is the payload of member.landing_ended.
func LandingEndedDetail(intent int64, ended string) map[string]any {
	return map[string]any{"intent": intent, "ended": ended}
}

// LandingDetail is the payload of member.landed.
func LandingDetail(l Landing) map[string]any {
	return map[string]any{"run_id": l.RunID, "branch": l.Branch, "head_before": l.HeadBefore,
		"commit": l.Commit, "mode": l.Mode, "gate": l.Gate, "no_sandbox": l.NoSandbox, "overrides": orEmpty(l.Overrides),
		"already_contained": l.Contained, "journal_head": l.JournalHead, "intent": l.IntentID, "conforms": l.Conforms, "why": l.Why}
}

// orEmpty is s, or an empty list for nil: it encodes as [], not null.
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
