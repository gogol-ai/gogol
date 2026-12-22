package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// reviewBaseFile is base.json of a review directory: which
// snapshot the diff is against, that tree's hash, and what changed between
// the task's attempts, not by them. It is written before tree.json, so a
// tree.json written by this binary implies a complete base.json.
type reviewBaseFile struct {
	BaseAttempt    int          `json:"base_attempt"`
	BaseTreeSHA256 string       `json:"base_tree_sha256"`
	Between        []betweenGap `json:"between"`
	// RolledBackBefore is the latest attempt of the task that started with
	// a rollback to the task start, 0 for none; Between covers
	// only the attempts from it on.
	RolledBackBefore int `json:"rolled_back_before,omitempty"`
}

// rollbackNote is the latest rollback of a task as a review states it: the
// attempt that started with it and what it restored and removed.
type rollbackNote struct {
	attempt, restored, removed int
}

// betweenGap is what changed in the tree from the end of attempt After of a
// task to the start of its next attempt Before that ran its work; Unknown
// when attempt After left no record of the tree it ended with.
type betweenGap struct {
	After   int               `json:"after_attempt"`
	Before  int               `json:"before_attempt"`
	Unknown bool              `json:"unknown,omitempty"`
	Changes []snapshot.Change `json:"changes,omitempty"`
}

// betweenCount is the number of distinct paths changed between attempts,
// nil when a gap is unknown.
func betweenCount(gaps []betweenGap) *int {
	seen := map[string]bool{}
	for _, g := range gaps {
		if g.Unknown {
			return nil
		}
		for _, c := range g.Changes {
			seen[c.Path] = true
		}
	}
	n := len(seen)
	return &n
}

// reviewInput is what a review is built from.
type reviewInput struct {
	// base is the tree at the start of the task: the snapshot of its
	// earliest attempt in the run that took one (baseAttempt, in
	// baseIteration, kept in baseDir); after is the reviewed tree.
	base, after   *snapshot.Snapshot
	baseAttempt   int
	baseIteration int
	baseDir       string
	baseTree      string
	// changes are the paths changed since the task started; own those this
	// attempt changed; between what changed between the task's attempts.
	changes   []snapshot.Change
	own       []snapshot.Change
	between   []betweenGap
	diffPath  string // absolute
	diffBytes int64
	// rollback is the latest rollback before the reviewed attempt, nil
	// when the task's attempts started without one.
	rollback *rollbackNote
}

// empty reports whether the reviewed tree is the tree the task started on.
func (in *reviewInput) empty() bool { return in.after.Hash() == in.baseTree }

// errBaseCopy is a task-start copy that no longer matches its record: a
// diff from it would be no evidence.
type errBaseCopy struct{ path string }

func (e errBaseCopy) Error() string {
	return "the task-start copy of " + pathText(e.path) + " does not match its record"
}

// snapshotDirLoader reads the snapshot kept in a directory: what taskBase
// and the historian need of the repository.
type snapshotDirLoader interface {
	LoadSnapshotDir(dir string) (*snapshot.Snapshot, error)
}

// taskBase finds the tree at the start of task taskID for its attempt n:
// the snapshot of the earliest attempt k <= n of the run with a complete
// manifest. An attempt without one never ran its work.
func taskBase(repo snapshotDirLoader, stateDir, runID, taskID string, n int) (k int, snap *snapshot.Snapshot, err error) {
	return taskBaseFrom(repo, stateDir, runID, taskID, 1, n)
}

// taskBaseFrom is taskBase among attempts from to n.
func taskBaseFrom(repo snapshotDirLoader, stateDir, runID, taskID string, from, n int) (k int, snap *snapshot.Snapshot, err error) {
	for k = max(from, 1); k <= n; k++ {
		snap, err = repo.LoadSnapshotDir(filepath.Join(stateDir, guardDirRel(runID, taskID, k)))
		if errors.Is(err, snapshot.ErrNoSnapshot) {
			continue
		}
		if err != nil {
			return 0, nil, fmt.Errorf("snapshot of attempt %d: %w", k, err)
		}
		return k, snap, nil
	}
	return 0, nil, fmt.Errorf("snapshot of the tree before the work: %w", snapshot.ErrNoSnapshot)
}

