package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gogol-ai/gogol/internal/runmodel"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The rollback of an interrupted attempt: an agent attempt of
// a rollback-eligible task that was interrupted before it was judged is
// undone by resume to its own start, by recorded steps each safe to repeat
// after a crash:
//
//  1. intent, written with the interruption when the branch is where the
//     checkpoint left it (branch_moved otherwise, nothing else written);
//  2. evidence, as for a loop rollback, changes.json last;
//  3. git's locks, the heads read again, and validation of the tree
//     against the evidence and of the copies against their manifest;
//  4. the index reset to the checkpoint's head;
//  5. exactly the paths that differ from the copy restored from it;
//  6. a check of the tree hash and the index;
//  7. one outcome transaction, after which the locks are released.
//
// A rollback that cannot go on stays pending: the task waits for the
// operator, who puts the branch back or fails the task.

// restoringName marks, in a rollback's evidence directory, that its index
// or file steps were reached: an abandonment says the tree may be
// partially restored. It holds the checkpoint's head and the token that
// names the restore's temporary files (snapshot.RestoreTemp), so that a
// later resume removes those a kill left before it reads the tree.
const restoringName = "restoring"

// readRestoring reads the token of the restore marker in dir; "" when
// there is none.
func readRestoring(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, restoringName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 || lines[1] == "" {
		return "", fmt.Errorf("the restore marker %s is malformed", filepath.Join(dir, restoringName))
	}
	return lines[1], nil
}

// interruptedDirRel is where the evidence of the rollback of interrupted
// attempt n is kept, apart from the loop rollback of the same attempt.
func interruptedDirRel(runID, taskID string, n int) string {
	return rollbackDirRel(runID, taskID, n) + ".interrupted"
}

// rollbackPending reports whether a's interrupted rollback is pending: a
// is a finished, stored-eligible attempt whose program was released and
// that has no judgement, and its rollback has no outcome: it has an intent
// without one, or was stopped with branch_moved or checkpoint_missing
// before an intent.
func rollbackPending(a runmodel.AttemptRecord) bool {
	if !interruptedEligible(a) {
		return false
	}
	if r := a.InterruptedRollback; r != nil {
		return r.Outcome == ""
	}
	return a.ErrorClass == executor.ClassBranchMoved || a.ErrorClass == executor.ClassCheckpointMissing
}

// interruptedEligible reports whether a is a stored-eligible agent attempt
// that was released and ended without a judgement: interrupted, whatever
// its rollback's outcome.
func interruptedEligible(a runmodel.AttemptRecord) bool {
	return a.Eligible() && a.Judgement == "" && a.Outcome != "" && !a.NotStarted && a.PGID != 0
}

// undecidedRollback reports whether a, the open attempt of a task left
// Running, is one whose rollback a plain resume decides: stored eligible,
// unjudged and released.
func undecidedRollback(a runmodel.AttemptRecord) bool {
	return a.Outcome == "" && a.Eligible() && a.Judgement == "" && a.PGID != 0
}

// rbTree is where an attempt worked: its working directory and the
// worktree whose branch its checkpoint names.
type rbTree struct {
	workDir string
	wt      *runmodel.Worktree
}

// attemptTree is the tree of task t's attempts: its lane's while the lane
// is active, else the run's.
func attemptTree(run runmodel.RunRecord, lc *laneCoord, t workflow.Task) rbTree {
	tr := rbTree{workDir: run.WorkDir, wt: run.Worktree}
	if lc != nil && lc.on && t.Lane() {
		if l, ok := lc.lanes[t.ID]; ok && l.State == runmodel.LaneActive {
			tr.workDir, tr.wt = lc.laneWorkDir(l), &runmodel.Worktree{Root: l.Path, Branch: l.Branch}
		}
	}
	return tr
}

// PendingRollback is an interrupted attempt's rollback a resume left
// pending, and why.
type PendingRollback struct {
	Task    string
	Attempt int
	Reason  string
	// HoldsRun: the attempt ran in the run's tree, so no other task starts
	// until the rollback ends (a lane's rollback holds only its lane).
	HoldsRun bool
}

