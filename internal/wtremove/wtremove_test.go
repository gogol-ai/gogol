//go:build unix

package wtremove

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

const runID = "20260101-000000-abcdef"

type fakeStore struct {
	run   runmodel.RunRecord
	lanes []runmodel.LaneRecord
}

func (f *fakeStore) GetRun(context.Context, string) (runmodel.RunRecord, error) { return f.run, nil }
func (f *fakeStore) Lanes(context.Context, string) ([]runmodel.LaneRecord, error) {
	return f.lanes, nil
}
func (f *fakeStore) LastEvent(context.Context, string, string) (runmodel.EventRecord, bool, error) {
	return runmodel.EventRecord{}, false, nil
}

// fakeRepo records what was removed, in order.
type fakeRepo struct {
	off      map[string]string   // lane path -> why it is off its branch
	dirty    map[string][]string // lane path or worktree root -> dirty paths
	failLane string              // the lane whose removal fails
	wtErr    error               // what removing the run's worktree answers
	calls    []string
	opts     gitmodel.RemoveOptions
}

func (f *fakeRepo) LaneOffBranch(_ context.Context, _, path, _ string) (string, error) {
	return f.off[path], nil
}
func (f *fakeRepo) LaneDirty(_ context.Context, _, path, _ string) ([]string, error) {
	return f.dirty[path], nil
}
func (f *fakeRepo) Dirty(_ context.Context, root string) ([]string, error) { return f.dirty[root], nil }
func (f *fakeRepo) RemoveLane(_ context.Context, _, path, _, _ string, _ bool) (gitmodel.LaneRemoved, error) {
	if path == f.failLane {
		return gitmodel.LaneRemoved{}, errors.New("git said no")
	}
	f.calls = append(f.calls, "lane "+path)
	return gitmodel.LaneRemoved{Worktree: true, BranchDeleted: true}, nil
}
func (f *fakeRepo) RemoveDetached(context.Context, string, string) error {
	f.calls = append(f.calls, "candidate")
	return nil
}
func (f *fakeRepo) RemoveWorktree(_ context.Context, root, _ string, o gitmodel.RemoveOptions) (gitmodel.Removed, error) {
	f.opts = o
	if f.wtErr != nil {
		return gitmodel.Removed{}, f.wtErr
	}
	f.calls = append(f.calls, "worktree "+root)
	return gitmodel.Removed{BranchDeleted: true, Proof: gitmodel.ProofMerged}, nil
}

// fixture is a run with a worktree directory that exists and two lanes.
func fixture(t *testing.T) (*fakeStore, *fakeRepo, Request) {
	t.Helper()
	root := t.TempDir()
	s := &fakeStore{
		run: runmodel.RunRecord{ID: runID, Worktree: &runmodel.Worktree{Root: root, Branch: "gogol/" + runID, BaseCommit: "base"}},
		lanes: []runmodel.LaneRecord{
			{Path: filepath.Join(root, "a"), Branch: "lane/a"},
			{Path: filepath.Join(root, "b"), Branch: "lane/b"},
		},
	}
	return s, &fakeRepo{}, Request{StateDir: t.TempDir(), RunID: runID, From: "/operator"}
}

func TestRemoveTakesLanesBeforeTheWorktree(t *testing.T) {
	s, repo, req := fixture(t)
	res, err := Remove(context.Background(), s, repo, req)
	if err != nil {
		t.Fatal(err)
	}
	root := s.run.Worktree.Root
	want := []string{"lane " + filepath.Join(root, "a"), "lane " + filepath.Join(root, "b"), "candidate", "worktree " + root}
	if !reflect.DeepEqual(repo.calls, want) {
		t.Fatalf("calls = %q, want %q", repo.calls, want)
	}
	if !res.Removed || len(res.Lanes) != 2 || res.Branch.Proof != gitmodel.ProofMerged {
		t.Fatalf("result = %+v", res)
	}
	if repo.opts.From != "/operator" || repo.opts.BaseCommit != "base" || repo.opts.Force {
		t.Fatalf("options = %+v", repo.opts)
	}
}

