package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The coordination of lanes within one orchestration. Only the
// coordinator goroutine reads and changes a laneCoord, except that the
// integration worker owns the task it integrates, the run's worktree and
// the run's expected tree until its result is received: while it runs the
// coordinator makes no lane and starts no attempt in the run's tree.

// laneDeps is what the lanes use of the engine, and nothing else of it;
// e.laneDeps() builds it.
type laneDeps struct {
	store    laneStore
	repo     laneRepo
	stateDir string
	log      *slog.Logger
	clock    Clock
	// checks runs a candidate's checks, setups its setup, and requests
	// builds the request of those checks.
	checks   Executor
	setups   *setupRunner
	requests laneRequests
}

// laneStore is what the lanes read and record: the run's lanes and events
// when they are loaded, a task's attempts, and each step of a lane with its
// transition and events.
type laneStore interface {
	Lanes(ctx context.Context, runID string) ([]runmodel.LaneRecord, error)
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error)
}

// laneRepo is what the lanes read and change of the repository: the run's
// branch and tree, the lanes' worktrees and merge candidates, leftover
// commits, and the move of the run's branch to a merged lane.
type laneRepo interface {
	LaneRepo
	CommitLeftover(ctx context.Context, root, branch string, msg gitmodel.LeftoverMessage, at time.Time) (sha string, made bool, err error)
	CommitTreeCandidate(ctx context.Context, top, tree string, parents []string, msg gitmodel.CommitMessage, at time.Time) (string, error)
	Head(ctx context.Context, root, branch string) (string, error)
	HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error)
	IsAncestor(ctx context.Context, root, sha, ref string) (bool, error)
	LoadSnapshot(path string) (*snapshot.Snapshot, error)
	MoveRun(ctx context.Context, root, branch, expected, candidate, action string) error
	ObserveRun(ctx context.Context, root, branch string) (gitmodel.RunState, error)
	Parents(ctx context.Context, dir, sha string) ([]string, error)
	SaveSnapshot(snap *snapshot.Snapshot, path string) error
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	TreeOf(ctx context.Context, dir, sha string) (string, error)
}

// laneRequests builds the request of a candidate's check as an attempt's
// is built, with the inputs its task receives.
type laneRequests interface {
	attemptRequest(runID, workDir string, task workflow.Task, n, iteration int, outRel, errRel string) executor.Request
	resolveInputs(ctx context.Context, runID string, wf *workflow.Workflow, t workflow.Task) ([]executor.Input, []runmodel.InputLink, error)
}

func (e *Engine) laneDeps() laneDeps {
	return laneDeps{store: e.store, repo: e.repo, stateDir: e.stateDir, log: e.log, clock: e.clock,
		checks: e.checks, setups: e.setups(), requests: e.requester()}
}

// laneCoord is what the coordinator knows of the run's lanes.
type laneCoord struct {
	laneDeps
	runID string
	wf    *workflow.Workflow
	// on: the workflow has a lane task and the run has a worktree.
	on bool
	wt *runmodel.Worktree
	// prefix is the run's working directory inside its worktree,
	// slash-separated, "" at the top; a lane's working directory is the
	// same subdirectory of the lane.
	prefix string
	// lanes holds the current generation of each lane task.
	lanes map[string]runmodel.LaneRecord
	// queue lists the ready lanes' tasks in the order of their lane.ready.
	queue    []string
	expected *runmodel.ExpectedTree
	halt     *runmodel.Halt
	// gate is how an integration tells the coordinator, before it records
	// an intent, to start nothing more; intentHeld is set from then until
	// the integration's result arrives.
	gate       chan chan struct{}
	intentHeld bool
	// adopted is an expected tree found from a leftover commit that was
	// made but not recorded: in use, and recorded when the
	// orchestration starts.
	adopted *runmodel.ExpectedTree
	// dirty: an attempt in the run's tree ran since the expected tree was
	// recorded, or none was: the next lane step records it anew.
	dirty bool
	// laneRunning and treeRunning count running attempts in lanes and in
	// the run's tree; integrating is the task being integrated.
	laneRunning, treeRunning int
	integrating              string
}