// interruption completes fin, the interruption of task t's eligible,
// unjudged, released attempt a, with what its rollback's first step
// decides: the intent when the branch is at the checkpoint,
// else class branch_moved, or checkpoint_missing when the checkpoint or
// the copy's manifest cannot be read. An unreadable branch is an error:
// nothing is written.
func (rl *rollbacker) interruption(ctx context.Context, runID string, t workflow.Task, a runmodel.AttemptRecord, tree rbTree, fin *runmodel.AttemptFinish) error {
	dir := filepath.Join(rl.stateDir, guardDirRel(runID, t.ID, a.N))
	cp, cerr := readCheckpoint(dir)
	base, berr := rl.repo.LoadSnapshotDir(dir)
	if err := errors.Join(cerr, berr); err != nil || tree.wt == nil {
		if err == nil {
			err = errors.New("the attempt has no worktree")
		}
		fin.ErrorClass = executor.ClassCheckpointMissing
		fin.Error += "; its checkpoint cannot be read (" + err.Error() + "), so it cannot be rolled back: resume with --fail " + t.ID
		return nil
	}
	st, err := rl.repo.ReadBranch(ctx, tree.wt.Root, cp.Branch)
	if err != nil {
		return fmt.Errorf("task %q: read branch %s to roll its interrupted attempt back: %w", t.ID, cp.Branch, err)
	}
	if st.Head != cp.Head || st.HEAD != cp.Branch {
		fin.ErrorClass = executor.ClassBranchMoved
		fin.Error += "; " + movedReason(t.ID, cp, st)
		return nil
	}
	rec := rl.intentRecord(runID, t.ID, a.N, cp, base, st.Head)
	fin.InterruptedRollback = &rec
	return nil
}

// intentRecord is the rollback record an intent stores.
func (rl *rollbacker) intentRecord(runID, taskID string, n int, cp *runmodel.Checkpoint, base *snapshot.Snapshot, observed string) runmodel.RollbackRecord {
	dirRel := interruptedDirRel(runID, taskID, n)
	return runmodel.RollbackRecord{Cause: runmodel.RollbackCauseInterrupted, RolledBackAttempt: n, BaseAttempt: n, BaseTreeSHA256: base.Hash(),
		Checkpoint: cp, ObservedHead: observed,
		Patch: filepath.Join(dirRel, rollbackPatchName), Changes: filepath.Join(dirRel, rollbackChangesName)}
}

// movedReason says why a rollback cannot go on: the branch or HEAD is not
// where the checkpoint left it.
func movedReason(task string, cp *runmodel.Checkpoint, st gitmodel.BranchState) string {
	what := fmt.Sprintf("branch %s is at %s, not at the checkpoint's %s", cp.Branch, headText(st.Head), cp.Head)
	if st.Head == cp.Head {
		what = fmt.Sprintf("HEAD names %s, not the checkpoint's branch %s", st.HEAD, cp.Branch)
	}
	return what + ", so the interrupted attempt was not rolled back: put the branch back at " + cp.Head + " and resume, or resume with --fail " + task
}

func headText(h string) string {
	if h == "" {
		return "no commit"
	}
	return h
}

// continueRollback goes on with the pending rollback of task t's attempt
// a, in tree: it writes the intent if there is none and
// the branch is back, then steps 2 to 7. It returns why the rollback stays
// pending, "" when it ended with an outcome; an error stops the resume.
// move applies a transition of the task.
func (rl *rollbacker) continueRollback(ctx context.Context, runID string, t workflow.Task, rec *runmodel.TaskRecord, a runmodel.AttemptRecord, tree rbTree, move func(*runmodel.TaskRecord, runmodel.Transition) error) (string, error) {
	n := a.N
	r := a.InterruptedRollback
	if r == nil && a.ErrorClass == executor.ClassCheckpointMissing {
		return "its checkpoint is missing, so it cannot be rolled back: resume with --fail " + t.ID, nil
	}
	guardDir := filepath.Join(rl.stateDir, guardDirRel(runID, t.ID, n))
	cp, cerr := readCheckpoint(guardDir)
	base, berr := rl.repo.LoadSnapshotDir(guardDir)
	startErr := errors.Join(cerr, berr)
	if tree.wt == nil {
		return "the attempt's worktree is not known: resume with --fail " + t.ID, nil
	}
	if r == nil {
		var why string
		var err error
		if r, why, err = rl.lateIntent(ctx, runID, t.ID, n, tree.wt.Root, cp, base, startErr); r == nil {
			return why, err
		}
	}
	rb := *r
	dir := filepath.Join(rl.stateDir, interruptedDirRel(runID, t.ID, n))
	// differing are the paths found to differ from the copy, once scanned.
	var differing []string
	fail := func(f *rollbackFailure) (string, error) {
		f = afterEarlierRestore(dir, differing, f)
		return "", rl.failRollback(ctx, runID, t, rec, n, rb, f.step, f.msg, f.notRestored, move)
	}
	if f := checkIntentStart(rb, cp, base, startErr); f != nil {
		return fail(f)
	}

	// 2. Evidence, unless a complete record of it exists.
	ch, recorded, f := rl.interruptedEvidence(ctx, runID, tree.workDir, t, n, base, guardDir, dir, &rb)
	if f != nil {
		return fail(f)
	}

	// 3. Git's locks, held until the outcome is committed, the heads read
	// again, and validation of the tree and of the copies.
	release, why, err := rl.lockForRestore(ctx, runID, t.ID, n, tree.wt.Root, cp)
	if release == nil {
		return why, err
	}
	finish := func(f *rollbackFailure) (string, error) {
		_, err := fail(f)
		release()
		return "", err
	}
	token, f := rl.restoreToken(runID, t.ID, tree.workDir, dir, ch)
	if f != nil {
		return finish(f)
	}
	plan, f := rl.planRestore(ctx, t.ID, tree.workDir, base, guardDir, recorded, &rb)
	differing = plan.differing
	if f != nil {
		return finish(f)
	}

	// 4. The index, after marking that the restore began.
	if f := rl.markAndResetIndex(ctx, runID, t.ID, tree.wt.Root, dir, cp.Head, token, plan.set); f != nil {
		return finish(f)
	}
	// 5. Exactly the restore set.
	if f := rl.restorePaths(t.ID, tree.workDir, base, guardDir, token, ch, plan, &rb); f != nil {
		return finish(f)
	}
	// 6. The check.
	if f := rl.checkRestore(ctx, t.ID, tree.workDir, tree.wt.Root, cp.Head, base, &rb); f != nil {
		return finish(f)
	}
	// 7. The outcome, then the locks.
	return "", rl.rolledBack(ctx, runID, t, rec, n, cp.Head, rb, move, release)
}

