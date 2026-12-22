package engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/hook"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Evidence anchors: every attempt that ends Succeeded or
// NeedsHuman in a git work tree records the hash of the tree its evidence
// was given on; in a run that makes run commits, an exclusive task's
// success is also committed on the run's branch by gogol.

// anchoring is what an orchestration needs to anchor its attempts.
type anchoring struct {
	// on: the run's working directory is inside a git work tree.
	on bool
	// wt is the run's worktree when the run makes run commits, else nil;
	// for an attempt in a lane, the lane's worktree and branch.
	wt *runmodel.Worktree
	// lane names the lane (gitmodel.LaneName) of an attempt in one, and
	// generation its generation.
	lane       string
	generation int
}

// anchorer saves the judged tree of an attempt and commits it in a
// committing run, and on resume compares and commits an
// operator's approvals and accepted assumptions. It holds only what it
// uses of the engine; e.anchors() builds it.
type anchorer struct {
	store    AttemptReader
	repo     anchorRepo
	stateDir string
	log      *slog.Logger
	clock    Clock
}

// anchorRepo is what anchoring reads and changes of the repository: its
// head and trees, the run's commits, and the scans of the working tree.
type anchorRepo interface {
	snapshotLoader
	CheckWorkTree(ctx context.Context, workDir string) error
	Commit(ctx context.Context, root, branch string, msg gitmodel.CommitMessage, at time.Time) (sha string, made bool, err error)
	Excluder(workDir, stateDir string) func(string) bool
	Head(ctx context.Context, root, branch string) (string, error)
	HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error)
	IsAncestor(ctx context.Context, root, sha, ref string) (bool, error)
	Prefix(ctx context.Context, dir string) (string, error)
	Prepare(ctx context.Context, root, branch string, msg gitmodel.CommitMessage, at time.Time) (gitmodel.Prepared, error)
	SaveSnapshot(snap *snapshot.Snapshot, path string) error
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	TreeDiff(ctx context.Context, dir, commit, prefix string, snap *snapshot.Snapshot, skip func(string) bool) ([]string, error)
}

func (e *Engine) anchors() *anchorer {
	return &anchorer{store: e.store, repo: e.repo, stateDir: e.stateDir, log: e.log, clock: e.clock}
}

// anchoringFor decides how the attempts of run, working in workDir, are
// anchored: not at all outside a git work tree, with run commits only for
// a run created in a worktree by a binary that makes them.
func (an *anchorer) anchoringFor(ctx context.Context, run runmodel.RunRecord, workDir string) anchoring {
	var a anchoring
	if an.repo.CheckWorkTree(ctx, workDir) != nil {
		return a
	}
	a.on = true
	if run.RunCommits && run.Worktree != nil {
		a.wt = run.Worktree
	}
	return a
}

// evidenceState is the part of decide that does not depend on the task's
// progress: Succeeded or NeedsHuman when the attempt's process result and
// evidence make it so, else "" (the attempt fails, is retried, cancelled
// or iterates). decide and the anchor step share it, so they cannot
// disagree about which attempts are anchored.
func evidenceState(res executor.Result, v verification) runmodel.TaskState {
	if len(v.violations) > 0 || res.Outcome != executor.OutcomeSucceeded {
		return ""
	}
	if v.reviewHuman {
		return runmodel.NeedsHuman
	}
	switch v.verdict {
	case runmodel.VerdictPass:
		if v.checksPassed() && !v.unmet {
			if v.waitAssumptions {
				// Earned, and waiting for the operator's decisions on what
				// was assumed.
				return runmodel.NeedsHuman
			}
			return runmodel.Succeeded
		}
		return ""
	case runmodel.VerdictFail:
		return ""
	}
	return runmodel.NeedsHuman
}

// anchorsDirRel holds the scanned trees of NeedsHuman attempts, from which
// an approval refused for a changed tree lists the changed paths.
func anchorFileRel(runID, taskID string, attempt int) string {
	return filepath.Join("runs", runID, "anchors", fmt.Sprintf("%s.%d.json", taskID, attempt))
}

// anchorFailed makes the attempt an infrastructure error of class
// anchor_failed: whatever its evidence said, it is not Succeeded, and it
// is neither retried nor iterated. The evidence stays with it.
func anchorFailed(res *executor.Result, format string, args ...any) {
	res.Outcome, res.ErrorClass = executor.OutcomeInfraError, executor.ClassAnchorFailed
	res.Error = "anchor: " + fmt.Sprintf(format, args...)
}