// Reasons and details of lane failures.
const (
	reasonRunTreeChanged = "run tree changed"
	reasonConflict       = "merge_conflict"
	// reasonCandidateSetup is why a lane is unverified without a failed
	// check: its candidate could not be prepared.
	reasonCandidateSetup = "the candidate's setup failed"
)

// loadLanes reads the run's lanes, its expected tree, its halt and the
// order of its ready lanes from the store.
func (d laneDeps) load(ctx context.Context, run runmodel.RunRecord, wf *workflow.Workflow, workDir string) (*laneCoord, error) {
	lc := &laneCoord{laneDeps: d, runID: run.ID, wf: wf, lanes: map[string]runmodel.LaneRecord{}, expected: run.ExpectedTree, halt: run.Halt, dirty: true}
	for _, t := range wf.Tasks {
		if t.Lane() {
			lc.on = true
		}
	}
	if !lc.on || run.Worktree == nil {
		lc.on = false
		return lc, nil
	}
	lc.wt = run.Worktree
	if rel, err := filepath.Rel(lc.wt.Root, workDir); err == nil && rel != "." {
		lc.prefix = filepath.ToSlash(rel)
	}
	recs, err := d.store.Lanes(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("load lanes: %w", err)
	}
	for _, l := range recs {
		if cur, ok := lc.lanes[l.TaskID]; !ok || l.Generation > cur.Generation {
			lc.lanes[l.TaskID] = l
		}
	}
	evs, err := d.store.Events(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("load events: %w", err)
	}
	for _, ev := range evs {
		switch {
		case ev.Type == runmodel.EventTreeExpected:
			lc.dirty = false
		case ev.Type == "task.running" && ev.TaskID != "":
			if t, ok := wf.Task(ev.TaskID); ok && !t.Lane() {
				lc.dirty = true
			}
		case ev.Type == runmodel.EventLaneReady:
			var d struct {
				Generation int `json:"generation"`
			}
			_ = json.Unmarshal([]byte(ev.Payload), &d)
			if l, ok := lc.lanes[ev.TaskID]; ok && l.Generation == d.Generation && l.State == runmodel.LaneReady && !slices.Contains(lc.queue, ev.TaskID) {
				lc.queue = append(lc.queue, ev.TaskID)
			}
		}
	}
	if lc.expected == nil {
		lc.dirty = true
	}
	if err := lc.findLeftover(ctx); err != nil {
		return nil, err
	}
	return lc, nil
}

// findLeftover recognises a leftover commit gogol made and did not record
// before it stopped: the run's branch one commit past the
// expected tip, that commit a leftover of this run whose tree trailer is
// the expected tree's hash, the worktree with the branch checked out at
// that commit and clean (so its files are the commit's tree), and that
// tree hashing to the expected tree. The expected tree then has that
// commit as its tip; anything else is left for the tree check, which
// halts.
func (lc *laneCoord) findLeftover(ctx context.Context) error {
	if lc.expected == nil || lc.dirty {
		return nil
	}
	tip, err := lc.repo.Head(ctx, lc.wt.Root, lc.wt.Branch)
	if err != nil || tip == lc.expected.Tip {
		return nil
	}
	parents, err := lc.repo.Parents(ctx, lc.wt.Root, tip)
	if err != nil || len(parents) != 1 || parents[0] != lc.expected.Tip {
		return nil
	}
	tr, err := lc.repo.HeadTrailers(ctx, lc.wt.Root, tip)
	if err != nil {
		return nil
	}
	if _, task := tr[gitmodel.TrailerTask]; task || tr[gitmodel.TrailerRun] != lc.runID ||
		tr[gitmodel.TrailerKind] != gitmodel.KindLeftover || tr[gitmodel.TrailerTree] != lc.expected.TreeSHA256 {
		return nil
	}
	// Clean and at the commit: what is hashed below is the commit's tree.
	if st, err := lc.repo.ObserveRun(ctx, lc.wt.Root, lc.wt.Branch); err != nil || !st.At(lc.wt.Branch, tip) {
		return nil
	}
	snap, err := lc.repo.Scan(ctx, lc.runWorkDir(), lc.stateDir)
	if err != nil {
		return fmt.Errorf("hash the run's tree: %w", err)
	}
	if snap.Hash() != lc.expected.TreeSHA256 {
		return nil
	}
	lc.expected = &runmodel.ExpectedTree{TreeSHA256: lc.expected.TreeSHA256, Tip: tip}
	lc.adopted = lc.expected
	lc.log.Info("unrecorded leftover commit adopted", "run", lc.runID, "commit", tip)
	return nil
}