// rollbackFailure is why a step of an interrupted attempt's rollback
// failed: the rollback ends with rollback_failed at step, notRestored the
// paths it left (failRollback).
type rollbackFailure struct {
	step, msg   string
	notRestored []string
}

// validationFailure is a failure before anything was changed.
func validationFailure(msg string) *rollbackFailure {
	return &rollbackFailure{step: runmodel.RollbackStepValidation, msg: msg}
}

// afterEarlierRestore is f as it is recorded when dir holds the marker of
// a restore an earlier try began: nothing is untouched then, so a
// validation failure says the tree may be partially restored and that
// differing, the paths found to differ from the copy, are not restored.
func afterEarlierRestore(dir string, differing []string, f *rollbackFailure) *rollbackFailure {
	if _, err := os.Stat(filepath.Join(dir, restoringName)); err != nil || f.step != runmodel.RollbackStepValidation {
		return f
	}
	return &rollbackFailure{step: runmodel.RollbackStepRestore, notRestored: differing,
		msg: "the restore an earlier resume began cannot go on, so the tree may be partially restored: " + f.msg}
}

// lateIntent writes the intent of a rollback stopped before one, now that
// the branch was put back at the checkpoint, without a transition. It
// returns the record, or nil and why the rollback stays pending or the
// error that stops the resume. startErr is why the checkpoint or the copy
// cannot be read.
func (rl *rollbacker) lateIntent(ctx context.Context, runID, taskID string, n int, root string, cp *runmodel.Checkpoint, base *snapshot.Snapshot, startErr error) (*runmodel.RollbackRecord, string, error) {
	if startErr != nil {
		return nil, "its checkpoint cannot be read (" + startErr.Error() + "): resume with --fail " + taskID, nil
	}
	st, err := rl.repo.ReadBranch(ctx, root, cp.Branch)
	if err != nil {
		return nil, "", fmt.Errorf("task %q: read branch %s: %w", taskID, cp.Branch, err)
	}
	if st.Head != cp.Head || st.HEAD != cp.Branch {
		return nil, movedReason(taskID, cp, st), nil
	}
	nr := rl.intentRecord(runID, taskID, n, cp, base, st.Head)
	seq, err := rl.store.RecordRollbackIntent(ctx, runID, taskID, n, nr, rl.clock.Now())
	if err != nil {
		return nil, "", fmt.Errorf("task %q: record the rollback intent: %w", taskID, err)
	}
	nr.IntentSeq = seq
	attemptHook("rollback:intent:" + taskID)
	return &nr, "", nil
}

// checkIntentStart fails when the attempt's checkpoint or copy cannot be
// read (startErr) or is not the one rb's intent recorded.
func checkIntentStart(rb runmodel.RollbackRecord, cp *runmodel.Checkpoint, base *snapshot.Snapshot, startErr error) *rollbackFailure {
	if startErr != nil {
		return validationFailure("the attempt's checkpoint or copy can no longer be read: " + startErr.Error())
	}
	if rb.Checkpoint == nil || rb.Checkpoint.Head != cp.Head || rb.Checkpoint.Branch != cp.Branch || rb.BaseTreeSHA256 != base.Hash() {
		return validationFailure("the attempt's checkpoint or copy is not the one its rollback intent recorded")
	}
	return nil
}

