//go:build unix

package group

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/gogol-ai/gogol/internal/hook"
	"github.com/gogol-ai/gogol/internal/journal"
)

// A group command's operations on its members' runs: reconciling
// their results, settling operations left without an end, and recording
// the operations it starts. A member's run lives in the member's own state
// directory: the group reads it there and writes only its own state.

// Refusal is a group command refused before it changed anything of the
// kind it refuses (exit code 2).
type Refusal struct{ Msg string }

func (r *Refusal) Error() string { return r.Msg }

// Refusef makes a Refusal.
func Refusef(format string, a ...any) error { return &Refusal{Msg: fmt.Sprintf(format, a...)} }

// MemberRun is a member's run as its own state shows it now.
type MemberRun struct {
	State
	Exists   bool // the run exists
	Owned    bool // a live process owns it
	StateDir string
	// Journal is the verification of the run's chain, Events its events.
	Journal journal.Report
	Events  []JournalEvent
}

// OpsEnv is everything the group's operations do outside their own
// decisions, in five roles: reading the group and its members, what a
// launch makes, recording, running members' commands, and telling the
// operator. One value usually implements all of them.
type OpsEnv interface {
	OpsState
	OpsLaunch
	OpsRecorder
	OpsChildren
	OpsObserver
}

// OpsState reads the group and what exists of its members' runs.
type OpsState interface {
	// Group is the group as recorded now.
	Group() *Group
	// ReadRun reads the run runID of member m from the member's own state.
	// A run that does not exist is not an error: Exists is false.
	ReadRun(m Member, runID string) (*MemberRun, error)
	// CheckDeps checks every recorded dependency against its recorded tree:
	// its snapshot is verified, or, for a launch recorded before snapshots,
	// its run directory is hashed. changed lists the members that differ,
	// and the error describes the first that differs or cannot be checked.
	CheckDeps(deps []DepRecord) (changed []string, err error)
	// Leftover says what of the reserved run id exists although the run
	// does not, as the text recorded with a failed launch; "" for nothing.
	Leftover(m Member, runID string) string
	// LockHeld reports whether an operation's lock is held.
	LockHeld(lockFile string) (bool, error)
	// Receipt reads the receipt the operation's child left with its lock.
	Receipt(lockFile string) (begin, end string, err error)
}

// OpsLaunch is what a launch needs beyond reading and recording: a run id,
// the workflow's sum, and the snapshots of the results it is started
// against.
type OpsLaunch interface {
	// NewRunID is a new run id.
	NewRunID() string
	// WorkflowSHA256 is the SHA-256 of the member's workflow file, "" if it
	// cannot be read.
	WorkflowSHA256(m Member) string
	// SnapshotDir is where a launch of m with runID keeps the snapshots of
	// its dependencies: in the member's own state directory.
	SnapshotDir(m Member, runID string) string
	// ScanDep hashes the directory of dependency d as the evidence anchor
	// hashes a working directory and returns its tree; an error is a
	// directory that cannot be hashed. The scan is kept for d's snapshot.
	ScanDep(d DepRecord) (tree string, err error)
	// SnapshotUnfit says why d's tree, as ScanDep last scanned it, cannot
	// be given as a snapshot; nil when it can.
	SnapshotUnfit(d DepRecord) error
	// WriteSnapshot makes d's snapshot at d.Snapshot from its scan, which
	// is then let go.
	WriteSnapshot(d DepRecord) error
	// VerifySnapshot checks that d's snapshot is of the recorded tree.
	VerifySnapshot(d DepRecord) error
}

// OpsRecorder records in the group. Every method changes what
// OpsState.Group returns.
type OpsRecorder interface {
	AddResult(r Result) error
	// StartOperation records op and returns its id. intent, if not 0, is
	// the open landing intent whose member op starts landing: that is
	// recorded with it, and the landing becomes partial.
	StartOperation(op Operation, intent int64) (int64, error)
	// EndOperation records op's end and, if res is not nil, the result of
	// its run, in one transaction.
	EndOperation(op Operation, res *Result) error
}

// OpsChildren runs a member's command as a child process.
type OpsChildren interface {
	// RunChild starts gogol with spec.Args in the member's directory, under
	// op's lock and with the group's variables, waits for it while passing
	// on every signal once, and returns its exit code; started is false
	// when the child could not be started (nothing is then running).
	RunChild(op Operation, spec OpSpec) (exit int, started bool, err error)
}

// OpsObserver is told what the operations do; it changes nothing they
// read.
type OpsObserver interface {
	Say(format string, a ...any)  // to the operator
	Warn(format string, a ...any) // a problem, on the error stream
}

