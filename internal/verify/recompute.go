//go:build unix

package verify

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/gogol-ai/gogol/internal/snapshot"
)

// interrupted reports whether the operator stopped verify.
func interrupted(ctx context.Context) bool { return ctx.Err() != nil }

// recompute is step 7: the temporary worktree, the trees, the checks and
// the write boundary. The worktree is removed whatever happens.
func (v *verifier) recompute(ctx context.Context) (err error) {
	root := filepath.Join(v.d.StateDir, "verify", v.run.ID)
	// Holding the run's lock: no other verify of this run is running, so
	// any tree/ left is a killed one's.
	if err := v.git.PruneLeftovers(ctx, v.top, root); err != nil {
		return refusef("remove the temporary worktree of an earlier verify: %v", err)
	}
	v.tree = filepath.Join(v.dir, "tree")
	if err := v.git.AddDetached(ctx, v.top, v.tree, v.target); err != nil {
		if interrupted(ctx) {
			return ErrInterrupted
		}
		return refusef("create the temporary worktree: %v", err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if rerr := v.git.RemoveDetached(cctx, v.top, v.tree); rerr != nil && err == nil {
			err = fmt.Errorf("remove the temporary worktree %s: %w", v.tree, rerr)
		}
	}()
	steps := []func(context.Context) error{v.checkFinalAnchor, v.checkCommits, v.checkInterruptedHeads, v.checkTasks, v.checkIntegrations, v.checkBoundaries}
	if v.gate != nil {
		steps = append(steps, v.checkCandidate)
	}
	for _, step := range steps {
		if err := step(ctx); err != nil {
			if interrupted(ctx) {
				return ErrInterrupted
			}
			return err
		}
		if interrupted(ctx) {
			return ErrInterrupted
		}
	}
	return nil
}

// hash checks sha out clean in the temporary worktree and hashes the run's
// working subdirectory there, memoized per commit.
func (v *verifier) hash(ctx context.Context, sha string) (*snapshot.Snapshot, error) {
	if s, ok := v.hashes[sha]; ok {
		return s, nil
	}
	if err := v.clean(ctx, sha); err != nil {
		return nil, fmt.Errorf("check out %s: %w", short12(sha), err)
	}
	s, err := v.scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("hash %s: %w", short12(sha), err)
	}
	v.hashes[sha] = s
	return s, nil
}

// scan hashes the run's working subdirectory in the temporary worktree as
// it is now.
func (v *verifier) scan(ctx context.Context) (*snapshot.Snapshot, error) {
	work := filepath.Join(v.tree, filepath.FromSlash(v.subdir))
	state := v.d.StateDir
	if v.stateRel != "" {
		state = filepath.Join(work, v.stateRel)
	}
	return v.trees.Scan(ctx, work, state)
}

// permOnly reports whether m and s differ at most in permission bits other
// than the executable bit: the same paths, contents and link targets.
func permOnly(m, s *snapshot.Snapshot) bool {
	if len(m.Files) != len(s.Files) {
		return false
	}
	for p, e := range m.Files {
		f, ok := s.Files[p]
		if !ok || f.Hash != e.Hash || f.Link != e.Link {
			return false
		}
		if e.Link == "" && (f.Mode&0o111 != 0) != (e.Mode&0o111 != 0) {
			return false
		}
	}
	return true
}

// matches compares a commit's tree with an attempt's anchor: exact, or
// equal but for permission bits by a manifest gogol saved whose hash is the
// anchor.
func (v *verifier) matches(task string, n int, anchor string, s *snapshot.Snapshot) (exact, perm bool) {
	if s.Hash() == anchor {
		return true, false
	}
	for _, m := range v.p.Manifests[manifestKey(task, n)] {
		if m.Hash() == anchor && permOnly(m, s) {
			return false, true
		}
	}
	return false, false
}

func (v *verifier) inTask(task string) bool { return v.req.Task == "" || v.req.Task == task }
