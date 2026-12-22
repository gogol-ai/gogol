package group

import "slices"

// Settle is what a group command does with a member's latest operation that
// has no recorded end.
type Settle string

const (
	// SettleAlive: the operation's lock is held, so its child, or the group
	// command that started it, is alive. The command refuses.
	SettleAlive Settle = "alive"
	// SettleAdopt: a launch whose run exists. The run is the member's.
	SettleAdopt Settle = "adopt"
	// SettleLaunchFailed: a launch whose run does not exist and can no
	// longer be created.
	SettleLaunchFailed Settle = "launch_failed"
	// SettleReconcile: a resume that ended; the result is read from the
	// member's state.
	SettleReconcile Settle = "reconcile"
	// SettleRecoverLanding: a landing whose outcome is not known: the
	// landing recovery of the group decides.
	SettleRecoverLanding Settle = "recover_landing"
	// SettleCheckEnded: a landing check, which changes nothing: it only
	// gets its end recorded.
	SettleCheckEnded Settle = "check_ended"
)

// SettleInput is what is known about an operation with no recorded end.
type SettleInput struct {
	Kind      string
	Check     bool // a landing that only checks
	LockHeld  bool
	RunExists bool   // the run of the operation exists in the member's state
	ExitCode  *int   // of the child, when the group saw it end
	Leftover  string // a branch or worktree of the reserved id that exists
}

// SettleDecision is the decision and, for a failed launch, what is recorded
// with it.
type SettleDecision struct {
	Action   Settle
	ExitCode *int
	Leftover string
}

// SettleOperation decides. A held lock always means alive: a launch that
// may still create its run must not get a second run, whatever else is
// known.
func SettleOperation(in SettleInput) SettleDecision {
	if in.LockHeld {
		return SettleDecision{Action: SettleAlive}
	}
	switch in.Kind {
	case KindLaunch:
		if in.RunExists {
			return SettleDecision{Action: SettleAdopt}
		}
		return SettleDecision{Action: SettleLaunchFailed, ExitCode: in.ExitCode, Leftover: in.Leftover}
	case KindResume:
		return SettleDecision{Action: SettleReconcile}
	default:
		if in.Check {
			return SettleDecision{Action: SettleCheckEnded}
		}
		return SettleDecision{Action: SettleRecoverLanding}
	}
}

// CarryMarks returns the marks of a new result of run: its own and those of
// every earlier result of the same run. A mark is for the life of the run;
// results of other runs (an earlier launch) give none.
func CarryMarks(earlier []Result, member, run string, own Marks) Marks {
	out := own
	for _, r := range earlier {
		if r.Member == member && r.RunID == run {
			out = out.Merge(r.Marks)
		}
	}
	return out
}

// Receipt is the two journal heads a child command left: when it had taken
// ownership of the run and just before it gave it up. End is "" when the
// child was killed.
type Receipt struct {
	Begin string
	End   string
	Op    int64
	Kind  string
	Check bool
	// Exit is the child's exit code, nil when no group command saw it end.
	Exit *int
}

// JournalEvent is an event of a member's journal as far as the group looks
// at it: its hash and whether it executes a task.
type JournalEvent struct {
	Hash string
	Task bool // a task.* event
	Type string
}

// Covering returns the receipt whose two heads the event at index i lies
// between: after its first head and not after its second. A receipt with no
// second head, or with a head the journal does not hold, covers nothing.
func Covering(events []JournalEvent, receipts []Receipt, i int) *Receipt {
	pos := map[string]int{}
	for j, e := range events {
		pos[e.Hash] = j
	}
	for k := range receipts {
		r := &receipts[k]
		if r.End == "" {
			continue
		}
		b, okB := pos[r.Begin]
		e, okE := pos[r.End]
		if okB && okE && b < i && i <= e {
			return r
		}
	}
	return nil
}

// ContinuedOutside reports whether a task event of the journal lies outside
// every receipt: before a first head, after a second head, or within a
// receipt that has no second head. Events that execute no task do not
// count.
func ContinuedOutside(events []JournalEvent, receipts []Receipt) bool {
	for i, e := range events {
		if e.Task && Covering(events, receipts, i) == nil {
			return true
		}
	}
	return false
}

// Done reports whether a member is done: its latest result is succeeded and
// carries no mark, and each dependency record of its launch equals that
// dependency's current result by run id and tree hash, that result being
// succeeded and unmarked itself.
func Done(g *Group, member string) bool { return NotDone(g, member) == "" }

// NotDone says why a member is not done, "" when it is.
func NotDone(g *Group, member string) string {
	launch := g.LatestLaunch(member)
	if launch == nil {
		return "not started"
	}
	if launch.Outcome == OutcomeLaunchFailed || launch.Outcome == OutcomeNotStarted {
		return "launch failed"
	}
	r := g.LatestResult(member)
	switch {
	case r == nil:
		return "its run has no recorded result"
	case r.Marks.Any():
		return "its result is marked " + r.Marks.String()
	case r.Status != StatusSucceeded:
		return "its run is " + r.Status
	}
	if stale := StaleDeps(g, member); len(stale) > 0 {
		return "it used an earlier result of " + stale[0]
	}
	// The result it was started against is still the current one, but is
	// no longer one to rely on: marked, or its run no longer succeeded.
	for _, d := range launch.Deps {
		cur := g.LatestResult(d.Member)
		switch {
		case cur.Marks.Any():
			return "the result of " + d.Member + " it used is now marked " + cur.Marks.String()
		case cur.Status != StatusSucceeded:
			return "the run of " + d.Member + " it used is now " + cur.Status
		}
	}
	return ""
}

