package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Loop rollback: before an attempt gogol starts on its own after
// a failed attempt of a task with rollback: task_start, the tree is put
// back to the task-start snapshot, after the failed tree has been kept as
// evidence, and the result is proven by the tree hash.

// Files of a rollback directory.
const (
	rollbackBeforeName  = "before.json"
	rollbackAfterDir    = "after"
	rollbackPatchName   = "patch.diff"
	rollbackChangesName = "changes.json"
)

// rollbackDirRel is where the evidence of the rollback of attempt n of a
// task is kept, relative to the state directory.
func rollbackDirRel(runID, taskID string, n int) string {
	return filepath.Join("runs", runID, "rollback", fmt.Sprintf("%s.%d", taskID, n))
}

// rollbackChanges is changes.json: the failed tree against the task start,
// path by path. It is written last, so one that exists means the evidence
// is complete and no restore has begun before it.
type rollbackChanges struct {
	BaseAttempt    int            `json:"base_attempt"`
	BaseTreeSHA256 string         `json:"base_tree_sha256"`
	TreeBefore     string         `json:"tree_before"`
	EndTreeSHA256  *string        `json:"end_tree_sha256"`
	BetweenChanged *int           `json:"between_changed"`
	Paths          []rollbackPath `json:"paths"`
}

// rollbackPath is one changed path: how it changed, and its entry at the
// task start and in the failed tree (nil where it did not exist).
type rollbackPath struct {
	Path   string          `json:"path"`
	Change string          `json:"change"`
	Before *snapshot.Entry `json:"before"`
	After  *snapshot.Entry `json:"after"`
}

// rollbackHook, when set by a test, is called at the stages of a rollback;
// true stops the rollback there, as a crash would.
var rollbackHook func(stage string) bool

// maxRollbackErrorPaths bounds the paths an error of a failed rollback names.
const maxRollbackErrorPaths = 10

// rollbacker rolls attempts back and continues, fails or abandons
// the rollback of an interrupted attempt. It holds only what it
// uses of the engine; e.rollbacks() builds it.
type rollbacker struct {
	store    rollbackStore
	repo     rollbackRepo
	stateDir string
	log      *slog.Logger
	clock    Clock
}

// rollbackStore is what rollbacks read and record: attempts and the
// journal, and the intent of an interrupted attempt's rollback.
type rollbackStore interface {
	AttemptReader
	Journal
	RecordRollbackIntent(ctx context.Context, runID, taskID string, n int, rec runmodel.RollbackRecord, at time.Time) (int64, error)
}

// rollbackRepo is what rollbacks read and change of the repository: the
// branch and index, git's locks, and the snapshots and copies of trees.
type rollbackRepo interface {
	PendingRollbackRepository
	snapshotDirLoader
	copyVerifier
	CopyFiles(workDir, dir string, snap *snapshot.Snapshot, paths []string) error
	IndexMatches(ctx context.Context, root, head string) (bool, error)
	LoadSnapshot(path string) (*snapshot.Snapshot, error)
	LockGit(ctx context.Context, root, branch string, owner gitmodel.LockOwner, hook func(point string)) (gitmodel.Locks, error)
	RemoveEmptiedDirs(workDir string, base *snapshot.Snapshot, removed []string) ([]string, []error)
	RemoveRestoreTemps(workDir string, paths []string, token string) ([]string, error)
	ResetIndex(ctx context.Context, root, head, run string) error
	Revert(ctx context.Context, workDir, stateDir string, snap *snapshot.Snapshot, source func(p string) string) ([]snapshot.Violation, error)
	RevertPaths(workDir string, snap *snapshot.Snapshot, paths []string, source func(p string) string, accept func(p string) []snapshot.State,
		after func(done int), token string, staged func(p string)) (restored []string, stopped string, err error)
	SaveSnapshot(snap *snapshot.Snapshot, path string) error
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	ScanAgainst(ctx context.Context, workDir, stateDir string, ref *snapshot.Snapshot) (*snapshot.Snapshot, error)
	StaleLocks(ctx context.Context, root, branch, run string) (removed, foreign []string, err error)
	WriteDiff(ctx context.Context, dir, beforeDir, afterDir string, before, after *snapshot.Snapshot, changes []snapshot.Change, w io.Writer) error
}

func (e *Engine) rollbacks() *rollbacker {
	return &rollbacker{store: e.store, repo: e.repo, stateDir: e.stateDir, log: e.log, clock: e.clock}
}