// Ops runs a group command's operations on its members' runs.
type Ops struct {
	env OpsEnv
	// stateDir is the group command's state directory, where the locks of
	// its operations live.
	stateDir string
}

// NewOps makes the operations of a group command whose world is env and
// whose state directory is stateDir.
func NewOps(env OpsEnv, stateDir string) *Ops { return &Ops{env: env, stateDir: stateDir} }

// DepRecords are the results a launch of m is started against: the current
// result of every member it depends on, directly or through others. Each
// is reconciled first: a result recorded when an earlier member ended says
// nothing about what happened to its run since.
func (o *Ops) DepRecords(m Member) ([]DepRecord, error) {
	deps := Transitive(o.env.Group().Members, m.ID)
	for _, id := range deps {
		if err := o.Reconcile(*o.env.Group().Member(id), false); err != nil {
			return nil, err
		}
	}
	g := o.env.Group()
	var out []DepRecord
	for _, id := range deps {
		r := g.LatestResult(id)
		if r == nil || !Done(g, id) {
			return nil, Refusef("member %s depends on %s, which is not done (%s)", m.ID, id, NotDone(g, id))
		}
		out = append(out, DepRecord{Member: id, RunID: r.RunID, JournalHead: r.JournalHead, Tree: r.Tree, Dir: r.Dir})
	}
	return out, nil
}

// Reconcile reads the member's run and records a new result when its state
// differs from the latest recorded one (or none is recorded). afterOp: an
// operation of the group on the run just ended, so the directories of its
// dependencies are hashed again and the result is not marked reconciled. A
// run owned by a live process refuses.
func (o *Ops) Reconcile(m Member, afterOp bool) error {
	return o.ReconcileWith(m, afterOp, afterOp)
}

// ReconcileWith is Reconcile; hashDeps: hash the directories of the
// member's dependencies and mark the result with those that changed (after
// a run or a resume; a landing compares them itself, and what a gate's
// check wrote is not what the run saw).
func (o *Ops) ReconcileWith(m Member, afterOp, hashDeps bool) error {
	res, err := o.ResultOf(m, afterOp, hashDeps, nil)
	if err != nil || res == nil {
		return err
	}
	return o.env.AddResult(*res)
}

// ReconcileAll reconciles every member that has a run, in order.
func (o *Ops) ReconcileAll() error {
	for _, m := range o.env.Group().Members {
		if err := o.Reconcile(m, false); err != nil {
			return err
		}
	}
	return nil
}

// ResultOf is the result to record for a member from its state now, nil
// when the latest recorded one still says everything. ending is an
// operation on the run whose end is being recorded with the result: its
// receipt counts although the group's records do not hold it yet.
func (o *Ops) ResultOf(m Member, afterOp, hashDeps bool, ending *Operation) (*Result, error) {
	g := o.env.Group()
	runID := g.Run(m.ID)
	if runID == "" {
		return nil, nil
	}
	st, err := o.env.ReadRun(m, runID)
	if err != nil {
		return nil, Refusef("member %s: the state of its run %s cannot be read: %v", m.ID, runID, err)
	}
	if !st.Exists {
		return nil, Refusef("member %s: its run %s is not in the state of %s (%s)", m.ID, runID, m.Dir, st.StateDir)
	}
	if st.Owned {
		return nil, Refusef("run %s of member %s is being executed by another gogol process; wait for it to end", runID, m.ID)
	}
	latest := g.LatestResult(m.ID)
	var own Marks
	if hashDeps {
		if launch := g.LatestLaunch(m.ID); launch != nil {
			own.ChangedDeps, _ = o.env.CheckDeps(launch.Deps)
		}
	}
	// 1. The journal must continue the recorded one: its chain verifies and
	// holds the head of the latest result of this run; with no result yet
	// it verifies from the genesis of the id the group reserved. This is
	// checked every time, also when nothing else differs: an event changed
	// in the middle of the journal leaves its stored head, the branch and
	// the tree as they were.
	switch {
	case !st.Journal.OK() || st.Journal.Old != 0:
		own.JournalMismatch = true
	case latest != nil:
		if _, ok := st.Journal.Find(latest.JournalHead); !ok {
			own.JournalMismatch = true
		}
	}
	// 3. A member with dependencies is continued only by the group: every
	// task event lies between the two heads of a receipt.
	if len(m.DependsOn) > 0 {
		receipts := g.Receipts(m.ID, runID)
		if ending != nil && ending.ReceiptBegin != "" {
			receipts = append(receipts, Receipt{Begin: ending.ReceiptBegin, End: ending.ReceiptEnd, Op: ending.ID, Kind: ending.Kind, Check: ending.Check, Exit: ending.ExitCode})
		}
		own.ContinuedOutside = ContinuedOutside(st.Events, receipts)
	}
	// 2. A mark is for the life of the run.
	marks := CarryMarks(g.Results, m.ID, runID, own)
	if latest != nil && latest.Same(st.State) && latest.Marks.Equal(marks) {
		return nil, nil
	}
	if latest != nil && own.JournalMismatch && !latest.Marks.JournalMismatch {
		o.env.Warn("gogol: member %s: the journal of run %s no longer holds the head the group recorded (%s), or does not verify: its result is marked %s\n",
			m.ID, runID, latest.JournalHead, StatusJournalMismatch)
	}
	return &Result{Member: m.ID, RunID: runID, Status: st.Status, JournalHead: st.JournalHead, BranchTip: st.BranchTip, Tree: st.Tree, Dir: st.Dir,
		Reconciled: !afterOp, Marks: marks}, nil
}