// generationStart is the attempt with which the latest lane of the task
// was made (its lane.created event), 1 when there is none.
func (r *reviewer) generationStart() (int, error) {
	taskID := r.t.ID
	evs, err := r.w.store.Events(r.gctx, r.req.RunID)
	if err != nil {
		return 0, fmt.Errorf("read the journal: %w", err)
	}
	from := 1
	for _, ev := range evs {
		if ev.Type != runmodel.EventLaneCreated || ev.TaskID != taskID {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(ev.Payload), &m) == nil {
			if a, ok := m["attempt"].(float64); ok && a >= 1 {
				from = int(a)
			}
		}
	}
	return from, nil
}

// latestRollback is the latest completed rollback of the task at or before
// the reviewed attempt (its task.rolled_back event), nil when there is none.
func (r *reviewer) latestRollback() (*rollbackNote, error) {
	taskID, n := r.t.ID, r.req.Attempt
	evs, err := r.w.store.Events(r.gctx, r.req.RunID)
	if err != nil {
		return nil, fmt.Errorf("read the journal: %w", err)
	}
	var note *rollbackNote
	for _, ev := range evs {
		if ev.Type != runmodel.EventRolledBack || ev.TaskID != taskID {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(ev.Payload), &m) != nil || m["cause"] == runmodel.RollbackCauseInterrupted {
			// An interrupted attempt's rollback restores its own start,
			// not the task start.
			continue
		}
		rb := RollbackFromEvent(m)
		a, _ := m["attempt"].(float64)
		if int(a) <= n && (note == nil || int(a) > note.attempt) {
			note = &rollbackNote{attempt: int(a), restored: rb.Restored, removed: rb.Removed}
		}
	}
	return note, nil
}

// betweenAttempts lists, for each pair of consecutive attempts of the task
// from k to n that ran their work, what changed from the tree the earlier
// one left (its end.json) to the tree the later one started on.
func (r *reviewer) betweenAttempts(k, n int) []betweenGap {
	w, runID, taskID := r.w, r.req.RunID, r.t.ID
	var gaps []betweenGap
	prev := 0
	for j := k; j <= n; j++ {
		start, err := r.w.repo.LoadSnapshotDir(filepath.Join(w.stateDir, guardDirRel(runID, taskID, j)))
		if err != nil {
			continue
		}
		if prev != 0 {
			g := betweenGap{After: prev, Before: j}
			end, err := r.w.repo.LoadSnapshot(filepath.Join(w.stateDir, guardDirRel(runID, taskID, prev), endName))
			if err != nil {
				g.Unknown = true
			} else {
				g.Changes = snapshot.Changes(end, start)
			}
			gaps = append(gaps, g)
		}
		prev = j
	}
	return gaps
}