// latestCommit is, of cur (the run commit recorded last in the run's tree)
// and the merges of the merged lanes, the one the others are ancestors
// of: the latest commit gogol put on the run's branch.
func (lc *laneCoord) latestCommit(ctx context.Context, cur string) string {
	if !lc.on {
		return cur
	}
	for _, l := range lc.lanes {
		if l.State != runmodel.LaneMerged || l.Candidate == "" {
			continue
		}
		if cur == "" {
			cur = l.Candidate
			continue
		}
		if in, err := lc.repo.IsAncestor(ctx, lc.wt.Root, cur, l.Candidate); err == nil && in {
			cur = l.Candidate
		}
	}
	return cur
}

// recordAdopted records the expected tree findLeftover found.
func (lc *laneCoord) recordAdopted(ctx context.Context) error {
	if lc.adopted == nil {
		return nil
	}
	if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: lc.clock.Now(), Tree: lc.adopted}); err != nil {
		return fmt.Errorf("record the leftover commit %s: %w", short(lc.adopted.Tip), err)
	}
	lc.adopted = nil
	return nil
}

// intentOpen is the task whose lane holds an open intent, "" when none.
func (lc *laneCoord) intentOpen() string {
	for id, l := range lc.lanes {
		if l.IntentOpen() {
			return id
		}
	}
	return ""
}

// halted reports whether the run has a stored halt.
func (lc *laneCoord) halted() bool { return lc.halt != nil }

// lanePath and laneWorkDir are where generation n of task's lane lives
// and where its attempts work.
func (lc *laneCoord) lanePath(task string, n int) string {
	return gitmodel.LanePath(filepath.Dir(lc.wt.Root), lc.runID, task, n)
}

func (lc *laneCoord) laneWorkDir(l runmodel.LaneRecord) string {
	return filepath.Join(l.Path, filepath.FromSlash(lc.prefix))
}

func (lc *laneCoord) runWorkDir() string {
	return filepath.Join(lc.wt.Root, filepath.FromSlash(lc.prefix))
}

// expectedFile is where the snapshot of the expected tree is kept, from
// which a changed tree's paths are named.
func (lc *laneCoord) expectedFile() string {
	return filepath.Join(lc.stateDir, "runs", lc.runID, "lanes", "expected-tree.json")
}

// treeCheck compares the run's tree with the expected tree. When an
// attempt in the run's tree ran since it was recorded, the tree is
// recorded anew instead (record is then set). changed names the paths of
// a mismatch, nil when the tree is the expected one.
type treeCheck struct {
	snap    *snapshot.Snapshot
	tip     string
	record  bool
	changed []string
}