// rollbackFrom decides, when an attempt of task is about to start, whether
// it starts with a rollback, and of which attempt: the task
// rolls back, gogol itself starts the attempt (from RetryWaiting, without
// an operator's grant) and the task's last attempt, last, ended failed or
// timed out, or was failed by its evidence, after it ran its work (a
// complete snapshot). 0 means no
// rollback.
func (rl *rollbacker) rollbackFrom(ctx context.Context, runID string, task workflow.Task, from runmodel.TaskState, granted bool, last int) (int, error) {
	if !task.RollsBack() || from != runmodel.RetryWaiting || granted || last < 1 {
		return 0, nil
	}
	atts, err := rl.store.Attempts(ctx, runID, task.ID)
	if err != nil {
		return 0, err
	}
	for _, a := range atts {
		if a.N != last {
			continue
		}
		// A task is RetryWaiting only after an attempt gogol judged a
		// failure: a failed or timed-out process, or one that exited
		// cleanly and was failed by its evidence (class unmet or
		// schema_unmet, stored with the process outcome succeeded).
		switch a.Outcome {
		case executor.OutcomeFailed, executor.OutcomeTimeout:
		case executor.OutcomeSucceeded:
			if !a.ErrorClass.EndsIteration() {
				return 0, nil
			}
		default:
			return 0, nil
		}
		if _, err := rl.repo.LoadSnapshotDir(filepath.Join(rl.stateDir, guardDirRel(runID, task.ID, last))); err != nil {
			return 0, nil // it never ran its work: nothing to roll back
		}
		return last, nil
	}
	return 0, nil
}

// rollbackFailed is the result of an attempt whose rollback failed: an
// infrastructure error of class rollback_failed; its work did not run.
func (rl *rollbacker) rollbackFailed(msg string) executor.Result {
	now := rl.clock.Now()
	return executor.Result{Outcome: executor.OutcomeInfraError, ErrorClass: executor.ClassRollbackFailed,
		Error: "rollback: " + msg + "; the attempt's work did not run", StartedAt: now, FinishedAt: now}
}