// interruptedEvidence is step 2: the evidence of attempt n, read from a
// complete record of an earlier try or collected into dir, its counts
// added to rb. It returns the evidence and its paths by name.
func (rl *rollbacker) interruptedEvidence(ctx context.Context, runID, workDir string, t workflow.Task, n int, base *snapshot.Snapshot, guardDir, dir string, rb *runmodel.RollbackRecord) (*rollbackChanges, map[string]rollbackPath, *rollbackFailure) {
	ch, f := rl.loadOrCollectEvidence(ctx, runID, workDir, t, n, base, guardDir, dir, rb)
	if f != nil {
		return nil, nil, f
	}
	recorded := tallyEvidence(ch, dir, rb)
	rl.rollbackNotes(runID, t.ID, fmt.Sprintf("%d.interrupted", n), dir)
	attemptHook("rollback:evidence:" + t.ID)
	return ch, recorded, nil
}

// loadOrCollectEvidence reads the evidence an earlier try recorded in dir,
// which must name the attempt's copy, or collects it when there is none.
func (rl *rollbacker) loadOrCollectEvidence(ctx context.Context, runID, workDir string, t workflow.Task, n int, base *snapshot.Snapshot, guardDir, dir string, rb *runmodel.RollbackRecord) (*rollbackChanges, *rollbackFailure) {
	ch, err := readRollbackChanges(filepath.Join(dir, rollbackChangesName))
	switch {
	case err == nil && (ch.BaseAttempt != n || ch.BaseTreeSHA256 != rb.BaseTreeSHA256):
		return nil, validationFailure(fmt.Sprintf("the recorded evidence %s names another start than the attempt's copy", rb.Changes))
	case err == nil:
		return ch, nil
	case errors.Is(err, fs.ErrNotExist):
		ch, msg := rl.rollbackEvidence(ctx, runID, workDir, t, n, n, base, guardDir, dir, rb, func() { attemptHook("rollback:before:" + t.ID) })
		if msg != "" {
			return nil, validationFailure(msg)
		}
		return ch, nil
	default:
		return nil, validationFailure("the evidence of an earlier try is unreadable: " + err.Error())
	}
}

// tallyEvidence sets rb's counts from the evidence ch and the patch in dir,
// and returns the evidence's paths by name.
func tallyEvidence(ch *rollbackChanges, dir string, rb *runmodel.RollbackRecord) map[string]rollbackPath {
	rb.TreeBefore, rb.BetweenChanged, rb.Paths, rb.Restored, rb.Removed = ch.TreeBefore, ch.BetweenChanged, len(ch.Paths), 0, 0
	recorded := map[string]rollbackPath{}
	for _, p := range ch.Paths {
		recorded[p.Path] = p
		if p.Change == snapshot.Created {
			rb.Removed++
		} else {
			rb.Restored++
		}
	}
	if st, err := os.Stat(filepath.Join(dir, rollbackPatchName)); err == nil {
		rb.PatchBytes = st.Size()
	}
	return recorded
}

// lockForRestore takes git's locks on the worktree at root and reads the
// heads again under them. It returns what releases the locks, or nil, the
// locks released, and why the rollback stays pending or the error that
// stops the resume.
func (rl *rollbacker) lockForRestore(ctx context.Context, runID, taskID string, n int, root string, cp *runmodel.Checkpoint) (func(), string, error) {
	locks, err := rl.repo.LockGit(ctx, root, cp.Branch,
		gitmodel.LockOwner{Purpose: "rollback", Run: runID, Task: taskID, Attempt: n}, lockHook)
	if err != nil {
		return nil, "git's locks could not be taken: " + err.Error(), nil
	}
	release := func() {
		if err := locks.Release(); err != nil {
			rl.log.Error("release git's locks after a rollback failed", "run", runID, "task", taskID, "error", err)
		}
	}
	attemptHook("rollback:locked:" + taskID)
	st, err := rl.repo.ReadBranch(ctx, root, cp.Branch)
	if err != nil {
		release()
		return nil, "", fmt.Errorf("task %q: read branch %s: %w", taskID, cp.Branch, err)
	}
	if st.Head != cp.Head || st.HEAD != cp.Branch {
		release()
		return nil, movedReason(taskID, cp, st), nil
	}
	return release, "", nil
}

// restoreToken is the token that names the restore's temporary files: the
// one in dir's restore marker, whose temporary files of the evidence's
// paths a kill left are removed first (they are no change of the
// attempt's), else a new one.
func (rl *rollbacker) restoreToken(runID, taskID, workDir, dir string, ch *rollbackChanges) (string, *rollbackFailure) {
	token, err := readRestoring(dir)
	if err != nil {
		return "", validationFailure(err.Error())
	}
	if token == "" {
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return "", validationFailure("the restore's token could not be made: " + err.Error())
		}
		return hex.EncodeToString(b), nil
	}
	paths := make([]string, 0, len(ch.Paths))
	for _, p := range ch.Paths {
		paths = append(paths, p.Path)
	}
	removed, err := rl.repo.RemoveRestoreTemps(workDir, paths, token)
	if err != nil {
		return "", validationFailure("a temporary file an earlier restore left could not be removed: " + err.Error())
	}
	if len(removed) > 0 {
		rl.log.Info("removed temporary files of an interrupted restore", "run", runID, "task", taskID, "paths", removed)
	}
	return token, nil
}