func (lc *laneCoord) checkTree(ctx context.Context) (treeCheck, error) {
	var c treeCheck
	snap, err := lc.repo.Scan(ctx, lc.runWorkDir(), lc.stateDir)
	if err != nil {
		return c, fmt.Errorf("hash the run's tree: %w", err)
	}
	c.snap = snap
	tip, err := lc.repo.Head(ctx, lc.wt.Root, lc.wt.Branch)
	if err != nil {
		return c, err
	}
	c.tip = tip
	if lc.dirty || lc.expected == nil {
		c.record = true
		return c, nil
	}
	if snap.Hash() == lc.expected.TreeSHA256 && tip == lc.expected.Tip {
		return c, nil
	}
	if old, err := lc.repo.LoadSnapshot(lc.expectedFile()); err == nil {
		for _, ch := range snapshot.Changes(old, snap) {
			c.changed = append(c.changed, ch.Path)
		}
	}
	if tip != lc.expected.Tip {
		c.changed = append(c.changed, fmt.Sprintf("(branch %s moved from %s to %s)", lc.wt.Branch, short(lc.expected.Tip), short(tip)))
	}
	if len(c.changed) == 0 {
		c.changed = []string{"(the tree's hash differs)"}
	}
	return c, nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// saveExpected keeps the snapshot of a new expected tree.
func (lc *laneCoord) saveExpected(snap *snapshot.Snapshot) {
	path := lc.expectedFile()
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = lc.repo.SaveSnapshot(snap, path)
	}
	if err != nil {
		lc.log.Error("save the expected tree failed", "run", lc.runID, "error", err)
	}
}

// commitLeftovers records the tree as the expected tree when c says so and
// commits what the run's tree holds beyond its branch head as a leftover
// commit for lane; the returned tree is the expected tree afterwards. Each
// change is recorded in the transaction that follows it.
func (lc *laneCoord) commitLeftovers(ctx context.Context, c treeCheck, lane string) (*runmodel.ExpectedTree, error) {
	exp := lc.expected
	if c.record {
		exp = &runmodel.ExpectedTree{TreeSHA256: c.snap.Hash(), Tip: c.tip}
		if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: lc.clock.Now(), Tree: exp}); err != nil {
			return nil, fmt.Errorf("record the expected tree: %w", err)
		}
		lc.saveExpected(c.snap)
	}
	sha, made, err := lc.repo.CommitLeftover(ctx, lc.wt.Root, lc.wt.Branch,
		gitmodel.LeftoverMessage{Run: lc.runID, Lane: lane, TreeSHA256: exp.TreeSHA256}, lc.clock.Now())
	if err != nil {
		return exp, fmt.Errorf("leftover commit: %w", err)
	}
	if made {
		exp = &runmodel.ExpectedTree{TreeSHA256: exp.TreeSHA256, Tip: sha}
		if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: lc.clock.Now(), Tree: exp}); err != nil {
			return nil, fmt.Errorf("record the leftover commit %s: %w", short(sha), err)
		}
		lc.log.Info("leftover commit", "run", lc.runID, "lane", lane, "commit", sha)
	}
	return exp, nil
}

// newGeneration reports whether the next attempt of task makes a new
// generation of its lane: at its first attempt, and after a
// lane that failed its integration.
func (lc *laneCoord) newGeneration(task string) bool {
	l, ok := lc.lanes[task]
	if !ok {
		return true
	}
	switch l.State {
	case runmodel.LaneConflict, runmodel.LaneUnverified:
		return true
	}
	return false
}

// laneStart is what a lane attempt needs from its lane: where it works,
// and the steps to record with its start.
type laneStart struct {
	lane    runmodel.LaneRecord
	workDir string
	// created is set for a lane made for this attempt: lane.created is
	// recorded with the attempt's start.
	created bool
}

// errHalted is returned by prepare when the run halted instead.
var errHalted = errors.New("the run halted")

