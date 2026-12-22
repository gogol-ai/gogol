//go:build unix

package group_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
	jrnl "github.com/gogol-ai/gogol/internal/journal"
)

// opsEnv is a group whose members' states, locks and commands are scripted:
// nothing is read from disk and no process starts. calls lists what the
// operations recorded or started, in order.
type opsEnv struct {
	g     *group.Group
	calls []string
	said  []string
	warns []string

	runs      map[string]*group.MemberRun // by run id
	readErr   error
	held      map[string]bool // by lock file
	receipts  map[string][2]string
	leftover  map[string]string // by run id
	depsErr   error
	depsMoved []string
	child     struct {
		exit    int
		started bool
		makes   *group.MemberRun // the run the child makes, if any
	}
	nextID int64

	ids      []string          // run ids NewRunID returns, in order
	trees    map[string]string // a dependency's tree now, by member
	unfit    map[string]error  // why a dependency cannot be a snapshot
	writeErr error
}

func newOpsEnv(members ...group.Member) *opsEnv {
	return &opsEnv{g: &group.Group{ID: "g1", Members: members}, runs: map[string]*group.MemberRun{},
		held: map[string]bool{}, receipts: map[string][2]string{}, leftover: map[string]string{},
		trees: map[string]string{}, unfit: map[string]error{}}
}

func (f *opsEnv) call(format string, a ...any) { f.calls = append(f.calls, fmt.Sprintf(format, a...)) }

func (f *opsEnv) Group() *group.Group { return f.g }

func (f *opsEnv) ReadRun(m group.Member, runID string) (*group.MemberRun, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	if r, ok := f.runs[runID]; ok {
		return r, nil
	}
	return &group.MemberRun{StateDir: "/state/" + m.ID}, nil
}

func (f *opsEnv) CheckDeps(deps []group.DepRecord) ([]string, error) {
	f.call("check deps %d", len(deps))
	return f.depsMoved, f.depsErr
}

func (f *opsEnv) Leftover(m group.Member, runID string) string { return f.leftover[runID] }

func (f *opsEnv) LockHeld(lockFile string) (bool, error) { return f.held[lockFile], nil }

func (f *opsEnv) Receipt(lockFile string) (string, string, error) {
	r := f.receipts[lockFile]
	return r[0], r[1], nil
}

func (f *opsEnv) NewRunID() string {
	id := f.ids[0]
	f.ids = f.ids[1:]
	return id
}

func (f *opsEnv) WorkflowSHA256(m group.Member) string { return "sum-" + m.ID }

func (f *opsEnv) SnapshotDir(m group.Member, runID string) string {
	return "/snap/" + m.ID + "/" + runID
}

func (f *opsEnv) ScanDep(d group.DepRecord) (string, error) {
	f.call("scan %s", d.Member)
	return f.trees[d.Member], nil
}

func (f *opsEnv) SnapshotUnfit(d group.DepRecord) error {
	f.call("fit %s", d.Member)
	return f.unfit[d.Member]
}

func (f *opsEnv) WriteSnapshot(d group.DepRecord) error {
	f.call("write %s", d.Snapshot)
	return f.writeErr
}

func (f *opsEnv) VerifySnapshot(d group.DepRecord) error {
	f.call("verify %s", d.Snapshot)
	return nil
}

func (f *opsEnv) AddResult(r group.Result) error {
	f.call("result %s %s reconciled=%v", r.Member, r.Status, r.Reconciled)
	f.g.Results = append(f.g.Results, r)
	return nil
}

func (f *opsEnv) StartOperation(op group.Operation, intent int64) (int64, error) {
	f.nextID++
	op.ID = f.nextID
	f.call("start %s %s #%d intent=%d", op.Kind, op.Member, op.Number, intent)
	f.g.Operations = append(f.g.Operations, op)
	return op.ID, nil
}

func (f *opsEnv) EndOperation(op group.Operation, res *group.Result) error {
	f.call("end %s %s %s with result=%v", op.Kind, op.Member, op.Outcome, res != nil)
	for i := range f.g.Operations {
		if f.g.Operations[i].ID == op.ID {
			f.g.Operations[i] = op
		}
	}
	if res != nil {
		f.g.Results = append(f.g.Results, *res)
	}
	return nil
}

