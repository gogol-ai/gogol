//go:build unix

package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// preflightRepo is the resume preflight's repository without git: it
// answers Verify and CheckWorkTree as told and records that they were
// asked.
type preflightRepo struct {
	verify, workTree error
	asked            *[]string
}

func (f preflightRepo) Verify(_ context.Context, root, branch string) error {
	*f.asked = append(*f.asked, "verify "+root+" "+branch)
	return f.verify
}

func (f preflightRepo) CheckWorkTree(_ context.Context, dir string) error {
	*f.asked = append(*f.asked, "worktree "+dir)
	return f.workTree
}

// fakeSandbox is a SandboxCheck that refuses with err.
type fakeSandbox struct {
	err      error
	warnings []string
	stateDir *string
}

func (f fakeSandbox) CheckSandbox(_ context.Context, _ *workflow.Workflow, stateDir, _ string) ([]string, error) {
	*f.stateDir = stateDir
	return f.warnings, f.err
}

// The checks a run must pass before it resumes are the engine's: decided
// through the two methods of git they need and a SandboxCheck, without git, in their order,
// with their messages, and each refusal matches ErrBadDecision.
func TestResumePreflight(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stateDir := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	plain := workflow.Workflow{Name: "wf", Tasks: []workflow.Task{{ID: "a"}}}
	guarded := workflow.Workflow{Name: "wf", Tasks: []workflow.Task{{ID: "a"}, {ID: "g", ProtectedFiles: []string{"go.mod"}}}}
	rollback := workflow.Workflow{Name: "wf", Tasks: []workflow.Task{{ID: "r", Rollback: workflow.RollbackTaskStart}}}
	base := "0123456789abcdef0123456789abcdef01234567"
	newRun := func(t *testing.T, w workflow.Workflow, withWorktree bool, replay *runmodel.ReplayMarker) (string, *runmodel.Worktree) {
		t.Helper()
		snap, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		id := engine.NewRunID(time.Now())
		var wt *runmodel.Worktree
		if withWorktree {
			wt = &runmodel.Worktree{Root: "/wt/" + id, Branch: "gogol/" + id, BaseCommit: base}
		}
		var ids []string
		for _, task := range w.Tasks {
			ids = append(ids, task.ID)
		}
		if err := db.CreateRun(ctx, runmodel.NewRun{ID: id, Name: "wf", WorkDir: "/work/" + id, Worktree: wt,
			Snapshot: snap, SHA256: fmt.Sprintf("%x", sha256.Sum256(snap)), TaskIDs: ids, At: time.Now(), Replay: replay}); err != nil {
			t.Fatal(err)
		}
		return id, wt
	}

	for _, tc := range []struct {
		name     string
		w        workflow.Workflow
		worktree bool
		replay   *runmodel.ReplayMarker
		pruned   bool
		verify   error
		workTree error
		sandbox  error
		warnings []string
		// want is the refusal's message, with RUN for the run's id; ""
		// for none.
		want      string
		wantAsked []string
		pruneErr  bool
	}{
		{name: "replayed", w: plain, worktree: true, verify: errors.New("gone"),
			replay: &runmodel.ReplayMarker{Cassette: "abcdef0123456789", SourceRun: "src"},
			want:   "run RUN was replayed from cassette abcdef012345 (recorded run src); resuming it would start real agents in a replayed run: nothing was changed; replay the cassette again, or start a real run"},
		{name: "pruned before the worktree", w: plain, worktree: true, verify: errors.New("gone"), pruned: true, pruneErr: true,
			want: "invalid decision: run RUN: its guard copies were pruned "},
		{name: "worktree gone", w: plain, worktree: true, verify: errors.New("the worktree is missing"),
			want: "run RUN cannot resume: the worktree is missing. The run works in the git worktree /wt/RUN on branch gogol/RUN (made from 0123456); " +
				"restore it (in the repository: git worktree prune, then git worktree add /wt/RUN gogol/RUN), or check that branch out there again",
			wantAsked: []string{"verify /wt/RUN gogol/RUN"}},
		{name: "rollback without a worktree", w: rollback,
			want: `run RUN cannot resume: task "r" sets rollback: task_start, which rewrites the working tree, and the run has no worktree of its own (a rollback runs only in a run's worktree)`},
		{name: "guard outside a work tree", w: guarded, workTree: errors.New("not a git work tree"),
			want:      `task "g" sets protected_files or writes, which need the working directory to be a git work tree: not a git work tree`,
			wantAsked: []string{"worktree /work/RUN"}},
		{name: "sandbox unavailable", w: plain, sandbox: errors.New("no sandbox here"),
			want: "run RUN cannot resume: no sandbox here"},
		{name: "sandbox warnings", w: plain, warnings: []string{"no effect"}},
		{name: "every check passes", w: guarded, worktree: true,
			wantAsked: []string{"verify /wt/RUN gogol/RUN", "worktree /work/RUN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, _ := newRun(t, tc.w, tc.worktree, tc.replay)
			if tc.pruned {
				in := runmodel.Pruned{Dirs: []string{"guard/a.1/files"}, Status: "failed", Version: "test"}
				if err := db.AppendRunEvent(ctx, id, runmodel.EventPruned, in.Detail(), time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			var asked []string
			var sandboxState string
			p := engine.NewResumePreflight(db, preflightRepo{verify: tc.verify, workTree: tc.workTree, asked: &asked},
				fakeSandbox{err: tc.sandbox, warnings: tc.warnings, stateDir: &sandboxState}, stateDir)
			warnings, err := p.Check(ctx, id)
			if strings.Join(warnings, "\n") != strings.Join(tc.warnings, "\n") {
				t.Errorf("warnings %q, want %q", warnings, tc.warnings)
			}
			want := strings.ReplaceAll(tc.want, "RUN", id)
			switch {
			case want == "" && err != nil:
				t.Fatalf("ResumePreflight = %v, want no refusal", err)
			case want == "":
			case err == nil:
				t.Fatalf("ResumePreflight passed, want %q", want)
			case tc.pruneErr && (!strings.HasPrefix(err.Error(), want) || !errors.Is(err, engine.ErrRunPruned)):
				t.Fatalf("ResumePreflight = %v, want a pruned refusal %q...", err, want)
			case !tc.pruneErr && err.Error() != want:
				t.Fatalf("ResumePreflight =\n%v\nwant\n%v", err, want)
			}
			if err != nil && !errors.Is(err, engine.ErrBadDecision) {
				t.Errorf("refusal %v does not match ErrBadDecision", err)
			}
			wantAsked := strings.Split(strings.ReplaceAll(strings.Join(tc.wantAsked, "\n"), "RUN", id), "\n")
			if strings.Join(asked, "\n") != strings.Join(wantAsked, "\n") {
				t.Errorf("repository asked %q, want %q", asked, wantAsked)
			}
			if want == "" || tc.sandbox != nil {
				if sandboxState != stateDir {
					t.Errorf("sandbox checked with state directory %q, want %q", sandboxState, stateDir)
				}
			} else if sandboxState != "" {
				t.Errorf("sandbox checked after a refusal")
			}
		})
	}

	// A run that is not there is left to Resume to report.
	t.Run("unknown run", func(t *testing.T) {
		var asked []string
		var state string
		p := engine.NewResumePreflight(db, preflightRepo{asked: &asked}, fakeSandbox{stateDir: &state}, stateDir)
		if _, err := p.Check(ctx, engine.NewRunID(time.Now())); err != nil {
			t.Fatalf("ResumePreflight = %v, want nothing for a run that is not there", err)
		}
	})

	// The preflight reads and changes nothing, refused or not.
	t.Run("changes nothing", func(t *testing.T) {
		id, _ := newRun(t, plain, true, nil)
		before, err := db.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		beforeSeq, beforeHead, err := db.JournalHead(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var asked []string
		var state string
		p := engine.NewResumePreflight(db, preflightRepo{verify: errors.New("gone"), asked: &asked}, fakeSandbox{stateDir: &state}, stateDir)
		if _, err := p.Check(ctx, id); err == nil || !strings.HasPrefix(err.Error(), "run "+id+" cannot resume: gone.") {
			t.Fatalf("ResumePreflight = %v, want the worktree refusal", err)
		}
		run, err := db.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != before.Status {
			t.Errorf("run status %s after a refused preflight, was %s", run.Status, before.Status)
		}
		if seq, head, _ := db.JournalHead(ctx, id); seq != beforeSeq || head != beforeHead {
			t.Errorf("journal head %d %s after a refused preflight, was %d %s", seq, head, beforeSeq, beforeHead)
		}
	})
}
