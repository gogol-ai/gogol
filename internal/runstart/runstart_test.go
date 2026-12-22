//go:build unix

package runstart_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runstart"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// repo is git in memory: the branches there, and what was made and removed.
type repo struct {
	source             gitmodel.WorktreeSource
	inspectErr, noTree error
	oldGit             error
	branches           map[string]bool
	createErr          error
	created, removed   []string
	branchKept         string
}

func (r *repo) Inspect(context.Context, string) (*gitmodel.WorktreeSource, error) {
	s := r.source
	return &s, r.inspectErr
}
func (r *repo) CheckWorkTree(context.Context, string) error       { return r.noTree }
func (r *repo) GitVersionAtLeast(context.Context, int, int) error { return r.oldGit }
func (r *repo) RevParse(_ context.Context, _, rev string) (string, error) {
	if r.branches[strings.TrimPrefix(rev, "refs/heads/")] {
		return "abc", nil
	}
	return "", errors.New("no such ref")
}
func (r *repo) CreateWorktree(_ context.Context, _, path, _, _ string) error {
	if r.createErr == nil {
		r.created = append(r.created, path)
	}
	return r.createErr
}
func (r *repo) RemoveWorktree(_ context.Context, root, _ string, _ gitmodel.RemoveOptions) (gitmodel.Removed, error) {
	r.removed = append(r.removed, root)
	return gitmodel.Removed{BranchDeleted: r.branchKept == "", BranchKept: r.branchKept}, nil
}

// runs are the ids the store holds.
type runs map[string]bool

func (s runs) GetRun(_ context.Context, id string) (runmodel.RunRecord, error) {
	if s[id] {
		return runmodel.RunRecord{ID: id}, nil
	}
	return runmodel.RunRecord{}, runmodel.ErrNotFound
}

type sandbox struct {
	warnings []string
	err      error
}

func (s sandbox) CheckSandbox(context.Context, *workflow.Workflow, string, string) ([]string, error) {
	return s.warnings, s.err
}

// runner is an engine that ends with err; a run it creates is in s.
type runner struct {
	s       runs
	creates bool
	err     error
}

func (r runner) RunFrom(_ context.Context, id string, _ *workflow.Workflow, _ string, _ *runmodel.Worktree, _ runmodel.WorkflowSource) (engine.Result, error) {
	if r.creates {
		r.s[id] = true
	}
	return engine.Result{RunID: id}, r.err
}

func ptr(b bool) *bool { return &b }

func clean() *repo {
	return &repo{source: gitmodel.WorktreeSource{Top: "/r", Prefix: "sub/dir", Head: "0123456789"}}
}

const id = "20260101-000000-abcdef"

func refused(err error) bool { var r *runstart.Refusal; return errors.As(err, &r) }
func taken(err error) bool   { var r *runstart.IDTaken; return errors.As(err, &r) }

// A setting given for the run wins over the workflow's, both ways, and the
// sandbox's is set in the workflow the run is stored with.
func TestOverrides(t *testing.T) {
	t.Parallel()
	for _, own := range []bool{false, true} {
		for _, given := range []*bool{nil, ptr(false), ptr(true)} {
			want := own
			if given != nil {
				want = *given
			}
			w := &workflow.Workflow{Worktree: own, Sandbox: own}
			g := clean()
			p, _, err := runstart.Decide(context.Background(), g, w, "/r/sub/dir", runstart.Overrides{Worktree: given, Sandbox: given})
			if err != nil {
				t.Fatal(err)
			}
			if w.Sandbox != want {
				t.Errorf("workflow %v, given %v: sandbox %v", own, given, w.Sandbox)
			}
			st := runstart.Starter{Repo: g, Sandbox: sandbox{}, Runs: runs{}, StateDir: t.TempDir()}
			r, _, err := st.Prepare(context.Background(), p, "")
			if err != nil {
				t.Fatal(err)
			}
			if (r.Worktree != nil) != want || len(g.created) == 1 != want {
				t.Errorf("workflow %v, given %v: worktree %+v, made %q", own, given, r.Worktree, g.created)
			}
			wd := "/r/sub/dir"
			if want {
				wd = filepath.Join(st.StateDir, "worktrees", r.ID, "sub", "dir")
			}
			if r.WorkDir != wd {
				t.Errorf("works in %s, want %s", r.WorkDir, wd)
			}
		}
	}
}

func TestDecideRefusals(t *testing.T) {
	t.Parallel()
	lane := workflow.Task{ID: "a", Isolation: workflow.IsolationWorktree}
	guarded := workflow.Task{ID: "a", ProtectedFiles: []string{"x"}}
	boom := errors.New("boom")
	for _, x := range []struct {
		name string
		repo func(*repo)
		wt   bool
		task workflow.Task
		want string
	}{
		{"no repository", func(r *repo) { r.inspectErr = boom }, true, workflow.Task{ID: "a"}, "needs a git repository with a commit: boom"},
		{"tracked changes", func(r *repo) { r.source.Tracked = []string{"f"} }, true, workflow.Task{ID: "a"}, "uncommitted changes (f)"},
		{"lane with an old git", func(r *repo) { r.oldGit = boom }, true, lane, "sets isolation"},
		{"lane without a worktree", func(*repo) {}, false, lane, "runs only in a run's own worktree"},
		{"guarded outside a work tree", func(r *repo) { r.noTree = boom }, false, guarded, "to be a git work tree: boom"},
	} {
		g := clean()
		x.repo(g)
		w := &workflow.Workflow{Worktree: x.wt, Tasks: []workflow.Task{x.task}}
		_, _, err := runstart.Decide(context.Background(), g, w, "/r", runstart.Overrides{})
		if !refused(err) || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: err = %v, want a refusal with %q", x.name, err, x.want)
		}
	}
}