func (f *opsEnv) RunChild(op group.Operation, spec group.OpSpec) (int, bool, error) {
	f.call("child %s %s", op.Member, strings.Join(spec.Args, " "))
	if f.child.makes != nil {
		f.runs[op.RunID] = f.child.makes
	}
	return f.child.exit, f.child.started, nil
}

func (f *opsEnv) Say(format string, a ...any)  { f.said = append(f.said, fmt.Sprintf(format, a...)) }
func (f *opsEnv) Warn(format string, a ...any) { f.warns = append(f.warns, fmt.Sprintf(format, a...)) }

var _ group.OpsEnv = (*opsEnv)(nil)

// chain is a verified journal of run runID with one event per type, and
// its events as the group sees them.
func chain(runID string, types ...string) (jrnl.Report, []group.JournalEvent) {
	var es []jrnl.Entry
	var evs []group.JournalEvent
	prev := jrnl.Genesis(runID)
	for i, typ := range types {
		e := jrnl.Entry{Seq: int64(i + 1), RunID: runID, Type: typ, Payload: []byte("{}"), At: "2026-12-20T00:00:00Z"}
		p := jrnl.Hex(prev)
		e.PrevHash = &p
		h := jrnl.Hash(e, prev)
		hx := jrnl.Hex(h)
		e.Hash = &hx
		es = append(es, e)
		evs = append(evs, group.JournalEvent{Hash: hx, Task: strings.HasPrefix(typ, "task."), Type: typ})
		prev = h
	}
	return jrnl.Verify(es), evs
}

// succeeded is a run that succeeded, as its member's state shows it.
func succeeded(runID string) *group.MemberRun {
	rep, evs := chain(runID, "run.created", "task.started", "task.succeeded", "run.succeeded")
	return &group.MemberRun{State: group.State{RunID: runID, Status: group.StatusSucceeded, JournalHead: evs[len(evs)-1].Hash, Tree: "t-" + runID},
		Exists: true, StateDir: "/state", Journal: rep, Events: evs}
}

// launched records an ended launch of member with run runID.
func (f *opsEnv) launched(member, runID string, deps ...group.DepRecord) {
	f.nextID++
	f.g.Operations = append(f.g.Operations, group.Operation{ID: f.nextID, Member: member, Kind: group.KindLaunch, Number: 1, RunID: runID,
		LockFile: "/locks/" + runID, Outcome: group.OutcomeEnded, Deps: deps})
}

func TestOpsSettleRefusesAliveOperation(t *testing.T) {
	f := newOpsEnv(group.Member{ID: "a", Dir: "/a"})
	f.g.Operations = []group.Operation{{ID: 1, Member: "a", Kind: group.KindLaunch, Number: 1, RunID: "r1", LockFile: "/locks/r1"}}
	f.held["/locks/r1"] = true

	err := group.NewOps(f, "/state").Settle()
	var ref *group.Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "is still alive") {
		t.Fatalf("Settle = %v, want a refusal for an alive operation", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("recorded %v, want nothing", f.calls)
	}
}