// prepareInput records the reviewed tree of the attempt against the tree
// at the start of the task: it finds that base, lists and hashes
// the tree, checks the base copy of every changed file against its record,
// copies the files that differ from the base, writes base.json and then the
// manifest (tree.json, last, so that one that exists is complete) and
// renders the diff.
func (r *reviewer) prepareInput() (*reviewInput, error) {
	w, ctx, req, t := r.w, r.gctx, r.req, r.t
	dir := filepath.Join(w.stateDir, reviewDirRel(req.RunID, t.ID, req.Attempt))
	ownDir := filepath.Join(w.stateDir, guardDirRel(req.RunID, t.ID, req.Attempt))
	if err := os.MkdirAll(filepath.Join(dir, reviewAfterDir), 0o700); err != nil {
		return nil, err
	}
	own, err := r.w.repo.LoadSnapshotDir(ownDir)
	if err != nil {
		return nil, fmt.Errorf("snapshot of the tree before the work: %w", err)
	}
	genFrom := 1
	if t.Lane() {
		// A new generation starts from a new lane: the review's base is
		// the tree at the start of the generation.
		if genFrom, err = r.generationStart(); err != nil {
			return nil, err
		}
	}
	k, base, err := taskBaseFrom(w.repo, w.stateDir, req.RunID, t.ID, genFrom, req.Attempt)
	if err != nil {
		return nil, err
	}
	after, err := r.w.repo.Scan(ctx, req.WorkDir, w.stateDir)
	if err != nil {
		return nil, err
	}
	in := &reviewInput{base: base, after: after, baseAttempt: k, baseIteration: 1,
		baseDir: filepath.Join(w.stateDir, guardDirRel(req.RunID, t.ID, k)), baseTree: base.Hash(),
		changes: snapshot.Changes(base, after), own: snapshot.Changes(own, after)}
	if k == req.Attempt {
		in.baseIteration = max(req.Iteration, 1)
	} else if atts, err := w.store.Attempts(ctx, req.RunID, t.ID); err == nil {
		for _, a := range atts {
			if a.N == k {
				in.baseIteration = max(a.Iteration, 1)
			}
		}
	}
	paths := make([]string, len(in.changes))
	for i, c := range in.changes {
		paths[i] = c.Path
		if old, had := base.Files[c.Path]; had {
			if err := r.w.repo.VerifyCopy(in.baseDir, c.Path, old); err != nil {
				if errors.Is(err, snapshot.ErrCopyMismatch) {
					return nil, errBaseCopy{c.Path}
				}
				return nil, err
			}
		}
	}
	// A rollback put the tree back to the task start: what it restored is
	// no change between attempts, and what changed before it is no longer
	// in the tree.
	from := k
	if rb, err := r.latestRollback(); err != nil {
		return nil, err
	} else if rb != nil {
		in.rollback, from = rb, max(k, rb.attempt)
	}
	in.between = r.betweenAttempts(from, req.Attempt)
	if err := r.w.repo.CopyFiles(req.WorkDir, filepath.Join(dir, reviewAfterDir), after, paths); err != nil {
		return nil, err
	}
	bf := reviewBaseFile{BaseAttempt: k, BaseTreeSHA256: in.baseTree, Between: in.between}
	if in.rollback != nil {
		bf.RolledBackBefore = in.rollback.attempt
	}
	b, err := json.Marshal(bf)
	if err == nil {
		err = writeFileAtomic(filepath.Join(dir, reviewBaseName), b)
	}
	if err != nil {
		return nil, fmt.Errorf("write the diff base: %w", err)
	}
	if err := r.w.repo.SaveSnapshot(after, filepath.Join(dir, reviewTreeName)); err != nil {
		return nil, fmt.Errorf("write the reviewed tree: %w", err)
	}
	in.diffPath = filepath.Join(dir, reviewDiffName)
	f, err := os.OpenFile(in.diffPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	werr := r.w.repo.WriteDiff(ctx, dir, in.baseDir, filepath.Join(dir, reviewAfterDir), base, after, in.changes, f)
	if err := errors.Join(werr, f.Close()); err != nil {
		return nil, fmt.Errorf("diff: %w", err)
	}
	if st, err := os.Stat(in.diffPath); err == nil {
		in.diffBytes = st.Size()
	}
	return in, nil
}

// writeFileAtomic writes b to path through a temporary file and a rename.
func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// reviewSource returns where the content of a reviewed file is kept: the
// copy made for the review for a file that differs from the base (the tree
// at the start of the task), else the base's copy.
func reviewSource(afterDir, baseDir string, base, after *snapshot.Snapshot) func(string) string {
	return func(p string) string {
		old, had := base.Files[p]
		if cur, ok := after.Files[p]; ok && (!had || old != cur) {
			return snapshot.CopyPath(afterDir, p)
		}
		return snapshot.CopyPath(baseDir, p)
	}
}