// restorePlan is what step 5 restores.
type restorePlan struct {
	// differing are the paths that differ from the copy.
	differing []string
	// set are those to restore: all of differing once validated.
	set []string
	// accept are the states a path of set may be found in: what the
	// evidence recorded after the attempt, and the copy's.
	accept map[string][]snapshot.State
}

// planRestore reads the tree and finds the restore set: every path that
// differs from the copy base. Each must be in the evidence (recorded),
// holding what the evidence recorded for it, and its copy in guardDir must
// match its manifest; otherwise the failure's errors are set in rb. The
// plan's differing is set once the tree was read, even on failure.
func (rl *rollbacker) planRestore(ctx context.Context, taskID, workDir string, base *snapshot.Snapshot, guardDir string, recorded map[string]rollbackPath, rb *runmodel.RollbackRecord) (restorePlan, *rollbackFailure) {
	cur, err := rl.repo.ScanAgainst(ctx, workDir, rl.stateDir, base)
	if err != nil {
		return restorePlan{}, validationFailure("the tree could not be read: " + err.Error())
	}
	plan := restorePlan{accept: map[string][]snapshot.State{}}
	var outside []runmodel.RollbackError
	var setPaths []rollbackPath
	changes := snapshot.Changes(base, cur)
	for _, c := range changes {
		plan.differing = append(plan.differing, c.Path)
	}
	for _, c := range changes {
		old, had := base.Files[c.Path]
		now, has := cur.Files[c.Path]
		p, ok := recorded[c.Path]
		if !ok {
			outside = append(outside, runmodel.RollbackError{Path: c.Path, Error: "changed outside the rollback's evidence"})
			continue
		}
		after := snapshot.State{Exists: p.After != nil}
		if p.After != nil {
			after.Entry = *p.After
		}
		if !after.Same(snapshot.State{Entry: now, Exists: has}) {
			outside = append(outside, runmodel.RollbackError{Path: c.Path, Error: "changed since the rollback's evidence was collected"})
			continue
		}
		plan.set = append(plan.set, c.Path)
		setPaths = append(setPaths, p)
		plan.accept[c.Path] = []snapshot.State{after, {Entry: old, Exists: had}}
	}
	if len(outside) > 0 {
		rb.Errors = outside
		return plan, validationFailure(describeRollbackErrors("the tree no longer matches the rollback's evidence, so nothing was restored", outside))
	}
	if bad := verifyBaseCopies(rl.repo, base, guardDir, setPaths); len(bad) > 0 {
		rb.Errors = bad
		return plan, validationFailure(describeRollbackErrors("copies of the attempt's start do not match their record, so nothing was restored", bad))
	}
	attemptHook("rollback:validated:" + taskID)
	return plan, nil
}

// markAndResetIndex is step 4: dir's restore marker, holding head and
// token, then the index at root reset to head.
func (rl *rollbacker) markAndResetIndex(ctx context.Context, runID, taskID, root, dir, head, token string, set []string) *rollbackFailure {
	if err := writeFileAtomic(filepath.Join(dir, restoringName), []byte(head+"\n"+token+"\n")); err != nil {
		return validationFailure("the restore could not be marked: " + err.Error())
	}
	if err := rl.repo.ResetIndex(ctx, root, head, runID); err != nil {
		return &rollbackFailure{step: runmodel.RollbackStepRestore, msg: "the index could not be reset: " + err.Error(), notRestored: set}
	}
	attemptHook("rollback:index:" + taskID)
	return nil
}