// rollback puts the working tree back to the task-start snapshot before
// attempt `attempt` of task t, rolling back attempt from. It
// keeps the evidence of the failed tree first, unless a complete record of
// it exists already (a rollback interrupted by a crash, D9), restores,
// removes the directories that emptied, checks the tree hash against the
// task start and appends the task.rolled_back event. It returns the record
// and "" or, for a failed rollback, the record with what is known and why
// it failed.
func (rl *rollbacker) rollback(ctx context.Context, runID, workDir string, t workflow.Task, attempt, from int, recovered bool) (*runmodel.RollbackRecord, string) {
	rec := &runmodel.RollbackRecord{RolledBackAttempt: from, Recovered: recovered}
	k, base, err := taskBase(rl.repo, rl.stateDir, runID, t.ID, from)
	if err != nil {
		return rec, "no task-start snapshot to roll back to: " + err.Error()
	}
	baseDir := filepath.Join(rl.stateDir, guardDirRel(runID, t.ID, k))
	rec.BaseAttempt, rec.BaseTreeSHA256 = k, base.Hash()
	dirRel := rollbackDirRel(runID, t.ID, from)
	dir := filepath.Join(rl.stateDir, dirRel)
	rec.Patch, rec.Changes = filepath.Join(dirRel, rollbackPatchName), filepath.Join(dirRel, rollbackChangesName)

	ch, err := readRollbackChanges(filepath.Join(dir, rollbackChangesName))
	checked := false // the base copies were checked in this try
	switch {
	case err == nil && (ch.BaseAttempt != k || ch.BaseTreeSHA256 != rec.BaseTreeSHA256):
		return rec, fmt.Sprintf("the recorded evidence %s names another task start (attempt %d) than the snapshot found (attempt %d)", rec.Changes, ch.BaseAttempt, k)
	case err == nil:
		// The evidence is complete: a restore may have begun. It runs again
		// from the same base, which is idempotent.
	case errors.Is(err, fs.ErrNotExist):
		var msg string
		if ch, msg = rl.rollbackEvidence(ctx, runID, workDir, t, from, k, base, baseDir, dir, rec, nil); msg != "" {
			return rec, msg
		}
		checked = true
	default:
		return rec, "the evidence of an earlier try is unreadable: " + err.Error()
	}
	rec.TreeBefore, rec.BetweenChanged, rec.Paths = ch.TreeBefore, ch.BetweenChanged, len(ch.Paths)
	var created []string
	for _, p := range ch.Paths {
		if p.Change == snapshot.Created {
			rec.Removed++
			created = append(created, p.Path)
		} else {
			rec.Restored++
		}
	}
	if st, err := os.Stat(filepath.Join(dir, rollbackPatchName)); err == nil {
		rec.PatchBytes = st.Size()
	}
	rl.rollbackNotes(runID, t.ID, fmt.Sprint(from), dir)
	if rollbackHook != nil && rollbackHook("evidence") {
		return rec, "stopped by a test at evidence"
	}

	// After a crash the copies the restore reads are checked again: the
	// earlier try's check is from before it.
	if !checked {
		if bad := verifyBaseCopies(rl.repo, base, baseDir, ch.Paths); len(bad) > 0 {
			rec.Errors = bad
			return rec, describeRollbackErrors("task-start copies do not match their record, so nothing was restored", bad)
		}
	}
	vs, err := rl.repo.Revert(ctx, workDir, rl.stateDir, base, func(p string) string { return snapshot.CopyPath(baseDir, p) })
	if err != nil {
		return rec, "the tree could not be compared with the task start: " + err.Error()
	}
	for _, v := range vs {
		if v.Error != "" {
			rec.Errors = append(rec.Errors, runmodel.RollbackError{Path: v.Path, Error: v.Error})
		}
	}
	dirs, errs := rl.repo.RemoveEmptiedDirs(workDir, base, created)
	rec.DirsRemoved = len(dirs)
	for _, err := range errs {
		rec.Errors = append(rec.Errors, runmodel.RollbackError{Error: "remove directory: " + err.Error()})
	}
	if rollbackHook != nil && rollbackHook("restored") {
		return rec, "stopped by a test at restored"
	}
	after, err := rl.repo.Scan(ctx, workDir, rl.stateDir)
	if err != nil {
		return rec, "the tree after the restore could not be hashed: " + err.Error()
	}
	rec.TreeAfter = after.Hash()
	if rec.TreeAfter != rec.BaseTreeSHA256 || len(rec.Errors) > 0 {
		var paths []string
		for _, c := range snapshot.Changes(base, after) {
			paths = append(paths, c.Change+" "+pathText(c.Path))
		}
		more := ""
		if len(paths) > maxRollbackErrorPaths {
			more = fmt.Sprintf(" and %d more", len(paths)-maxRollbackErrorPaths)
			paths = paths[:maxRollbackErrorPaths]
		}
		msg := fmt.Sprintf("the tree after restoring (sha256 %s) differs from the task start (sha256 %s)", rec.TreeAfter, rec.BaseTreeSHA256)
		if rec.TreeAfter == rec.BaseTreeSHA256 {
			msg = "the restore met errors"
		}
		if len(paths) > 0 {
			msg += ": " + strings.Join(paths, ", ") + more
		}
		if len(rec.Errors) > 0 {
			msg = describeRollbackErrors(msg, rec.Errors)
		}
		return rec, msg
	}
	detail := map[string]any{
		"attempt": attempt, "rolled_back_attempt": from, "base_attempt": k, "base_tree_sha256": rec.BaseTreeSHA256,
		"tree_before": rec.TreeBefore, "tree_after": rec.TreeAfter, "paths": rec.Paths, "restored": rec.Restored,
		"removed": rec.Removed, "dirs_removed": rec.DirsRemoved, "between_changed": rec.BetweenChanged,
		"patch": rec.Patch, "changes": rec.Changes, "patch_bytes": rec.PatchBytes, "recovered": recovered,
	}
	if err := rl.store.AppendTaskEvent(ctx, runID, t.ID, runmodel.EventRolledBack, detail, rl.clock.Now()); err != nil {
		return rec, "the tree was restored but the rollback could not be recorded: " + err.Error()
	}
	rl.log.Info("rolled back", "run", runID, "task", t.ID, "attempt", attempt, "rolled_back_attempt", from,
		"base_attempt", k, "restored", rec.Restored, "removed", rec.Removed, "recovered", recovered)
	return rec, ""
}