// StaleDeps returns the members whose current result is not the one the
// member's launch was started against.
func StaleDeps(g *Group, member string) []string {
	launch := g.LatestLaunch(member)
	if launch == nil {
		return nil
	}
	var out []string
	for _, d := range launch.Deps {
		cur := g.LatestResult(d.Member)
		if cur == nil || cur.RunID != d.RunID || cur.Tree != d.Tree {
			out = append(out, d.Member)
		}
	}
	return out
}

// FirstNotDone returns the first member in order that is not done, or nil.
func FirstNotDone(g *Group) *Member {
	for i := range g.Members {
		if !Done(g, g.Members[i].ID) {
			return &g.Members[i]
		}
	}
	return nil
}

// Verdict is the group's status from its members: succeeded when every
// member is done, otherwise what the first member that is not done says:
// launch_failed, the mark of its result, or the status of its run.
// running means the member it stopped at has no run or result yet.
func Verdict(g *Group) string {
	m := FirstNotDone(g)
	if m == nil {
		return StatusSucceeded
	}
	launch := g.LatestLaunch(m.ID)
	if launch == nil {
		return StatusRunning
	}
	if launch.Outcome == OutcomeLaunchFailed || launch.Outcome == OutcomeNotStarted {
		return StatusLaunchFailed
	}
	r := g.LatestResult(m.ID)
	switch {
	case r == nil:
		return StatusRunning
	case r.Marks.Any():
		return r.Marks.Status()
	case r.Status != StatusSucceeded:
		return r.Status
	}
	// Succeeded, unmarked, and not done: a dependency has another result.
	return StatusDependencyChanged
}

// Conformance is whether a member's landing was made by the intent.
type Conformance struct {
	Conforms bool
	Why      string
}

// Evidence is what a landing is judged by besides its record.
type Evidence struct {
	// Journal: the member's journal verifies and holds the head of the
	// run's latest recorded result.
	Journal bool
	// Moved: the reflog of the landing's branch shows a landing of gogol
	// for this run moving the branch to the landed commit.
	Moved bool
}

// Conforms decides whether a landing conforms to an intent: it was made by
// a landing operation of the group, its record lying between the two heads
// of that operation's receipt, and the record names the intent's branch,
// mode and sandbox setting, starts from the intent's expected HEAD and
// carries no override. events is the member's journal; receipts those of
// the group's operations on the run; ev what was found outside the record.
func Conforms(in *Intent, l Landing, events []JournalEvent, receipts []Receipt, ev Evidence) Conformance {
	no := func(why string) Conformance { return Conformance{Why: why} }
	if !ev.Journal {
		return no("the member's journal does not verify, or no longer holds the head the group recorded, so its landing record cannot be confirmed")
	}
	if in == nil {
		return no("it was made when the group had no landing intent")
	}
	im := in.Member(l.Member)
	if im == nil || im.RunID != l.RunID {
		return no("the intent does not name this run")
	}
	i := slices.IndexFunc(events, func(e JournalEvent) bool { return e.Hash == l.JournalHead })
	if i < 0 {
		return no("its record is not in the member's journal")
	}
	var landings []Receipt
	open := false
	for _, r := range receipts {
		if r.Kind == KindLanding && !r.Check {
			landings = append(landings, r)
			open = open || r.End == ""
		}
	}
	by := Covering(events, landings, i)
	if by == nil {
		if open {
			return no("it could not be confirmed as the group's: a landing command of the group was killed before it reported its end")
		}
		return no("it was not made by a landing command of the group")
	}
	// A receipt says who wrote the record, not who moved the branch. A
	// command that found the run already in the branch moved nothing: the
	// landing is the group's only if an earlier landing command of the
	// group for this run can have moved it, that is, one that took the run
	// and did not end as a refusal that changed nothing.
	// A run that added nothing to the branch (the commit before the landing
	// is the landed one) needed no move at all.
	// Such a command proves only that it could have moved the branch; that
	// a landing of gogol did move it is what the branch's own log says.
	if l.Contained && l.HeadBefore != l.Commit {
		if !slices.ContainsFunc(landings, func(r Receipt) bool {
			return r.Op < by.Op && r.Begin != "" && (r.Exit == nil || *r.Exit != ExitRefused)
		}) {
			return no("the branch already held the run when the group's landing command started, and no earlier landing command of the group can have moved it")
		}
		if !ev.Moved {
			return no("the branch already held the run when the group's landing command started, and the branch's reflog does not show a landing of gogol moving it there")
		}
	}
	switch {
	case l.Branch != im.Branch:
		return no("it went into " + l.Branch + ", the intent names " + im.Branch)
	case l.Mode != in.Mode:
		return no("it was made by " + l.Mode + ", the intent names " + in.Mode)
	case l.NoSandbox != in.NoSandbox:
		return no("its sandbox setting is not the intent's")
	case l.HeadBefore != im.ExpectedHead:
		return no("it started from " + l.HeadBefore + ", the intent expects " + im.ExpectedHead)
	case len(l.Overrides) > 0:
		return no("it carries an override")
	}
	return Conformance{Conforms: true}
}
