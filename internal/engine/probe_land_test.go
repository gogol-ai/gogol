//go:build unix

package engine_test

import (
	"context"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// crashAfter runs real commands and makes the store fail once the named
// task's command has ended: the orchestrator "dies" with that task Running
// and its effect in place.
type crashAfter struct {
	inner engine.Executor
	task  string
	e     *env
}

func (c crashAfter) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	res, err := c.inner.Execute(ctx, req)
	if req.TaskID == c.task {
		c.e.store.set(func(runmodel.Transition) bool { return true })
	}
	return res, err
}

// adoptedLast is a worktree run whose last decision is the adoption of
// "publish": "g" succeeded with a run commit, the orchestrator died while
// publish ran, and the resume's probe found the marker publish had left.
func (e *env) adoptedLast(t *testing.T, publish string) wtRun {
	t.Helper()
	w := newWTRun(t, e, map[string]string{"a.txt": "a\n"})
	y := `
  - {id: g, executor: shell, command: "printf 'g\n' > g.txt", writes: ["g.txt"]}
  - {id: publish, executor: shell, command: '` + publish + `', depends_on: [g], done_if: {command: 'test -f "$GOGOL_ARTIFACT_DIR/published"'}}
`
	eng := newEngine(e.store, map[string]engine.Executor{
		workflow.ExecutorShell: crashAfter{inner: &shell.Executor{}, task: "publish", e: e},
	}, e.stateDir, nil)
	if _, err := eng.RunIn(context.Background(), w.id, parseWF(t, y), w.wt.Root, &w.wt); err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(nil)
	res, err := e.resume(t, noAgent(), w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	if a := e.attempts(w.id, "publish"); len(a) != 1 || a[0].TreeSHA256 != "" || a[0].CommitSHA != "" || a[0].Probe == nil {
		t.Fatalf("publish: %+v", a)
	}
	return w
}

// Adoption is not an anchored decision. A run whose last
// decision is an adoption lands on the anchor of its last success, and a
// tree changed since then is refused like any other change.
func TestLandAfterAdoption(t *testing.T) {
	t.Parallel()
	t.Run("tree unchanged", func(t *testing.T) {
		e := newEnv(t)
		w := e.adoptedLast(t, `touch "$GOGOL_ARTIFACT_DIR/published"`)
		res, err := e.land(w, w.top, false, "")
		if err != nil || res.TreeSHA256 != e.lastAttempt(w.id, "g").TreeSHA256 {
			t.Fatalf("%+v %v", res, err)
		}
		if a, _ := e.landedPayload(t, w.id)["anchor"].(map[string]any); a["task"] != "g" {
			t.Errorf("anchor %v", a)
		}
	})
	t.Run("tree changed by the adopted command", func(t *testing.T) {
		e := newEnv(t)
		w := e.adoptedLast(t, `printf p > p.txt; touch "$GOGOL_ARTIFACT_DIR/published"`)
		_, err := e.land(w, w.top, false, "")
		refusedAs(t, err, land.KindTreeChanged)
		res, err := e.land(w, w.top, true, "publish wrote its receipt")
		if err != nil || !res.AcceptedChanges || res.TreeSHA256 != e.lastAttempt(w.id, "g").TreeSHA256 {
			t.Fatalf("%+v %v", res, err)
		}
		if gitOut(t, w.top, "show", "main:p.txt") != "p" {
			t.Error("the accepted tree was not landed")
		}
	})
}