// A refused start makes no worktree, and still returns the warnings.
func TestPrepareRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	branch := gitmodel.Branch(id)
	for _, x := range []struct {
		name string
		set  func(st *runstart.Starter, g *repo)
		ok   func(error) bool
	}{
		{"sandbox", func(st *runstart.Starter, _ *repo) { st.Sandbox = sandbox{[]string{"w"}, errors.New("none")} }, refused},
		{"run exists", func(st *runstart.Starter, _ *repo) { st.Runs = runs{id: true} }, taken},
		{"worktree path exists", func(st *runstart.Starter, _ *repo) {
			if err := os.MkdirAll(filepath.Join(st.StateDir, "worktrees", id), 0o700); err != nil {
				t.Fatal(err)
			}
		}, taken},
		{"branch exists", func(_ *runstart.Starter, g *repo) { g.branches = map[string]bool{branch: true} }, taken},
		{"git fails", func(_ *runstart.Starter, g *repo) { g.createErr = errors.New("disk full") },
			func(err error) bool {
				return !refused(err) && !taken(err) && err.Error() == "create worktree: disk full"
			}},
	} {
		g := clean()
		st := runstart.Starter{Repo: g, Sandbox: sandbox{warnings: []string{"w"}}, Runs: runs{}, StateDir: t.TempDir()}
		x.set(&st, g)
		p, _, err := runstart.Decide(ctx, g, &workflow.Workflow{Worktree: true}, "/r", runstart.Overrides{})
		if err != nil {
			t.Fatal(err)
		}
		_, warnings, err := st.Prepare(ctx, p, id)
		if err == nil || !x.ok(err) {
			t.Errorf("%s: err = %v", x.name, err)
		}
		if len(warnings) != 1 || len(g.created) != 0 {
			t.Errorf("%s: warnings %q, made %q", x.name, warnings, g.created)
		}
	}
}

// Two starts given one id, the other first between the check and the
// worktree: the id is taken, for a given id only.
func TestBranchMadeMeanwhile(t *testing.T) {
	t.Parallel()
	g := clean()
	g.createErr, g.branches = errors.New("branch exists"), map[string]bool{gitmodel.Branch(id): true}
	st := runstart.Starter{Repo: g, Runs: runs{}, StateDir: t.TempDir()}
	wt := engine.NewRunWorktree(st.StateDir, id, "abc")
	if err := st.MakeWorktree(context.Background(), "/r", id, wt, true); !taken(err) {
		t.Errorf("given id: %v", err)
	}
	if err := st.MakeWorktree(context.Background(), "/r", id, wt, false); err == nil || taken(err) {
		t.Errorf("fresh id: %v", err)
	}
}

// The worktree goes only with a run that was never created.
// Another command that holds the run's lock is creating the run of that id.
func TestStartWhileTheRunIsBeingCreated(t *testing.T) {
	t.Parallel()
	st := runstart.Starter{Repo: clean(), Runs: runs{}, StateDir: t.TempDir()}
	_, _, err := st.Start(context.Background(), runner{runs{}, false, fmt.Errorf("lock: %w", rundir.ErrOwned)}, runstart.Run{ID: id}, runmodel.WorkflowSource{})
	if !taken(err) || !strings.Contains(err.Error(), "another command is creating the run") {
		t.Errorf("err %v", err)
	}
}

func TestStartDiscardsTheWorktree(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	for _, x := range []struct {
		name     string
		creates  bool
		err      error
		kept     string
		removed  int
		warnings int
		taken    bool
	}{
		{"succeeded", true, nil, "", 0, 0, false},
		{"failed after it was created", true, boom, "", 0, 0, false},
		{"never created", false, boom, "", 1, 0, false},
		{"never created, branch kept", false, boom, "it moved", 1, 1, false},
		{"created by another command", true, runmodel.ErrRunExists, "", 0, 0, true},
	} {
		g := clean()
		g.branchKept = x.kept
		s := runs{}
		st := runstart.Starter{Repo: g, Runs: s, StateDir: t.TempDir()}
		r := runstart.Run{ID: id, Worktree: engine.NewRunWorktree(st.StateDir, id, "abc")}
		_, warnings, err := st.Start(context.Background(), runner{s, x.creates, x.err}, r, runmodel.WorkflowSource{})
		if !errors.Is(err, x.err) || taken(err) != x.taken || len(g.removed) != x.removed || len(warnings) != x.warnings {
			t.Errorf("%s: err %v, removed %q, warnings %q", x.name, err, g.removed, warnings)
		}
	}
}
