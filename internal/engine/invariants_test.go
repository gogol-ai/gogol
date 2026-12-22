//go:build unix

package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// noSandbox is a machine that cannot give a sandbox.
type noSandbox struct{}

func (noSandbox) CheckSandbox(_ context.Context, w *workflow.Workflow, _, _ string) ([]string, error) {
	if !w.Sandbox {
		return nil, nil
	}
	return nil, errors.New("no sandbox on this machine")
}

// The engine holds what a run needs of where it runs for every caller,
// not only for the command line, which checks the same first: a start is
// refused before anything is created.
func TestStartRefusedWhereTheRunCannotRun(t *testing.T) {
	t.Parallel()
	sandboxed := parseWF(t, `
  - {id: a, `+agentTask+`}
`)
	sandboxed.Sandbox = true
	for _, tc := range []struct {
		name string
		w    *workflow.Workflow
		dir  func(t *testing.T) string
		want string
	}{
		{name: "rollback without a worktree", w: parseWF(t, rbLoop), dir: func(t *testing.T) string { return gitRepo(t, rbFiles) },
			want: `run refused: task "fix" sets rollback: task_start, which runs only in a run's own worktree, and the run has none`},
		{name: "sandbox the machine cannot give", w: sandboxed, dir: func(t *testing.T) string { return t.TempDir() },
			want: "run refused: no sandbox on this machine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			eng := e.verifyEngine(fakeExec(func(context.Context, executor.Request) executor.Result {
				t.Error("an agent ran in a refused run")
				return executor.Result{Outcome: executor.OutcomeSucceeded}
			}))
			eng.UseSandboxCheck(noSandbox{})
			id := engine.NewRunID(time.Now())
			_, err := eng.Run(context.Background(), id, tc.w, tc.dir(t))
			if !errors.Is(err, engine.ErrStartRefused) || err.Error() != tc.want {
				t.Fatalf("Run = %v, want %q", err, tc.want)
			}
			if _, err := e.store.GetRun(context.Background(), id); !errors.Is(err, runmodel.ErrNotFound) {
				t.Fatalf("a refused run was created: %v", err)
			}
		})
	}
}

// Resume holds the same conditions under the run's lock, with the resume
// preflight's messages, for a caller that did not run the preflight: a
// run stored without a worktree whose task rolls back, or whose sandbox
// this machine cannot give, is refused, changing nothing.
func TestResumeHoldsWhereTheRunRuns(t *testing.T) {
	t.Parallel()
	sandboxed := parseWF(t, `
  - {id: a, `+agentTask+`}
`)
	sandboxed.Sandbox = true
	for _, tc := range []struct {
		name string
		w    *workflow.Workflow
		want string
	}{
		{name: "rollback without a worktree", w: parseWF(t, rbLoop),
			want: `run RUN cannot resume: task "fix" sets rollback: task_start, which rewrites the working tree, and the run has no worktree of its own (a rollback runs only in a run's worktree)`},
		{name: "sandbox the machine cannot give", w: sandboxed,
			want: "run RUN cannot resume: no sandbox on this machine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := context.Background()
			snap, err := json.Marshal(tc.w)
			if err != nil {
				t.Fatal(err)
			}
			id := engine.NewRunID(time.Now())
			var ids []string
			for _, task := range tc.w.Tasks {
				ids = append(ids, task.ID)
			}
			// Stored as another build, or a run started before the engine
			// held these, would have left it.
			if err := e.store.CreateRun(ctx, runmodel.NewRun{ID: id, Name: tc.w.Name, WorkDir: gitRepo(t, rbFiles), Snapshot: snap,
				SHA256: fmt.Sprintf("%x", sha256.Sum256(snap)), TaskIDs: ids, At: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := e.store.SetRunStatus(ctx, id, runmodel.RunInterrupted, time.Now()); err != nil {
				t.Fatal(err)
			}
			_, beforeHead, err := e.store.JournalHead(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			eng := e.verifyEngine(fakeExec(func(context.Context, executor.Request) executor.Result {
				t.Error("an agent ran in a refused resume")
				return executor.Result{Outcome: executor.OutcomeSucceeded}
			}))
			eng.UseSandboxCheck(noSandbox{})
			_, err = eng.Resume(ctx, id, engine.Decisions{})
			want := strings.ReplaceAll(tc.want, "RUN", id)
			if err == nil || err.Error() != want || !errors.Is(err, engine.ErrBadDecision) {
				t.Fatalf("Resume = %v, want %q matching ErrBadDecision", err, want)
			}
			run, err := e.store.GetRun(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != runmodel.RunInterrupted {
				t.Errorf("run is %s after a refused resume, want interrupted", run.Status)
			}
			if _, head, _ := e.store.JournalHead(ctx, id); head != beforeHead {
				t.Errorf("a refused resume appended to the journal")
			}
		})
	}
}