func TestOpsSettleLaunchWithoutRun(t *testing.T) {
	f := newOpsEnv(group.Member{ID: "a", Dir: "/a"})
	f.g.Operations = []group.Operation{{ID: 1, Member: "a", Kind: group.KindLaunch, Number: 1, RunID: "r1", LockFile: "/locks/r1"}}
	f.leftover["r1"] = "branch gogol/r1"

	if err := group.NewOps(f, "/state").Settle(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"end launch a launch_failed with result=false"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
	if op := f.g.Operations[0]; op.Leftover != "branch gogol/r1" {
		t.Errorf("leftover = %q", op.Leftover)
	}
	if len(f.said) != 1 || !strings.Contains(f.said[0], "made no run and is recorded as failed") {
		t.Errorf("said %q", f.said)
	}
}

func TestOpsSettleAdoptsRun(t *testing.T) {
	f := newOpsEnv(group.Member{ID: "a", Dir: "/a"})
	f.g.Operations = []group.Operation{{ID: 1, Member: "a", Kind: group.KindLaunch, Number: 1, RunID: "r1", LockFile: "/locks/r1"}}
	f.runs["r1"] = succeeded("r1")

	if err := group.NewOps(f, "/state").Settle(); err != nil {
		t.Fatal(err)
	}
	// The dependencies hashed again, then the end and the result in one
	// record, the result not reconciled: it was read at the end of the
	// operation.
	if want := []string{"check deps 0", "end launch a ended with result=true"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
	if r := f.g.LatestResult("a"); r == nil || r.Reconciled || r.Status != group.StatusSucceeded {
		t.Errorf("result = %+v", r)
	}
	if len(f.said) != 1 || !strings.Contains(f.said[0], "is adopted") {
		t.Errorf("said %q", f.said)
	}
}

func TestOpsReconcile(t *testing.T) {
	m := group.Member{ID: "a", Dir: "/a"}
	f := newOpsEnv(m)
	f.launched("a", "r1")
	f.runs["r1"] = succeeded("r1")
	ops := group.NewOps(f, "/state")

	if err := ops.Reconcile(m, false); err != nil {
		t.Fatal(err)
	}
	if err := ops.Reconcile(m, false); err != nil {
		t.Fatal(err)
	}
	// The second finds nothing new.
	if want := []string{"result a succeeded reconciled=true"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
}

func TestOpsReconcileJournalMismatch(t *testing.T) {
	m := group.Member{ID: "a", Dir: "/a"}
	f := newOpsEnv(m)
	f.launched("a", "r1")
	f.runs["r1"] = succeeded("r1")
	f.g.Results = []group.Result{{Member: "a", RunID: "r1", Status: group.StatusSucceeded, JournalHead: "not-in-the-journal"}}

	if err := group.NewOps(f, "/state").Reconcile(m, false); err != nil {
		t.Fatal(err)
	}
	if r := f.g.LatestResult("a"); r == nil || !r.Marks.JournalMismatch {
		t.Fatalf("result = %+v, want it marked journal_mismatch", r)
	}
	if len(f.warns) != 1 || !strings.Contains(f.warns[0], "no longer holds the head") {
		t.Errorf("warnings %q", f.warns)
	}
}

func TestOpsReconcileRefusesOwnedRun(t *testing.T) {
	m := group.Member{ID: "a", Dir: "/a"}
	f := newOpsEnv(m)
	f.launched("a", "r1")
	f.runs["r1"] = succeeded("r1")
	f.runs["r1"].Owned = true

	err := group.NewOps(f, "/state").Reconcile(m, false)
	var ref *group.Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "another gogol process") {
		t.Fatalf("Reconcile = %v, want a refusal", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("recorded %v", f.calls)
	}
}

func TestOpsDepRecordsRefusesUnfinishedDependency(t *testing.T) {
	f := newOpsEnv(group.Member{ID: "a", Dir: "/a"}, group.Member{ID: "b", Dir: "/b", DependsOn: []string{"a"}})

	_, err := group.NewOps(f, "/state").DepRecords(*f.g.Member("b"))
	var ref *group.Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "depends on a, which is not done (not started)") {
		t.Fatalf("DepRecords = %v", err)
	}
}

func TestOpsDepRecords(t *testing.T) {
	f := newOpsEnv(group.Member{ID: "a", Dir: "/a"}, group.Member{ID: "b", Dir: "/b", DependsOn: []string{"a"}})
	f.launched("a", "r1")
	f.runs["r1"] = succeeded("r1")
	f.runs["r1"].Dir = "/wt/r1"

	deps, err := group.NewOps(f, "/state").DepRecords(*f.g.Member("b"))
	if err != nil {
		t.Fatal(err)
	}
	want := []group.DepRecord{{Member: "a", RunID: "r1", JournalHead: f.runs["r1"].JournalHead, Tree: "t-r1", Dir: "/wt/r1"}}
	if !slices.Equal(deps, want) {
		t.Errorf("deps = %+v, want %+v", deps, want)
	}
}

func TestOpsRunOpPrepareFails(t *testing.T) {
	m := group.Member{ID: "a", Dir: "/a"}
	f := newOpsEnv(m)
	f.launched("a", "r0")
	why := errors.New("disk full")

	op, _, started, err := group.NewOps(f, "/state").RunOp(group.OpSpec{Member: m, Kind: group.KindLaunch, RunID: "r1",
		Prepare: func() error { return why }})
	var perr *group.PrepareError
	if !errors.As(err, &perr) || perr.Err != why || started {
		t.Fatalf("RunOp = %v, started %v; want the prepare error and no child", err, started)
	}
	// Recorded first, numbered after the earlier launch, its lock in the
	// command's state directory; no child.
	if want := []string{"start launch a #2 intent=0"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
	if want := group.OpLockPath("/state", "g1", "a", group.KindLaunch, 2, false); op.LockFile != want || op.ID == 0 {
		t.Errorf("op = %+v, want lock %s and an id", op, want)
	}
}

func TestOpsResumeRunRefusesChangedDependency(t *testing.T) {
	m := group.Member{ID: "b", Dir: "/b", DependsOn: []string{"a"}}
	f := newOpsEnv(group.Member{ID: "a", Dir: "/a"}, m)
	f.launched("b", "r2", group.DepRecord{Member: "a", RunID: "r1"})
	f.depsErr = errors.New("a changed since its run r1")

	err := group.NewOps(f, "/state").ResumeRun(m, nil, false)
	var ref *group.Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "member b is not resumed: a changed") {
		t.Fatalf("ResumeRun = %v", err)
	}
	if want := []string{"check deps 1"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls = %v, want %v: nothing started", f.calls, want)
	}
}

func TestOpsResumeRun(t *testing.T) {
	m := group.Member{ID: "a", Dir: "/a"}
	f := newOpsEnv(m)
	f.launched("a", "r1")
	f.runs["r1"] = succeeded("r1")
	f.child.started = true

	if err := group.NewOps(f, "/state").ResumeRun(m, []string{"--retry", "t1"}, true); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"check deps 0",
		"start resume a #1 intent=0",
		"child a resume r1 --retry t1 -v",
		"check deps 0", // the run's end hashes the dependencies again
		"end resume a ended with result=true",
	}
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls =\n%s\nwant\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	if op := f.g.Unended("a"); op != nil {
		t.Errorf("unended %+v", op)
	}
}

func TestOpsMarkChangedSnapshots(t *testing.T) {
	f := newOpsEnv(group.Member{ID: "a", Dir: "/a"}, group.Member{ID: "b", Dir: "/b", DependsOn: []string{"a"}})
	f.launched("a", "r1")
	f.runs["r1"] = succeeded("r1")
	f.launched("b", "r2", group.DepRecord{Member: "a", RunID: "r1", Snapshot: "/snap/a"})
	f.runs["r2"] = succeeded("r2")
	// b's run continued only under the group's launch: its receipt covers
	// every task event.
	evs := f.runs["r2"].Events
	f.g.Operations[1].ReceiptBegin, f.g.Operations[1].ReceiptEnd = evs[0].Hash, evs[len(evs)-1].Hash
	ops := group.NewOps(f, "/state")
	if err := ops.ReconcileAll(); err != nil {
		t.Fatal(err)
	}
	f.depsErr, f.depsMoved = errors.New("the snapshot of a is not of the recorded tree"), []string{"a"}

	if err := ops.MarkChangedSnapshots(); err != nil {
		t.Fatal(err)
	}
	if r := f.g.LatestResult("b"); r == nil || !slices.Equal(r.Marks.ChangedDeps, []string{"a"}) {
		t.Fatalf("result of b = %+v, want it marked dependency_changed by a", r)
	}
	if group.Done(f.g, "b") {
		t.Error("b is still done")
	}
}

// launchable is a group whose member b depends on a, which is done with
// run r1 of tree t-r1.
func launchable() (*opsEnv, group.Member) {
	b := group.Member{ID: "b", Dir: "/b", Workflow: "/b/wf.yaml", DependsOn: []string{"a"}}
	f := newOpsEnv(group.Member{ID: "a", Dir: "/a"}, b)
	f.launched("a", "r1")
	f.runs["r1"] = succeeded("r1")
	f.trees["a"] = "t-r1"
	return f, b
}

func TestOpsLaunch(t *testing.T) {
	f, b := launchable()
	f.ids = []string{"r1", "r2"} // r1 is taken: a new id is drawn
	f.child.started = true
	f.child.makes = succeeded("r2")

	if err := group.NewOps(f, "/state").Launch(b, "", true); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"result a succeeded reconciled=true", // the dependency reconciled first
		"scan a",
		"fit a",
		"start launch b #1 intent=0",
		"write /snap/b/r2/a",
		"verify /snap/b/r2/a",
		"child b run --worktree --run-id r2 -v /b/wf.yaml",
		"check deps 1",
		"end launch b ended with result=true",
	}
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls =\n%s\nwant\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	op := f.g.LatestLaunch("b")
	if op.RunID != "r2" || op.WorkflowSHA256 != "sum-b" || len(op.Deps) != 1 || op.Deps[0].Snapshot != "/snap/b/r2/a" {
		t.Errorf("launch = %+v", op)
	}
	if r := f.g.LatestResult("b"); r == nil || r.RunID != "r2" {
		t.Errorf("result = %+v", r)
	}
}