// MarkChangedSnapshots checks the snapshots of every member whose latest
// result is usable and was run against snapshots: one that no longer
// verifies cannot be put back, so the member's result is marked
// dependency_changed, and the member is no longer done. Without this a
// group whose members were all done would have no way on: group land
// refuses the snapshot, and group resume has nothing to resume.
func (o *Ops) MarkChangedSnapshots() error {
	for _, m := range o.env.Group().Members {
		g := o.env.Group()
		launch := g.LatestLaunch(m.ID)
		r := g.LatestResult(m.ID)
		if launch == nil || len(launch.Deps) == 0 || launch.Deps[0].Snapshot == "" || r == nil || r.RunID != launch.RunID ||
			r.Status != StatusSucceeded || r.Marks.Any() {
			continue
		}
		if _, err := o.env.CheckDeps(launch.Deps); err == nil {
			continue
		} else {
			o.env.Warn("gogol: member %s: %v; its result is marked %s\n", m.ID, err, StatusDependencyChanged)
		}
		if err := o.ReconcileWith(m, false, true); err != nil {
			return err
		}
	}
	return nil
}

// Settle ends every member's latest operation that has no recorded end, or
// refuses while one is alive. A landing whose outcome is not known only
// gets its receipt recorded: the landing of the group recovers it.
func (o *Ops) Settle() error {
	for _, m := range o.env.Group().Members {
		op := o.env.Group().Unended(m.ID)
		if op == nil {
			continue
		}
		held, err := o.env.LockHeld(op.LockFile)
		if err != nil {
			return fmt.Errorf("probe the lock of %s: %w", DescribeOp(*op), err)
		}
		in := SettleInput{Kind: op.Kind, Check: op.Check, LockHeld: held}
		if !held && op.Kind == KindLaunch {
			st, err := o.env.ReadRun(m, op.RunID)
			if err != nil {
				return Refusef("member %s: %v", m.ID, err)
			}
			in.RunExists = st.Exists
			if !st.Exists {
				in.Leftover = o.env.Leftover(m, op.RunID)
			}
		}
		d := SettleOperation(in)
		if d.Action == SettleAlive {
			return Refusef("%s is still alive (its command, or the group command that started it, is running); nothing was started. Wait for it to end, then run the command again",
				DescribeOp(*op))
		}
		switch d.Action {
		case SettleAdopt, SettleReconcile:
			if d.Action == SettleAdopt {
				o.env.Say("Member %s: run %s of an interrupted group command exists and is adopted\n", m.ID, op.RunID)
			}
			if err := o.EndRunOp(m, *op, nil, d); err != nil {
				return err
			}
		default:
			if err := o.EndOp(*op, nil, d); err != nil {
				return err
			}
			if d.Action == SettleLaunchFailed {
				o.env.Say("Member %s: the launch of run %s made no run and is recorded as failed\n", m.ID, op.RunID)
			}
		}
	}
	return nil
}

// DescribeOp names an operation in messages.
func DescribeOp(op Operation) string {
	kind := op.Kind
	if op.Check {
		kind = "landing check"
	}
	return fmt.Sprintf("the %s %d of member %s (run %s)", kind, op.Number, op.Member, op.RunID)
}

