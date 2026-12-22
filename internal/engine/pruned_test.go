//go:build unix

package engine_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// A run.pruned payload written by AppendRunEvent reads back through
// ParsePruned; an event of another type is rejected.
func TestParsePrunedRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _, err := run(t, e, fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }), wf(t, 1, "id: a"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	in := runmodel.Pruned{Dirs: []string{"guard/a.1/files", "guard/a.2/files"}, Files: 7, Bytes: 17412096,
		Status: "failed", IncludeFailed: true, Version: "test"}
	if err := e.db.AppendRunEvent(ctx, id, runmodel.EventPruned, in.Detail(), at); err != nil {
		t.Fatal(err)
	}
	ev, ok, err := e.db.LastEvent(ctx, id, runmodel.EventPruned)
	if err != nil || !ok {
		t.Fatalf("last event: %v %v", ok, err)
	}
	got, err := runmodel.ParsePruned(ev)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Dirs, ",") != "guard/a.1/files,guard/a.2/files" || got.Files != 7 || got.Bytes != 17412096 ||
		got.Status != "failed" || !got.IncludeFailed || got.Version != "test" || !got.At.Equal(at) || got.Hash == "" || got.Hash != ev.Hash {
		t.Errorf("round trip: %+v", got)
	}
	created, _, _ := e.db.LastEvent(ctx, id, "run.created")
	if _, err := runmodel.ParsePruned(created); err == nil {
		t.Error("a run.created event was read as run.pruned")
	}
}

// "Retry of a pruned failed run": refused with ErrBadDecision
// naming the prune and its time; no task changes state, no event is
// appended. "Run never pruned": the same failed run resumes with --retry.
func TestResumeRefusesPrunedRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	failing := fakeExec(func(context.Context, executor.Request) executor.Result { return fail() })
	succeeding := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })

	e := newEnv(t)
	id, res, err := run(t, e, failing, wf(t, 1, "id: a", "id: after, depends_on: [a]"))
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v %v", res, err)
	}
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	if err := e.db.AppendRunEvent(ctx, id, runmodel.EventPruned, runmodel.Pruned{Dirs: []string{"guard/a.1/files"}, Status: "failed", IncludeFailed: true}.Detail(), at); err != nil {
		t.Fatal(err)
	}
	before, _ := e.db.Events(ctx, id)
	_, err = e.engine(succeeding).Resume(ctx, id, engine.Decisions{Retry: []string{"a"}})
	if !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "its guard copies were pruned 2026-12-14 10:00:00 (gogol prune)") ||
		!strings.Contains(err.Error(), "a retry, review or rollback needs the task-start copies") {
		t.Fatalf("resume of a pruned run: %v", err)
	}
	after, _ := e.db.Events(ctx, id)
	if len(after) != len(before) {
		t.Errorf("events %d -> %d", len(before), len(after))
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed, "after": runmodel.Blocked})
	if r, _ := e.db.GetRun(ctx, id); r.Status != runmodel.RunFailed {
		t.Errorf("status = %s", r.Status)
	}

	// Never pruned: the same kind of run resumes.
	id2, _, err := run(t, e, failing, wf(t, 1, "id: a", "id: after, depends_on: [a]"))
	if err != nil {
		t.Fatal(err)
	}
	res, err = e.engine(succeeding).Resume(ctx, id2, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume of an unpruned run: %+v %v", res, err)
	}

	// A pruned succeeded run gets the pruned message, not the status one.
	id3, _, err := run(t, e, succeeding, wf(t, 1, "id: a"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.AppendRunEvent(ctx, id3, runmodel.EventPruned, runmodel.Pruned{Status: "succeeded"}.Detail(), at); err != nil {
		t.Fatal(err)
	}
	if _, err := e.engine(succeeding).Resume(ctx, id3, engine.Decisions{}); !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "guard copies were pruned") {
		t.Errorf("resume of a pruned succeeded run: %v", err)
	}
}