// anchor is the last step of an attempt, in its worker after the whole
// evidence (verdict, result check, checks, review, output capture) and
// before the result goes to the coordinator: for an exclusive task, still
// inside its exclusive window. prev is the run commit recorded last.
func (an *anchorer) anchor(ctx context.Context, a anchoring, task workflow.Task, req executor.Request, prev string, res *executor.Result, v *verification) {
	if !a.on {
		return
	}
	state := evidenceState(*res, *v)
	if state != runmodel.Succeeded && state != runmodel.NeedsHuman {
		return
	}
	gctx := context.WithoutCancel(ctx)
	if r := v.review; r != nil && state == runmodel.Succeeded && r.Verdict == runmodel.VerdictPass && len(r.Violations) == 0 && r.TreeSHA256 != "" {
		// the guard's Revert has just confirmed the tree is the reviewed one, and
		// output capture only reads it.
		v.tree, v.ended = r.TreeSHA256, v.reviewTree
	} else {
		snap, err := an.repo.Scan(gctx, req.WorkDir, an.stateDir)
		if err != nil {
			anchorFailed(res, "the tree could not be hashed: %v", err)
			res.FinishedAt = an.clock.Now()
			return
		}
		v.tree, v.ended = snap.Hash(), snap
		if state == runmodel.NeedsHuman {
			path := filepath.Join(an.stateDir, anchorFileRel(req.RunID, task.ID, req.Attempt))
			err := os.MkdirAll(filepath.Dir(path), 0o700)
			if err == nil {
				err = an.repo.SaveSnapshot(snap, path)
			}
			if err != nil {
				// Only the list of changed paths of a refused approval needs it.
				an.log.Error("save the judged tree failed", "run", req.RunID, "task", task.ID, "error", err)
			}
		}
	}
	if state != runmodel.Succeeded || a.wt == nil || !task.Exclusive() {
		return
	}
	// The commit is only prepared here: the coordinator publishes it after
	// the attempt's judgement is stored.
	attemptHook("attempt:anchored:" + task.ID)
	msg := gitmodel.Message{Run: req.RunID, Task: task.ID, Attempt: req.Attempt, Iteration: max(req.Iteration, 1), TreeSHA256: v.tree, Lane: a.lane}
	p, err := an.repo.Prepare(gctx, a.wt.Root, a.wt.Branch, msg, an.clock.Now())
	if err != nil {
		anchorFailed(res, "the run commit could not be made: %v", err)
		res.FinishedAt = an.clock.Now()
		return
	}
	// The commit holds the files as they were when it was made, which is
	// after the judged tree was scanned: they must be the same files.
	if v.ended != nil {
		changed, err := an.preparedDiff(gctx, a, req.WorkDir, p.Commit, v.ended)
		if err != nil {
			anchorFailed(res, "the run commit could not be compared with the judged tree: %v", err)
			res.FinishedAt = an.clock.Now()
			return
		}
		if len(changed) > 0 {
			anchorFailed(res, "the tree changed while the run commit was made, so it is not the judged tree: %s", listPaths(changed))
			res.FinishedAt = an.clock.Now()
			return
		}
	}
	v.commit, v.commitNew = p.Commit, !p.Unchanged
	v.root, v.branch, v.parent, v.lane, v.generation = a.wt.Root, a.wt.Branch, p.Parent, a.lane, a.generation
	if prev != "" {
		if in, err := an.repo.IsAncestor(gctx, a.wt.Root, prev, p.Commit); err == nil && !in {
			v.previousMissing = prev
		}
	}
	an.log.Info("run commit prepared", "run", req.RunID, "task", task.ID, "attempt", req.Attempt, "commit", p.Commit, "parent", p.Parent, "unchanged", p.Unchanged)
	attemptHook("attempt:prepared:" + task.ID)
}

// preparedDiff lists the files in which the prepared commit's tree, at the
// working directory's place in its repository, differs from the judged
// tree.
func (an *anchorer) preparedDiff(ctx context.Context, a anchoring, workDir, commit string, judged *snapshot.Snapshot) ([]string, error) {
	prefix, err := an.repo.Prefix(ctx, workDir)
	if err != nil {
		return nil, err
	}
	return an.repo.TreeDiff(ctx, a.wt.Root, commit, prefix, judged, an.repo.Excluder(workDir, an.stateDir))
}