// restorePaths is step 5: exactly plan's set restored from the copies in
// guardDir, then the directories the attempt created that emptied. Their
// errors are added to rb; a restore that stops fails.
func (rl *rollbacker) restorePaths(taskID, workDir string, base *snapshot.Snapshot, guardDir, token string, ch *rollbackChanges, plan restorePlan, rb *runmodel.RollbackRecord) *rollbackFailure {
	set := plan.set
	half := (len(set) + 1) / 2
	if len(set) == 0 {
		attemptHook("rollback:restoring:" + taskID)
	}
	restored, _, rerr := rl.repo.RevertPaths(workDir, base, set, func(p string) string { return snapshot.CopyPath(guardDir, p) },
		func(p string) []snapshot.State { return plan.accept[p] },
		func(done int) {
			if done == half {
				attemptHook("rollback:restoring:" + taskID)
			}
		}, token, func(string) { attemptHook("rollback:staged:" + taskID) })
	attemptHook("rollback:restored:" + taskID)
	// Every path the evidence says the attempt created, not only those
	// removed now: an earlier try killed before this step removed some, and
	// their emptied directories are found only this way. Only empty
	// directories the copy does not have are removed.
	var created []string
	for _, p := range ch.Paths {
		if _, had := base.Files[p.Path]; !had {
			created = append(created, p.Path)
		}
	}
	dirs, derrs := rl.repo.RemoveEmptiedDirs(workDir, base, created)
	rb.DirsRemoved = len(dirs)
	notRestored := set[len(restored):]
	if rerr != nil {
		rb.Errors = append(rb.Errors, runmodel.RollbackError{Path: notRestored[0], Error: rerr.Error()})
		return &rollbackFailure{step: runmodel.RollbackStepRestore, msg: "the restore stopped: " + rerr.Error(), notRestored: notRestored}
	}
	for _, err := range derrs {
		rb.Errors = append(rb.Errors, runmodel.RollbackError{Error: "remove directory: " + err.Error()})
	}
	return nil
}

// checkRestore is step 6: the tree's hash, set in rb, against the copy's,
// the index at root against head, and no errors met.
func (rl *rollbacker) checkRestore(ctx context.Context, taskID, workDir, root, head string, base *snapshot.Snapshot, rb *runmodel.RollbackRecord) *rollbackFailure {
	after, err := rl.repo.Scan(ctx, workDir, rl.stateDir)
	if err != nil {
		return &rollbackFailure{step: runmodel.RollbackStepRestore, msg: "the tree after the restore could not be hashed: " + err.Error()}
	}
	rb.TreeAfter = after.Hash()
	index, err := rl.repo.IndexMatches(ctx, root, head)
	if err != nil {
		return &rollbackFailure{step: runmodel.RollbackStepRestore, msg: "the index could not be compared with the checkpoint: " + err.Error()}
	}
	if rb.TreeAfter != rb.BaseTreeSHA256 || !index || len(rb.Errors) > 0 {
		var paths []string
		for _, c := range snapshot.Changes(base, after) {
			paths = append(paths, c.Path)
		}
		msg := fmt.Sprintf("the tree after restoring (sha256 %s) differs from the attempt's start (sha256 %s)", rb.TreeAfter, rb.BaseTreeSHA256)
		switch {
		case rb.TreeAfter == rb.BaseTreeSHA256 && index:
			msg = "the restore met errors"
		case rb.TreeAfter == rb.BaseTreeSHA256:
			msg = "the index does not hold the checkpoint's tree"
		}
		if len(paths) > 0 {
			msg += ": " + listPaths(paths)
		}
		if len(rb.Errors) > 0 {
			msg = describeRollbackErrors(msg, rb.Errors)
		}
		return &rollbackFailure{step: runmodel.RollbackStepRestore, msg: msg, notRestored: paths}
	}
	attemptHook("rollback:checked:" + taskID)
	return nil
}

// rolledBack is step 7: the outcome rolled_back in one transition, to
// Pending when the task may retry, else Failed, then git's locks released.
func (rl *rollbacker) rolledBack(ctx context.Context, runID string, t workflow.Task, rec *runmodel.TaskRecord, n int, checkpointHead string, rb runmodel.RollbackRecord, move func(*runmodel.TaskRecord, runmodel.Transition) error, release func()) error {
	atts, err := rl.store.Attempts(ctx, runID, t.ID)
	if err != nil {
		release()
		return fmt.Errorf("task %q: load attempts: %w", t.ID, err)
	}
	to, event := runmodel.Failed, "task.failed"
	if progressFrom(t, atts, rec.MaxAttempts).canRetry(t) {
		to, event = runmodel.Pending, "task.pending"
	}
	rb.Outcome = runmodel.RollbackDone
	detail := map[string]any{
		"rolled_back_attempt": n, "base_attempt": n, "base_tree_sha256": rb.BaseTreeSHA256,
		"tree_before": rb.TreeBefore, "tree_after": rb.TreeAfter, "paths": rb.Paths, "restored": rb.Restored,
		"removed": rb.Removed, "dirs_removed": rb.DirsRemoved, "between_changed": rb.BetweenChanged,
		"patch": rb.Patch, "changes": rb.Changes, "patch_bytes": rb.PatchBytes,
		"checkpoint_head": checkpointHead, "observed_head": rb.ObservedHead,
	}
	tr := runmodel.Transition{To: to, Event: event, Detail: map[string]any{"reason": "rolled_back"},
		Attempts: runmodel.AttemptChanges{RollbackOutcome: &runmodel.RollbackOutcome{N: n, Event: runmodel.EventRolledBack, Record: rb, Detail: detail}}}
	if err := move(rec, tr); err != nil {
		release()
		return err
	}
	attemptHook("rollback:done:" + t.ID)
	release()
	rl.log.Info("interrupted attempt rolled back", "run", runID, "task", t.ID, "attempt", n,
		"restored", rb.Restored, "removed", rb.Removed, "to", to)
	return nil
}