// prepare makes the lane an attempt of task works in, or finds the one
// that exists. from is the task's state. A changed run tree
// fails the task, halts the run and returns errHalted; any other error is
// fatal to the orchestration.
func (lc *laneCoord) prepare(ctx context.Context, task workflow.Task, from runmodel.TaskState) (laneStart, error) {
	cur, ok := lc.lanes[task.ID]
	if ok && !lc.newGeneration(task.ID) && cur.State == runmodel.LaneActive {
		return laneStart{lane: cur, workDir: lc.laneWorkDir(cur)}, nil
	}
	var l runmodel.LaneRecord
	if ok && cur.State == runmodel.LaneReserved {
		l = cur // an interrupted reservation is completed (D11)
	} else {
		n := 1
		if ok {
			n = cur.Generation + 1
		}
		tip, err := lc.repo.Head(ctx, lc.wt.Root, lc.wt.Branch)
		if err != nil {
			return laneStart{}, err
		}
		l = runmodel.LaneRecord{RunID: lc.runID, TaskID: task.ID, Generation: n, State: runmodel.LaneReserved,
			Path: lc.lanePath(task.ID, n), Branch: gitmodel.LaneBranch(lc.runID, task.ID, n), ExpectedTip: tip}
		if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: lc.clock.Now(), Lane: &l,
			Events: []runmodel.StepEvent{{TaskID: task.ID, Type: runmodel.EventLaneReserved, Detail: map[string]any{
				"generation": n, "branch": l.Branch, "path": l.Path, "expected_tip": tip}}}}); err != nil {
			return laneStart{}, fmt.Errorf("record lane.reserved: %w", err)
		}
		lc.lanes[task.ID] = l
	}
	name := gitmodel.LaneName(task.ID, l.Generation)
	g, err := lc.repo.InspectLane(ctx, lc.wt.Root, l.Path, l.Branch)
	if err != nil {
		return laneStart{}, err
	}
	if g.BranchTip == "" {
		// Nothing exists in git yet: the run's tree must be the expected
		// tree before anything is committed or made.
		c, err := lc.checkTree(ctx)
		if err != nil {
			return laneStart{}, err
		}
		if c.changed != nil {
			l.State, l.Abandoned = runmodel.LaneConflict, reasonRunTreeChanged
			if err := lc.failHalt(ctx, task.ID, from, 0, l, runmodel.HaltRunTreeChanged, map[string]any{
				"generation": l.Generation, "reason": reasonRunTreeChanged, "paths": c.changed}); err != nil {
				return laneStart{}, err
			}
			return laneStart{}, errHalted
		}
		exp, err := lc.commitLeftovers(ctx, c, name)
		if err != nil {
			return laneStart{}, err
		}
		lc.expected, lc.dirty = exp, false
		l.Base = exp.Tip
		if exp.Tip != l.ExpectedTip {
			l.Leftover = exp.Tip
		}
		if err := lc.repo.CreateLane(ctx, lc.wt.Root, l.Path, l.Branch, l.Base); err != nil {
			return laneStart{}, fmt.Errorf("make lane %s: %w", name, err)
		}
	} else {
		// A reservation interrupted after its branch was made: the branch
		// must be at the expected tip, or at this lane's leftover commit on
		// it, and its worktree absent or on it.
		base, err := lc.reservedBase(ctx, l, g)
		if err != nil {
			return laneStart{}, err
		}
		l.Base = base
		if base != l.ExpectedTip {
			l.Leftover = base
		}
		if !g.Worktree {
			if err := lc.repo.AddLaneWorktree(ctx, lc.wt.Root, l.Path, l.Branch); err != nil {
				return laneStart{}, fmt.Errorf("complete lane %s: %w", name, err)
			}
		}
	}
	l.State = runmodel.LaneActive
	return laneStart{lane: l, workDir: lc.laneWorkDir(l), created: true}, nil
}