// ended is op with its end filled in: the receipt its child left, the exit
// code when this command saw the child end, the outcome.
func (o *Ops) ended(op Operation, exit *int, d SettleDecision) (Operation, error) {
	begin, end, err := o.env.Receipt(op.LockFile)
	if err != nil {
		return op, fmt.Errorf("read the receipt of %s: %w", DescribeOp(op), err)
	}
	op.ReceiptBegin, op.ReceiptEnd, op.ExitCode, op.Outcome = begin, end, exit, OutcomeEnded
	if d.Action == SettleLaunchFailed {
		op.Outcome, op.Leftover = OutcomeLaunchFailed, d.Leftover
	}
	return op, nil
}

// EndOp records the end of an operation with the receipt its child left.
// exit is the child's exit code when this command saw it end.
func (o *Ops) EndOp(op Operation, exit *int, d SettleDecision) error {
	op, err := o.ended(op, exit, d)
	if err != nil {
		return err
	}
	return o.env.EndOperation(op, nil)
}

// EndRunOp records the end of a launch or a resume together with the
// result of the member's run, in one transaction: the directories of the
// run's dependencies are hashed here and only here, so an end recorded
// without its result would let a later command take the run without that
// check. When the result cannot be read (the run is owned by another
// process, the member's state is gone) nothing is recorded and the
// operation stays without an end: the next group command settles it.
func (o *Ops) EndRunOp(m Member, op Operation, exit *int, d SettleDecision) error {
	op, err := o.ended(op, exit, d)
	if err != nil {
		return err
	}
	res, err := o.ResultOf(m, true, true, &op)
	if err != nil {
		return err
	}
	if err := o.env.EndOperation(op, res); err != nil {
		return err
	}
	hook.At("group:op:ended:" + op.Kind + ":" + m.ID)
	return nil
}

// OpSpec is a child command to start for a member.
type OpSpec struct {
	Member         Member
	Kind           string
	Check          bool
	RunID          string
	Args           []string
	Deps           []DepRecord // of the member's launch: the variables it gets
	WorkflowSHA256 string      // of a launch
	Replaces       string      // of a launch
	// Prepare, of a launch, runs after the operation is recorded and before
	// its child starts: it makes the launch's snapshots. A failure starts no
	// child and is returned as a *PrepareError.
	Prepare func() error
	// Intent, of a landing: the open intent whose member starts landing.
	Intent int64
}

// PrepareError is a launch whose snapshots could not be made: no child was
// started.
type PrepareError struct{ Err error }

func (e *PrepareError) Error() string { return e.Err.Error() }

// RunOp records an operation, then starts its child under the operation's
// lock and waits for it. It returns the operation as recorded and the
// child's exit code; started is false when the child could not be started.
func (o *Ops) RunOp(spec OpSpec) (op Operation, exit int, started bool, err error) {
	m := spec.Member
	g := o.env.Group()
	op = Operation{Member: m.ID, Kind: spec.Kind, Check: spec.Check, RunID: spec.RunID, WorkflowSHA256: spec.WorkflowSHA256, Deps: spec.Deps, Replaces: spec.Replaces}
	op.Number = g.NextNumber(m.ID, spec.Kind)
	op.LockFile = OpLockPath(o.stateDir, g.ID, m.ID, spec.Kind, op.Number, spec.Check)
	if op.ID, err = o.env.StartOperation(op, spec.Intent); err != nil {
		return op, 0, false, err
	}
	hookKind := spec.Kind
	if spec.Check {
		hookKind = "check"
	}
	hook.At("group:op:recorded:" + hookKind + ":" + m.ID)
	if spec.Prepare != nil {
		if err := spec.Prepare(); err != nil {
			return op, 0, false, &PrepareError{err}
		}
		hook.At("group:op:prepared:" + hookKind + ":" + m.ID)
	}
	exit, started, err = o.env.RunChild(op, spec)
	return op, exit, started, err
}

// ResumeRun runs gogol resume for the member's run, with the group's
// variables, after checking what it was started against. verbose passes
// -v on.
func (o *Ops) ResumeRun(m Member, resumeArgs []string, verbose bool) error {
	g := o.env.Group()
	runID := g.Run(m.ID)
	launch := g.LatestLaunch(m.ID)
	if _, err := o.env.CheckDeps(launch.Deps); err != nil {
		return Refusef("member %s is not resumed: %v", m.ID, err)
	}
	args := append([]string{"resume", runID}, resumeArgs...)
	if verbose {
		args = append(args, "-v")
	}
	o.env.Say("\n== %s: gogol resume %s in %s\n", m.ID, runID, m.Dir)
	op, exit, started, err := o.RunOp(OpSpec{Member: m, Kind: KindResume, RunID: runID, Args: args, Deps: launch.Deps})
	if err != nil {
		return err
	}
	var code *int
	if started {
		code = &exit
	}
	return o.EndRunOp(m, op, code, SettleDecision{Action: SettleReconcile})
}