// failRollback records a failed rollback: task.rollback_failed
// with the transition Interrupted -> Failed and the attempt's class
// rollback_failed. step says whether anything may have changed.
func (rl *rollbacker) failRollback(ctx context.Context, runID string, t workflow.Task, rec *runmodel.TaskRecord, n int, rb runmodel.RollbackRecord, step, msg string, notRestored []string, move func(*runmodel.TaskRecord, runmodel.Transition) error) error {
	rb.Outcome, rb.FailedStep, rb.NotRestored, rb.Error = runmodel.RollbackFailedOutcome, step, notRestored, msg
	restored := rb.Paths - len(notRestored)
	if step == runmodel.RollbackStepValidation {
		restored = 0
	}
	errs := []map[string]any{}
	for _, er := range rb.Errors {
		errs = append(errs, map[string]any{"path": er.Path, "error": er.Error})
	}
	nr := notRestored
	if nr == nil {
		nr = []string{}
	}
	sort.Strings(nr)
	detail := map[string]any{"step": step, "restored": restored, "not_restored": nr, "errors": errs, "error": msg}
	tr := runmodel.Transition{To: runmodel.Failed, Event: "task.failed", Detail: map[string]any{"reason": "rollback_failed"},
		Attempts: runmodel.AttemptChanges{
			Class:           &runmodel.AttemptClass{N: n, Class: executor.ClassRollbackFailed},
			RollbackOutcome: &runmodel.RollbackOutcome{N: n, Event: runmodel.EventRollbackFailed, Record: rb, Detail: detail},
		}}
	if err := move(rec, tr); err != nil {
		return err
	}
	attemptHook("rollback:done:" + t.ID)
	rl.log.Error("rollback of an interrupted attempt failed", "run", runID, "task", t.ID, "attempt", n, "step", step, "error", msg)
	return nil
}

// abandonment is the outcome of an operator's --fail of a task whose
// rollback is pending: task.rollback_abandoned, leaving tree,
// index, branch and evidence as found.
func (rl *rollbacker) abandonment(ctx context.Context, runID string, t workflow.Task, a runmodel.AttemptRecord, tree rbTree) *runmodel.RollbackOutcome {
	rb := runmodel.RollbackRecord{Cause: runmodel.RollbackCauseInterrupted, RolledBackAttempt: a.N, BaseAttempt: a.N}
	if a.InterruptedRollback != nil {
		rb = *a.InterruptedRollback
	}
	checkpointHead := ""
	if cp, err := readCheckpoint(filepath.Join(rl.stateDir, guardDirRel(runID, t.ID, a.N))); err == nil && a.ErrorClass != executor.ClassCheckpointMissing {
		checkpointHead = cp.Head
		if rb.Checkpoint == nil {
			// Without an intent the record has none yet: it stores the
			// checkpoint its event names.
			rb.Checkpoint = cp
		}
		if tree.wt != nil {
			if st, err := rl.repo.ReadBranch(ctx, tree.wt.Root, cp.Branch); err == nil {
				rb.CurrentHead = st.Head
			}
		}
	}
	if _, err := os.Stat(filepath.Join(rl.stateDir, interruptedDirRel(runID, t.ID, a.N), restoringName)); err == nil {
		rb.RestoreBegun = true
	}
	rb.Outcome = runmodel.RollbackAbandonedOutcome
	return &runmodel.RollbackOutcome{N: a.N, Event: runmodel.EventRollbackAbandoned, Record: rb, Detail: map[string]any{
		"checkpoint_head": checkpointHead, "current_head": rb.CurrentHead, "restore_begun": rb.RestoreBegun,
	}}
}

// removeStaleLocks removes the lock files of git this run's gogol left in
// the run's worktree and its lanes': every resume does so
// first, whatever its decisions. Lock files that are not gogol's are left.
func (rl *rollbacker) removeStaleLocks(ctx context.Context, run runmodel.RunRecord, lc *laneCoord) {
	var trees []runmodel.Worktree
	if run.Worktree != nil {
		trees = append(trees, *run.Worktree)
	}
	if lc != nil {
		for _, l := range lc.lanes {
			trees = append(trees, runmodel.Worktree{Root: l.Path, Branch: l.Branch})
		}
	}
	for _, wt := range trees {
		if _, err := os.Stat(wt.Root); err != nil {
			continue
		}
		removed, _, err := rl.repo.StaleLocks(ctx, wt.Root, wt.Branch, run.ID)
		if err != nil {
			rl.log.Warn("look for git lock files left by gogol failed", "run", run.ID, "worktree", wt.Root, "error", err)
			continue
		}
		for _, p := range removed {
			rl.log.Warn("removed a git lock file gogol left", "run", run.ID, "path", p)
		}
	}
}