// listPaths names up to 10 paths and how many more there are.
func listPaths(paths []string) string {
	if len(paths) <= 10 {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:10], ", "), len(paths)-10)
}

// attemptHook marks a point of an attempt's end or of its completion by
// resume, at which a test build can stop or kill gogol.
func attemptHook(point string) {
	hook.At(point)
	if testAttemptHook != nil {
		testAttemptHook(point)
	}
}

// testAttemptHook is called at each attemptHook point by tests.
var testAttemptHook func(point string)

// lastRunCommit is the run commit recorded last among atts (by attempt
// id), or "".
func lastRunCommit(atts []runmodel.AttemptRecord, cur string, curID int64) (string, int64) {
	for _, a := range atts {
		if a.CommitSHA != "" && a.ID > curID {
			cur, curID = a.CommitSHA, a.ID
		}
	}
	return cur, curID
}

// approval is what the comparison of an approved task's anchor with the
// current tree found.
type approval struct {
	attempt runmodel.AttemptRecord
	current string // the current tree hash; "" without an anchor
	changed []string
	accept  bool
}

// snapshotLoader reads a snapshot file: what changedPaths needs of the
// repository.
type snapshotLoader interface {
	LoadSnapshot(path string) (*snapshot.Snapshot, error)
}

// changedPaths lists the paths that differ between the judged tree of the
// attempt (its saved anchor file or reviewed tree) and cur; nil if neither
// was saved.
func changedPaths(repo snapshotLoader, stateDir, runID, taskID string, attempt int, cur *snapshot.Snapshot) []string {
	for _, rel := range []string{anchorFileRel(runID, taskID, attempt), filepath.Join(reviewDirRel(runID, taskID, attempt), reviewTreeName)} {
		old, err := repo.LoadSnapshot(filepath.Join(stateDir, rel))
		if err != nil {
			continue
		}
		var out []string
		for _, c := range snapshot.Changes(old, cur) {
			out = append(out, c.Path)
		}
		return out
	}
	return nil
}

// compareApprovals hashes the current tree once and compares it with the
// anchor of each approved task's last attempt. A task whose tree changed
// and that is not named by AcceptChanges refuses the resume; nothing has
// changed when it does.
func (an *anchorer) compareApprovals(ctx context.Context, run runmodel.RunRecord, d Decisions) (map[string]*approval, error) {
	out := map[string]*approval{}
	var cur *snapshot.Snapshot
	on := an.repo.CheckWorkTree(ctx, run.WorkDir) == nil
	for _, id := range d.Approve {
		atts, err := an.store.Attempts(ctx, run.ID, id)
		if err != nil || len(atts) == 0 {
			return nil, fmt.Errorf("%w: --approve %s: its last attempt cannot be read", ErrBadDecision, id)
		}
		ap := &approval{attempt: atts[len(atts)-1], accept: containsID(d.AcceptChanges, id)}
		out[id] = ap
		if ap.attempt.TreeSHA256 == "" || !on {
			continue
		}
		if cur == nil {
			if cur, err = an.repo.Scan(ctx, run.WorkDir, an.stateDir); err != nil {
				return nil, fmt.Errorf("--approve %s: hash the current tree: %w", id, err)
			}
		}
		ap.current = cur.Hash()
		if ap.current == ap.attempt.TreeSHA256 {
			continue
		}
		ap.changed = changedPaths(an.repo, an.stateDir, run.ID, id, ap.attempt.N, cur)
		if ap.accept {
			continue
		}
		return nil, fmt.Errorf("%w: %s", ErrBadDecision, refusal(id, ap))
	}
	return out, nil
}

// refusal explains an approval refused because the tree changed since the
// task's evidence, and the two ways on.
func refusal(id string, ap *approval) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--approve %s refused: the tree changed since its evidence was given\n", id)
	fmt.Fprintf(&b, "  anchor: tree %s (attempt %d)\n  now:    tree %s\n", ap.attempt.TreeSHA256, ap.attempt.N, ap.current)
	switch n := len(ap.changed); {
	case n == 0:
		b.WriteString("  changed paths: unknown (the judged tree was not saved)\n")
	case n <= 10:
		fmt.Fprintf(&b, "  changed paths (%d): %s\n", n, strings.Join(ap.changed, ", "))
	default:
		fmt.Fprintf(&b, "  changed paths (%d): %s and %d more\n", n, strings.Join(ap.changed[:10], ", "), n-10)
	}
	fmt.Fprintf(&b, "To approve it with these changes: --approve %s --accept-changes %s --reason <text>\n", id, id)
	fmt.Fprintf(&b, "To run it again on the current tree: --retry %s", id)
	return b.String()
}