// rollbackEvidence records the failed tree before anything is restored:
// its manifest, the base copies it needs checked,
// copies of its changed regular files, the patch, and changes.json last.
// mid, if set, is called once before.json is written.
func (rl *rollbacker) rollbackEvidence(ctx context.Context, runID, workDir string, t workflow.Task, from, k int, base *snapshot.Snapshot, baseDir, dir string, rec *runmodel.RollbackRecord, mid func()) (*rollbackChanges, string) {
	if err := os.MkdirAll(filepath.Join(dir, rollbackAfterDir), 0o700); err != nil {
		return nil, "the evidence directory could not be made: " + err.Error()
	}
	before, err := rl.repo.ScanAgainst(ctx, workDir, rl.stateDir, base)
	if err != nil {
		return nil, "the tree before the rollback could not be read: " + err.Error()
	}
	if err := rl.repo.SaveSnapshot(before, filepath.Join(dir, rollbackBeforeName)); err != nil {
		return nil, "the tree before the rollback could not be recorded: " + err.Error()
	}
	if mid != nil {
		mid()
	}
	ch := &rollbackChanges{BaseAttempt: k, BaseTreeSHA256: rec.BaseTreeSHA256, TreeBefore: before.Hash()}
	if end, err := rl.repo.LoadSnapshot(filepath.Join(rl.stateDir, guardDirRel(runID, t.ID, from), endName)); err == nil {
		h := end.Hash()
		n := len(snapshot.Changes(end, before))
		ch.EndTreeSHA256, ch.BetweenChanged = &h, &n
	}
	changes := snapshot.Changes(base, before)
	var copies []string
	for _, c := range changes {
		p := rollbackPath{Path: c.Path, Change: c.Change}
		if old, ok := base.Files[c.Path]; ok {
			p.Before = &old
		}
		if cur, ok := before.Files[c.Path]; ok {
			p.After = &cur
			if cur.Link == "" {
				copies = append(copies, c.Path)
			}
		}
		ch.Paths = append(ch.Paths, p)
	}
	if bad := verifyBaseCopies(rl.repo, base, baseDir, ch.Paths); len(bad) > 0 {
		rec.Errors = bad
		return nil, describeRollbackErrors("task-start copies do not match their record, so nothing was restored", bad)
	}
	afterDir := filepath.Join(dir, rollbackAfterDir)
	if err := rl.repo.CopyFiles(workDir, afterDir, before, copies); err != nil {
		return nil, "the failed tree's files could not be copied: " + err.Error()
	}
	f, err := os.OpenFile(filepath.Join(dir, rollbackPatchName), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, "the patch could not be written: " + err.Error()
	}
	werr := rl.repo.WriteDiff(ctx, dir, baseDir, afterDir, base, before, changes, f)
	if err := errors.Join(werr, f.Close()); err != nil {
		return nil, "the patch could not be written: " + err.Error()
	}
	if ch.Paths == nil {
		ch.Paths = []rollbackPath{}
	}
	b, err := json.MarshalIndent(ch, "", "  ")
	if err == nil {
		err = writeFileAtomic(filepath.Join(dir, rollbackChangesName), b)
	}
	if err != nil {
		return nil, "the change list could not be written: " + err.Error()
	}
	return ch, ""
}