// checkRollbackDecisions refuses, before anything changes,
// --retry and --fail of a task left Running whose open attempt's rollback
// a plain resume decides, and --retry of a task whose rollback is pending,
// naming the ways on.
func (rl *rollbacker) checkRollbackDecisions(ctx context.Context, run runmodel.RunRecord, lc *laneCoord, wf *workflow.Workflow, d Decisions, undecided, pending map[string]runmodel.AttemptRecord) error {
	for _, c := range []struct {
		verb string
		ids  []string
	}{{"retry", d.Retry}, {"fail", d.Fail}} {
		for _, id := range c.ids {
			if a, ok := undecided[id]; ok {
				return fmt.Errorf("--%s %s: its attempt %d was interrupted before it was judged and is rollback-eligible, so its rollback is not decided yet: run `gogol resume %s` without a decision about %s first; it rolls the attempt back, or leaves the rollback pending, and you decide then",
					c.verb, id, a.N, run.ID, id)
			}
			a, ok := pending[id]
			if !ok || c.verb != "retry" {
				continue
			}
			t, _ := wf.Task(id)
			return fmt.Errorf("--retry %s: the rollback of its interrupted attempt %d is pending (%s); a retry would start an agent on the tree the interrupted attempt left",
				id, a.N, rl.pendingText(ctx, run, lc, t, a))
		}
	}
	return nil
}

// pendingText says why the rollback of a's task t is pending and what the
// operator can do: put the branch back, or --fail.
func (rl *rollbacker) pendingText(ctx context.Context, run runmodel.RunRecord, lc *laneCoord, t workflow.Task, a runmodel.AttemptRecord) string {
	return pendingReason(ctx, rl.repo, rl.stateDir, attemptTree(run, lc, t).wt, t, a)
}

// PendingRollbackRepository is what PendingRollbackStatus reads of the
// attempt's worktree: its branch and the git locks held on it.
type PendingRollbackRepository interface {
	ReadBranch(ctx context.Context, root, branch string) (gitmodel.BranchState, error)
	HeldLocks(ctx context.Context, root, branch string) ([]string, error)
}

// pendingReason is pendingText for the attempt's worktree wt.
func pendingReason(ctx context.Context, repo PendingRollbackRepository, stateDir string, wt *runmodel.Worktree, t workflow.Task, a runmodel.AttemptRecord) string {
	cp, err := readCheckpoint(filepath.Join(stateDir, guardDirRel(a.RunID, t.ID, a.N)))
	if a.ErrorClass == executor.ClassCheckpointMissing || err != nil {
		return "its checkpoint is missing; resume with --fail " + t.ID
	}
	if wt != nil {
		if st, err := repo.ReadBranch(ctx, wt.Root, cp.Branch); err == nil {
			if st.Head != cp.Head || st.HEAD != cp.Branch {
				return movedReason(t.ID, cp, st)
			}
			if held, err := repo.HeldLocks(ctx, wt.Root, cp.Branch); err == nil && len(held) > 0 {
				return fmt.Sprintf("git's lock file %s is held; remove it once no git command runs in the worktree and resume, or resume with --fail %s", held[0], t.ID)
			}
			return "the branch is at its checkpoint; resume without decisions to roll it back, or with --fail " + t.ID
		}
	}
	return fmt.Sprintf("put branch %s back at %s and resume, or resume with --fail %s", cp.Branch, cp.Head, t.ID)
}

// PendingRollbackStatus is status's line for task t whose latest attempt's
// rollback is pending, "" when none is: why, and what the
// operator can do. lanes are the run's lanes, for a lane task's worktree;
// repo reads the worktree's branch.
func PendingRollbackStatus(ctx context.Context, repo PendingRollbackRepository, stateDir string, run runmodel.RunRecord, lanes []runmodel.LaneRecord, t workflow.Task, atts []runmodel.AttemptRecord) string {
	if len(atts) == 0 || !rollbackPending(atts[len(atts)-1]) {
		return ""
	}
	a := atts[len(atts)-1]
	wt := run.Worktree
	if t.Lane() {
		for _, l := range lanes {
			if l.TaskID == t.ID && l.State == runmodel.LaneActive {
				wt = &runmodel.Worktree{Root: l.Path, Branch: l.Branch}
			}
		}
	}
	return fmt.Sprintf("Rollback: %s attempt %d is not rolled back yet: %s", t.ID, a.N, pendingReason(ctx, repo, stateDir, wt, t, a))
}