// reservedBase checks what an interrupted reservation left in git
// and returns the lane's base.
func (lc *laneCoord) reservedBase(ctx context.Context, l runmodel.LaneRecord, g gitmodel.LaneGit) (string, error) {
	name := gitmodel.LaneName(l.TaskID, l.Generation)
	refuse := func(why string) error {
		return fmt.Errorf("lane %s cannot be completed: %s (branch %s at %s, path %s, expected tip %s)",
			name, why, l.Branch, short(g.BranchTip), l.Path, short(l.ExpectedTip))
	}
	if g.Worktree && (g.WorktreeBranch != l.Branch || g.WorktreeHead != g.BranchTip) {
		return "", refuse("its worktree has another commit or branch checked out")
	}
	if g.Worktree {
		// No attempt has worked in it: it must hold exactly its branch's
		// commit, or what was changed there would become part of the tree
		// the first attempt starts from.
		st, err := lc.repo.ObserveRun(ctx, l.Path, l.Branch)
		if err != nil {
			return "", err
		}
		if !st.At(l.Branch, g.BranchTip) {
			why := "its worktree is not clean"
			if len(st.Changed) > 0 {
				why = "its worktree holds changes no attempt made: " + strings.Join(st.Changed, ", ")
			}
			return "", refuse(why + "; remove it with `git worktree remove --force " + shellQuote(l.Path) + "` and resume, and gogol makes it again")
		}
	}
	if g.BranchTip == l.ExpectedTip {
		return g.BranchTip, nil
	}
	tr, err := lc.repo.HeadTrailers(ctx, lc.wt.Root, g.BranchTip)
	if err != nil {
		return "", err
	}
	ps, err := lc.repo.Parents(ctx, lc.wt.Root, g.BranchTip)
	if err != nil {
		return "", err
	}
	if !gitmodel.IsLeftoverFor(tr, lc.runID, name) || len(ps) != 1 || ps[0] != l.ExpectedTip {
		return "", refuse("its branch is at a commit the reservation does not explain")
	}
	if lc.expected == nil || tr[gitmodel.TrailerTree] != lc.expected.TreeSHA256 {
		return "", refuse("its leftover commit is not of the expected tree")
	}
	return g.BranchTip, nil
}

// failHalt fails task (in state from; attempt n's class set when n > 0)
// with merge_conflict, stores its lane l as given, records lane.conflict
// with detail, and halts the run with reason unless it is halted already:
// one transaction.
func (lc *laneCoord) failHalt(ctx context.Context, task string, from runmodel.TaskState, n int, l runmodel.LaneRecord, reason string, detail map[string]any) error {
	now := lc.clock.Now()
	tr := &runmodel.Transition{RunID: lc.runID, TaskID: task, From: from, To: runmodel.Failed, Event: "task.failed", At: now,
		Detail: map[string]any{"error_class": string(executor.ClassMergeConflict), "reason": detail["reason"]}}
	if n > 0 {
		tr.Attempts.Class = &runmodel.AttemptClass{N: n, Class: executor.ClassMergeConflict}
	}
	step := runmodel.LaneStep{RunID: lc.runID, At: now, Transition: tr, Lane: &l,
		Events: []runmodel.StepEvent{{TaskID: task, Type: runmodel.EventLaneConflict, Detail: detail}},
		Halt:   &runmodel.Halt{Reason: reason, Task: task}}
	if _, err := lc.store.RecordLaneStep(ctx, step); err != nil {
		return fmt.Errorf("record the conflict of task %q: %w", task, err)
	}
	lc.lanes[task] = l
	if lc.halt == nil {
		lc.halt = &runmodel.Halt{Reason: reason, Task: task, At: now}
	}
	lc.log.Warn("lane failed and the run halted", "run", lc.runID, "task", task, "reason", detail["reason"])
	return nil
}

// failTreeTask fails a task of the run's tree that was about to start on
// a changed tree and halts the run.
func (lc *laneCoord) failTreeTask(ctx context.Context, task string, from runmodel.TaskState, changed []string) error {
	now := lc.clock.Now()
	tr := &runmodel.Transition{RunID: lc.runID, TaskID: task, From: from, To: runmodel.Failed, Event: "task.failed", At: now,
		Detail: map[string]any{"error_class": string(executor.ClassMergeConflict), "reason": reasonRunTreeChanged, "paths": changed}}
	if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: now, Transition: tr,
		Halt: &runmodel.Halt{Reason: runmodel.HaltRunTreeChanged, Task: task}}); err != nil {
		return fmt.Errorf("record the changed tree before task %q: %w", task, err)
	}
	if lc.halt == nil {
		lc.halt = &runmodel.Halt{Reason: runmodel.HaltRunTreeChanged, Task: task, At: now}
	}
	lc.log.Warn("the run's tree changed while lanes held it", "run", lc.runID, "task", task, "paths", changed)
	return nil
}

// readyDetail is the payload of lane.ready.
func readyDetail(l runmodel.LaneRecord) map[string]any {
	return map[string]any{"generation": l.Generation, "attempt": l.Attempt, "lane_tip": l.LaneTip}
}
