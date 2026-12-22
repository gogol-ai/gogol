//go:build unix

package verify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// prepareTarget is step 6: the target commit, the run's
// working subdirectory in it and the sandbox.
func (v *verifier) prepareTarget(ctx context.Context) error {
	wt := v.run.Worktree
	if wt == nil && v.req.At == "" {
		v.rep.Header = append(v.rep.Header, "Target:    none")
		v.rep.Add(Item{What: "checks", Kind: KindCannotVerify, Contrib: Unverifiable,
			Detail: "checks not re-run: the run has no commits; commit its results and give --at COMMIT"})
		return nil
	}
	switch {
	case v.req.At != "":
		sha, err := v.git.ResolveCommit(ctx, v.top, v.req.At)
		if err != nil {
			return refusef("--at %s: %v", v.req.At, err)
		}
		v.target, v.targetSource = sha, "at"
	default:
		if sha, err := v.git.ResolveCommit(ctx, v.top, "refs/heads/"+wt.Branch); err == nil {
			v.target, v.targetSource = sha, "branch"
			break
		}
		for i := len(v.p.Events) - 1; i >= 0; i-- {
			e := v.p.Events[i]
			if e.Type != runmodel.EventLanded || e.Str("commit") == "" {
				continue
			}
			// A squash or merge commit never holds the final anchor: the
			// landing's source does.
			landed := e.Str("commit")
			if m := e.Str("mode"); m == gitmodel.KindSquash || m == gitmodel.KindMerge {
				landed = e.Str("source")
				if !v.git.Contains(ctx, v.top, landed) {
					return refusef("cannot verify: the landing's source commit %s no longer exists (the run was landed by %s and its branch %s is gone); give --at COMMIT",
						short12(landed), m, wt.Branch)
				}
			}
			if v.git.Contains(ctx, v.top, landed) {
				v.target, v.targetSource = landed, "landed"
			}
			break
		}
		if v.target == "" {
			return refusef("no target: the run's branch %s is gone and no landing is recorded; give --at COMMIT", wt.Branch)
		}
	}
	if wt != nil {
		rel, err := filepath.Rel(realPath(wt.Root), realPath(v.run.WorkDir))
		if err != nil || strings.HasPrefix(rel, "..") {
			return refusef("the run's working directory %s is not inside its worktree %s", v.run.WorkDir, wt.Root)
		}
		if rel != "." {
			v.subdir = filepath.ToSlash(rel)
		}
	} else {
		prefix, err := v.git.Prefix(ctx, v.run.WorkDir)
		if err != nil {
			v.target = ""
			v.rep.Header = append(v.rep.Header, "Target:    none")
			v.rep.Add(Item{What: "checks", Kind: KindCannotVerify, Contrib: Unverifiable,
				Detail: "the run's working directory is not in a git work tree, so it has no anchors to compare"})
			return nil
		}
		v.subdir = prefix
	}
	if rel, err := filepath.Rel(realPath(v.run.WorkDir), realPath(v.d.StateDir)); err == nil && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		v.stateRel = rel
	}
	if wt != nil && v.targetSource == "branch" {
		if err := v.buildSnapshot(ctx); err != nil {
			return err
		}
	}
	switch {
	case v.req.NoSandbox:
		// The operator's choice: no probe, whatever the machine.
		v.sandboxName, v.noSB, v.sandboxDisabled = "none", "--no-sandbox", true
	default:
		if err := v.sb.Check(); err != nil {
			v.sandboxName, v.noSB = "none", err.Error()
		} else {
			v.sandboxName = v.sb.Mechanism()
		}
	}
	branchTip := "branch " + gitmodel.BranchPrefix + v.run.ID + " tip"
	what := map[string]string{"at": "--at", "branch": branchTip, "landed": "landed commit"}[v.targetSource] + " " + short12(v.target)
	if sn := v.snapshot; sn != nil {
		what = fmt.Sprintf("snapshot %s of the worktree (uncommitted, %s) on %s %s", short12(sn.commit), plural(len(sn.paths), "path"),
			branchTip, short12(sn.parent))
	}
	v.rep.Header = append(v.rep.Header, fmt.Sprintf("Target:    %s   Sandbox: %s", what, v.sandboxName))
	if v.noSB != "" {
		v.rep.Header = append(v.rep.Header, fmt.Sprintf("Sandbox:   none (%s): checks ran unconfined", v.noSB))
	}
	return nil
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// buildSnapshot makes the snapshot of the run's uncommitted worktree the
// target, before any check runs: for a succeeded run
// with a final anchor whose worktree is on the run's branch and has
// changes in the working directory. The worktree is hashed before and
// after, only to classify.
func (v *verifier) buildSnapshot(ctx context.Context) error {
	wt := v.run.Worktree
	if _, err := os.Stat(wt.Root); err != nil {
		v.wtGone = true
		return nil
	}
	if err := v.git.VerifyWorktree(ctx, wt.Root, wt.Branch); err != nil {
		v.wtErr = err
		return nil
	}
	if v.run.Status != runmodel.RunSucceeded {
		return nil
	}
	fa := runmodel.FinalAnchorOf(Records(v.p.Events), v.p.Attempts)
	if fa == nil {
		return nil
	}
	if a, ok := v.p.attempt(fa.Task, fa.Attempt); ok && a.CommitSHA != "" {
		// The final tree was committed: the tip must hold it, and later
		// edits of the worktree are not the run's.
		return nil
	}
	// Leftovers of an earlier, killed verify of the run (the lock is held).
	if old, err := filepath.Glob(filepath.Join(v.d.StateDir, "verify", v.run.ID, "*", "snapshot.index*")); err == nil {
		for _, p := range old {
			_ = os.Remove(p)
		}
	}
	w1, err := v.hashLive(ctx)
	if err != nil {
		return refusef("hash the run's worktree: %v", err)
	}
	commit, tree, paths, err := v.git.Snapshot(ctx, wt.Root, v.target, v.subdir, filepath.ToSlash(v.stateRel),
		gitmodel.SnapshotMessage{Run: v.run.ID}, v.finalAnchorTime(fa), filepath.Join(v.dir, "snapshot.index"))
	if err != nil {
		if interrupted(ctx) {
			return ErrInterrupted
		}
		return refusef("build the snapshot of the run's worktree: %v", err)
	}
	if commit == "" {
		return nil // nothing uncommitted in the working directory
	}
	if v.d.Hook != nil {
		v.d.Hook("snapshot", "", "")
	}
	w2, err := v.hashLive(ctx)
	if err != nil {
		return refusef("hash the run's worktree: %v", err)
	}
	v.w1 = w1
	v.snapshot = &snapshotInfo{commit: commit, parent: v.target, tree: tree, paths: paths}
	v.target, v.targetSource = commit, "snapshot"
	v.rep.Snapshot = short12(commit)
	if v.subdir != "" {
		dirty, err := v.git.DirtyNoLock(ctx, wt.Root)
		if err != nil {
			return refusef("read the status of the run's worktree: %v", err)
		}
		var outside []string
		for _, p := range dirty {
			if !strings.HasPrefix(p, v.subdir+"/") {
				outside = append(outside, p)
			}
		}
		if len(outside) > 0 {
			v.rep.Note("uncommitted paths outside the run's working directory are not in the snapshot and are judged by no evidence (gogol land refuses them): %s",
				gitmodel.List(outside, 10))
		}
	}
	if w1.Hash() != w2.Hash() {
		v.rep.Add(Item{What: "worktree", Recorded: "tree " + short12(w1.Hash()), Now: "tree " + short12(w2.Hash()), Kind: KindCannotVerify,
			Contrib: Unverifiable, Detail: "the worktree changed while verify read it"})
	}
	return nil
}

// hashLive hashes the run's working directory in its live worktree, the
// state directory left out, as the engine hashes an anchor.
func (v *verifier) hashLive(ctx context.Context) (*snapshot.Snapshot, error) {
	return v.trees.Scan(ctx, v.run.WorkDir, v.d.StateDir)
}

// finalAnchorTime is the time of the journal event that decided the final
// anchor: the snapshot's date, so that an unchanged worktree gives the same
// snapshot commit. The Unix epoch when it cannot be read.
func (v *verifier) finalAnchorTime(fa *runmodel.AnchorRef) time.Time {
	evs := runmodel.AnchorEvents(Records(v.p.Events))
	for i := len(evs) - 1; i >= 0; i-- {
		if c := evs[i]; c.Task == fa.Task && c.Attempt == fa.Attempt && c.Index < len(v.p.Entries) {
			if t, err := time.Parse(time.RFC3339Nano, v.p.Entries[c.Index].At); err == nil {
				return t.UTC()
			}
			break
		}
	}
	return time.Unix(0, 0).UTC()
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