// readRollbackChanges reads changes.json.
func readRollbackChanges(path string) (*rollbackChanges, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ch rollbackChanges
	if err := json.Unmarshal(b, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

// copyVerifier checks a kept copy of a file against its snapshot entry:
// what verifyBaseCopies needs of the repository.
type copyVerifier interface {
	VerifyCopy(dir, p string, e snapshot.Entry) error
}

// verifyBaseCopies checks the task-start copy of every changed path that
// was a regular file at the start; it returns the failures.
func verifyBaseCopies(repo copyVerifier, base *snapshot.Snapshot, baseDir string, paths []rollbackPath) []runmodel.RollbackError {
	var bad []runmodel.RollbackError
	for _, p := range paths {
		old, had := base.Files[p.Path]
		if !had || old.Link != "" {
			continue
		}
		if err := repo.VerifyCopy(baseDir, p.Path, old); err != nil {
			msg := "its task-start copy does not match its record"
			if !errors.Is(err, snapshot.ErrCopyMismatch) {
				msg = "its task-start copy cannot be read: " + err.Error()
			}
			bad = append(bad, runmodel.RollbackError{Path: p.Path, Error: msg})
		}
	}
	return bad
}

// describeRollbackErrors is msg followed by up to maxRollbackErrorPaths
// paths and their errors.
func describeRollbackErrors(msg string, errs []runmodel.RollbackError) string {
	var parts []string
	for i, e := range errs {
		if i == maxRollbackErrorPaths {
			parts = append(parts, fmt.Sprintf("and %d more", len(errs)-i))
			break
		}
		if e.Path == "" {
			parts = append(parts, e.Error)
			continue
		}
		parts = append(parts, pathText(e.Path)+": "+e.Error)
	}
	return msg + " (" + strings.Join(parts, "; ") + ")"
}

// rollbackNotes copies the patch and the change list into the task's notes
// directory as rollback/attempt-<n>.patch and .json, for the next attempt
// ($GOGOL_ARTIFACT_DIR). The state directory's copies stay authoritative; a
// failure is logged, not fatal.
func (rl *rollbacker) rollbackNotes(runID, taskID, from string, dir string) {
	notes := filepath.Join(rl.stateDir, notesDirRel(runID, taskID), "rollback")
	err := os.MkdirAll(notes, 0o700)
	for _, f := range []struct{ src, dst string }{
		{rollbackPatchName, "attempt-" + from + ".patch"},
		{rollbackChangesName, "attempt-" + from + ".json"},
	} {
		if err != nil {
			break
		}
		var b []byte
		if b, err = os.ReadFile(filepath.Join(dir, f.src)); err == nil {
			err = writeFileAtomic(filepath.Join(notes, f.dst), b)
		}
	}
	if err != nil {
		rl.log.Error("copy the rollback's evidence to the notes failed", "run", runID, "task", taskID, "error", err)
	}
}

// rolledBackEvent returns the payload of the task.rolled_back event of
// attempt of task, if the journal has one.
func (rl *rollbacker) rolledBackEvent(ctx context.Context, runID, taskID string, attempt int) (map[string]any, bool, error) {
	evs, err := rl.store.Events(ctx, runID)
	if err != nil {
		return nil, false, err
	}
	for i := len(evs) - 1; i >= 0; i-- {
		ev := evs[i]
		if ev.Type != runmodel.EventRolledBack || ev.TaskID != taskID {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(ev.Payload), &m) != nil || m["cause"] == runmodel.RollbackCauseInterrupted {
			continue // an interrupted attempt's own rollback
		}
		if n, ok := m["attempt"].(float64); ok && int(n) == attempt {
			return m, true, nil
		}
	}
	return nil, false, nil
}

// RollbackFromEvent rebuilds a rollback record from its event's payload.
func RollbackFromEvent(m map[string]any) *runmodel.RollbackRecord {
	num := func(k string) int {
		v, _ := m[k].(float64)
		return int(v)
	}
	str := func(k string) string {
		v, _ := m[k].(string)
		return v
	}
	r := &runmodel.RollbackRecord{RolledBackAttempt: num("rolled_back_attempt"), BaseAttempt: num("base_attempt"),
		BaseTreeSHA256: str("base_tree_sha256"), TreeBefore: str("tree_before"), TreeAfter: str("tree_after"),
		Paths: num("paths"), Restored: num("restored"), Removed: num("removed"), DirsRemoved: num("dirs_removed"),
		Patch: str("patch"), Changes: str("changes"), PatchBytes: int64(num("patch_bytes"))}
	if v, ok := m["between_changed"].(float64); ok {
		n := int(v)
		r.BetweenChanged = &n
	}
	r.Recovered, _ = m["recovered"].(bool)
	return r
}

// recoverRollback completes the rollback an interrupted attempt of t
// started with. It returns nil when the attempt started
// without one; the record of a rollback already completed (its event
// exists); or the record of the rollback it completes now, with "" or why
// it failed.
func (rl *rollbacker) recoverRollback(ctx context.Context, runID, workDir string, t workflow.Task, attempt int) (*runmodel.RollbackRecord, string, error) {
	if !t.RollsBack() {
		return nil, "", nil
	}
	atts, err := rl.store.Attempts(ctx, runID, t.ID)
	if err != nil {
		return nil, "", fmt.Errorf("task %q: load attempts: %w", t.ID, err)
	}
	from := 0
	for _, a := range atts {
		if a.N == attempt {
			from = a.RollbackFrom
		}
	}
	if from == 0 {
		return nil, "", nil
	}
	if m, ok, err := rl.rolledBackEvent(ctx, runID, t.ID, attempt); err != nil {
		return nil, "", fmt.Errorf("task %q: read the journal: %w", t.ID, err)
	} else if ok {
		return RollbackFromEvent(m), "", nil
	}
	rec, msg := rl.rollback(ctx, runID, workDir, t, attempt, from, true)
	return rec, msg, nil
}