func TestOpsLaunchRefusesChangedDependency(t *testing.T) {
	f, b := launchable()
	f.ids = []string{"r2"}
	f.trees["a"] = "t-other"

	err := group.NewOps(f, "/state").Launch(b, "", false)
	var ref *group.Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "member b is not started: a changed since its run r1") {
		t.Fatalf("Launch = %v", err)
	}
	if f.g.LatestLaunch("b") != nil {
		t.Error("a launch was recorded")
	}
}

func TestOpsLaunchRefusesUnfitSnapshot(t *testing.T) {
	f, b := launchable()
	f.ids = []string{"r2"}
	f.unfit["a"] = errors.New("link x leads out of the tree")

	err := group.NewOps(f, "/state").Launch(b, "", false)
	var ref *group.Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "cannot be given to it as a snapshot: link x leads out of the tree") {
		t.Fatalf("Launch = %v", err)
	}
	if f.g.LatestLaunch("b") != nil {
		t.Error("a launch was recorded")
	}
}

func TestOpsLaunchSnapshotFails(t *testing.T) {
	f, b := launchable()
	f.ids = []string{"r2"}
	f.writeErr = errors.New("disk full")

	if err := group.NewOps(f, "/state").Launch(b, "", false); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "child") }) {
		t.Errorf("a child was started: %v", f.calls)
	}
	op := f.g.LatestLaunch("b")
	if op.Outcome != group.OutcomeLaunchFailed || !strings.HasPrefix(op.Leftover, "nothing (the snapshot of a at /snap/b/r2/a could not be made: disk full") {
		t.Errorf("launch = %+v", op)
	}
	if len(f.warns) != 1 || !strings.Contains(f.warns[0], "its run was not started") {
		t.Errorf("warnings %q", f.warns)
	}
}

func TestOpsLaunchMadeNoRun(t *testing.T) {
	f, b := launchable()
	f.ids = []string{"r2"}
	f.child.started, f.child.exit = true, 2
	f.leftover["r2"] = "branch gogol/r2"

	if err := group.NewOps(f, "/state").Launch(b, "r0", false); err != nil {
		t.Fatal(err)
	}
	op := f.g.LatestLaunch("b")
	if op.Outcome != group.OutcomeLaunchFailed || op.ExitCode == nil || *op.ExitCode != 2 || op.Leftover != "branch gogol/r2" || op.Replaces != "r0" {
		t.Errorf("launch = %+v", op)
	}
	if f.g.Run("b") != "" {
		t.Errorf("b has run %q after a failed launch", f.g.Run("b"))
	}
}