func TestRemoveRefusesBeforeAnythingIsRemoved(t *testing.T) {
	for name, set := range map[string]func(root string, r *fakeRepo, req *Request){
		"a lane off its branch": func(root string, r *fakeRepo, _ *Request) {
			r.off = map[string]string{filepath.Join(root, "b"): "HEAD is detached"}
		},
		"a lane off its branch, forced": func(root string, r *fakeRepo, req *Request) {
			r.off = map[string]string{filepath.Join(root, "b"): "HEAD is detached"}
			req.Force = true
		},
		"a dirty lane": func(root string, r *fakeRepo, _ *Request) {
			r.dirty = map[string][]string{filepath.Join(root, "a"): {"x.go"}}
		},
		"a dirty worktree": func(root string, r *fakeRepo, _ *Request) {
			r.dirty = map[string][]string{root: {"y.go"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, repo, req := fixture(t)
			set(s.run.Worktree.Root, repo, &req)
			res, err := Remove(context.Background(), s, repo, req)
			var refused *Refusal
			if !errors.As(err, &refused) {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if !strings.Contains(err.Error(), ": nothing was removed; ") {
				t.Fatalf("refusal = %q", err)
			}
			if len(repo.calls) != 0 || len(res.Lanes) != 0 || res.Removed {
				t.Fatalf("removed %q, result %+v", repo.calls, res)
			}
		})
	}
}

func TestRemoveForcedTakesDirtyLanes(t *testing.T) {
	s, repo, req := fixture(t)
	root := s.run.Worktree.Root
	repo.dirty = map[string][]string{filepath.Join(root, "a"): {"x.go"}, root: {"y.go"}}
	req.Force = true
	if _, err := Remove(context.Background(), s, repo, req); err != nil {
		t.Fatal(err)
	}
	if len(repo.calls) != 4 || !repo.opts.Force {
		t.Fatalf("calls = %q, options = %+v", repo.calls, repo.opts)
	}
}

func TestRemoveReportsLanesGoneBeforeAFailure(t *testing.T) {
	s, repo, req := fixture(t)
	root := s.run.Worktree.Root
	repo.failLane = filepath.Join(root, "b")
	res, err := Remove(context.Background(), s, repo, req)
	var failed *Failed
	if !errors.As(err, &failed) || failed.Lane != repo.failLane {
		t.Fatalf("err = %v, want the failure of lane b", err)
	}
	if len(res.Lanes) != 1 || res.Lanes[0].Lane.Path != filepath.Join(root, "a") || res.Removed {
		t.Fatalf("result = %+v", res)
	}
}

func TestRemoveWorktreeErrors(t *testing.T) {
	s, repo, req := fixture(t)
	repo.wtErr = &gitmodel.ErrDirty{Paths: []string{"z.go"}}
	_, err := Remove(context.Background(), s, repo, req)
	var refused *Refusal
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a refusal", err)
	}

	repo.wtErr = errors.New("git said no")
	_, err = Remove(context.Background(), s, repo, req)
	var failed *Failed
	if !errors.As(err, &failed) || failed.Lane != "" {
		t.Fatalf("err = %v, want the failure of the run's worktree", err)
	}
}

func TestRemoveNeedsTheRunsLockAndAWorktree(t *testing.T) {
	s, repo, req := fixture(t)
	release, err := rundir.Lock(req.StateDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Remove(context.Background(), s, repo, req); !errors.Is(err, rundir.ErrOwned) {
		t.Fatalf("err = %v, want rundir.ErrOwned", err)
	}
	release()
	if len(repo.calls) != 0 {
		t.Fatalf("removed %q under another owner", repo.calls)
	}

	s.run.Worktree = nil
	if _, err := Remove(context.Background(), s, repo, req); !errors.Is(err, ErrNoWorktree) {
		t.Fatalf("err = %v, want ErrNoWorktree", err)
	}
}