// Launch starts a new run of a member: it reserves the run id, records the
// launch with what it is started against, and only then starts gogol run
// with that id. replaces is the run id it replaces, if any; verbose passes
// -v on.
func (o *Ops) Launch(m Member, replaces string, verbose bool) error {
	deps, err := o.DepRecords(m)
	if err != nil {
		return err
	}
	runID := o.env.NewRunID()
	for slices.ContainsFunc(o.env.Group().Operations, func(op Operation) bool { return op.RunID == runID }) {
		runID = o.env.NewRunID()
	}
	// Every dependency's run directory is checked against its recorded
	// tree, and its links against the snapshot's rule, before anything is
	// recorded; the snapshots are made from these scans once the launch is.
	snapDir := o.env.SnapshotDir(m, runID)
	// A test build can launch as a version before snapshots did.
	without := hook.On("group:launch:without-snapshots")
	for i, d := range deps {
		tree, err := o.env.ScanDep(d)
		switch {
		case err != nil:
			return Refusef("member %s is not started: the tree of %s (run %s) cannot be checked: its directory %s cannot be hashed (%v); recorded tree %s",
				m.ID, d.Member, d.RunID, d.Dir, err, d.Tree)
		case tree != d.Tree:
			return Refusef("member %s is not started: %s changed since its run %s: its directory %s has tree %s, recorded %s",
				m.ID, d.Member, d.RunID, d.Dir, tree, d.Tree)
		}
		if without {
			continue
		}
		if unfit := o.env.SnapshotUnfit(d); unfit != nil {
			return Refusef("member %s is not started: %s (run %s) cannot be given to it as a snapshot: %v. A link in a dependency must lead to a file or directory of its own tree, without passing through another link, and no name or link target may hold a line break",
				m.ID, d.Member, d.RunID, unfit)
		}
		deps[i].Snapshot = filepath.Join(snapDir, d.Member)
	}
	args := []string{"run", "--worktree", "--run-id", runID}
	if verbose {
		args = append(args, "-v")
	}
	args = append(args, m.Workflow)
	o.env.Say("\n== %s: gogol run (run %s) in %s\n", m.ID, runID, m.Dir)
	op, exit, started, err := o.RunOp(OpSpec{Member: m, Kind: KindLaunch, RunID: runID, Args: args, Deps: deps,
		WorkflowSHA256: o.env.WorkflowSHA256(m), Replaces: replaces, Prepare: func() error { return o.snapshots(m, deps) }})
	var perr *PrepareError
	if errors.As(err, &perr) {
		o.env.Warn("gogol: member %s: %v; its run was not started\n", m.ID, perr.Err)
		d := SettleDecision{Action: SettleLaunchFailed, Leftover: o.env.Leftover(m, runID)}
		if d.Leftover != "" {
			d.Leftover += " (not usable: " + perr.Err.Error() + ")"
		} else {
			d.Leftover = "nothing (" + perr.Err.Error() + ")"
		}
		return o.EndOp(op, nil, d)
	}
	if err != nil {
		return err
	}
	st, err := o.env.ReadRun(m, runID)
	if err != nil {
		return err
	}
	var code *int
	if started {
		code = &exit
	}
	if !st.Exists {
		// The launch failed: the verdict says so.
		return o.EndOp(op, code, SettleOperation(SettleInput{Kind: KindLaunch, ExitCode: code, Leftover: o.env.Leftover(m, runID)}))
	}
	return o.EndRunOp(m, op, code, SettleDecision{Action: SettleAdopt})
}

// snapshots makes the snapshots of a launch's dependencies, every one
// first and then verifies them all, so that the last check of each is as
// close to the start as it can be.
func (o *Ops) snapshots(m Member, deps []DepRecord) error {
	for _, d := range deps {
		if d.Snapshot == "" {
			continue
		}
		if err := o.env.WriteSnapshot(d); err != nil {
			return fmt.Errorf("the snapshot of %s at %s could not be made: %w", d.Member, d.Snapshot, err)
		}
		hook.At("group:snapshot:written:" + m.ID)
	}
	hook.At("group:snapshots:written:" + m.ID)
	for _, d := range deps {
		if d.Snapshot == "" {
			continue
		}
		if err := o.env.VerifySnapshot(d); err != nil {
			return fmt.Errorf("the snapshot of %s at %s does not verify: %w", d.Member, d.Snapshot, err)
		}
	}
	return nil
}