// commitApproval makes the run commit of an approved exclusive task, before
// the approval is stored. A commit made by an earlier approve that died
// before storing it has the same tree as the head and is recorded again;
// it counts as gogol's when its trailers name this attempt.
func (an *anchorer) commitApproval(ctx context.Context, run runmodel.RunRecord, t workflow.Task, ap *approval) error {
	return an.commitDecision(ctx, run, t, ap, "approve", "--approve "+t.ID)
}

// commitDecision is commitApproval for the operator decision named in the
// commit's trailer; flag names the decision in an error (the
// acceptance of a task's assumptions commits the same way).
func (an *anchorer) commitDecision(ctx context.Context, run runmodel.RunRecord, t workflow.Task, ap *approval, decision, flag string) error {
	a := an.anchoringFor(ctx, run, run.WorkDir)
	if a.wt == nil || !t.Exclusive() {
		return nil
	}
	msg := gitmodel.Message{Run: run.ID, Task: t.ID, Attempt: ap.attempt.N, Iteration: max(ap.attempt.Iteration, 1),
		TreeSHA256: ap.attempt.TreeSHA256, Decision: decision}
	if ap.accept && ap.current != "" && ap.current != ap.attempt.TreeSHA256 {
		msg.AcceptedTree = ap.current
	}
	sha, made, err := an.repo.Commit(ctx, a.wt.Root, a.wt.Branch, msg, an.clock.Now())
	if err != nil {
		return fmt.Errorf("%s: the run commit could not be made, nothing was changed: %w", flag, err)
	}
	if !made {
		if tr, err := an.repo.HeadTrailers(ctx, a.wt.Root, sha); err == nil && gitmodel.Names(tr, run.ID, t.ID, ap.attempt.N) {
			made = true
		}
	}
	ap.attempt.CommitSHA, ap.attempt.CommitNew = sha, made
	return nil
}

// approvalDetail adds the comparison and the commit of an approval to its
// event, and returns what the attempt stores with it.
func approvalDetail(ap *approval, detail map[string]any) *runmodel.AttemptAnchor {
	if ap.attempt.TreeSHA256 == "" {
		detail["anchor"] = "none"
	} else {
		detail["tree_sha256"] = ap.attempt.TreeSHA256
		if ap.current != "" {
			changed := ap.current != ap.attempt.TreeSHA256
			detail["current_tree_sha256"] = ap.current
			detail["tree_changed"] = changed
			detail["changed_paths"] = len(ap.changed)
			detail["accepted_changes"] = ap.accept && changed
		}
	}
	anchor := &runmodel.AttemptAnchor{N: ap.attempt.N}
	if ap.accept && ap.current != "" && ap.current != ap.attempt.TreeSHA256 {
		anchor.ApprovedTree = ap.current
	}
	if ap.attempt.CommitSHA != "" {
		detail["commit"] = ap.attempt.CommitSHA
		detail["commit_new"] = ap.attempt.CommitNew
		anchor.CommitSHA, anchor.CommitNew = ap.attempt.CommitSHA, ap.attempt.CommitNew
	}
	if anchor.ApprovedTree == "" && anchor.CommitSHA == "" {
		return nil
	}
	return anchor
}

// unrecordedCommit returns the head of the run's branch when its trailers
// name the interrupted attempt: a run commit made before gogol died, whose
// evidence was never stored. It is noted, never adopted.
func (an *anchorer) unrecordedCommit(ctx context.Context, run runmodel.RunRecord, t workflow.Task, attempt int) string {
	if !t.Exclusive() || !run.RunCommits || run.Worktree == nil {
		return ""
	}
	head, err := an.repo.Head(ctx, run.Worktree.Root, run.Worktree.Branch)
	if err != nil {
		return ""
	}
	tr, err := an.repo.HeadTrailers(ctx, run.Worktree.Root, head)
	if err != nil || !gitmodel.Names(tr, run.ID, t.ID, attempt) {
		return ""
	}
	return head
}

func containsID(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
