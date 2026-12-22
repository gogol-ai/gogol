//go:build unix

package engine_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The journal-head precondition and the decision callbacks of Resume.

// acked records what Resume reported through OnApplied and OnDecided.
type acked struct {
	applied int
	decided int
	seq     int64
	head    string
	err     error
	// headThen is the run's journal head when OnDecided was called.
	headThen int64
}

func (e *env) track(d *engine.Decisions, id string) *acked {
	a := &acked{}
	d.OnApplied = func() { a.applied++ }
	d.OnDecided = func(seq int64, head string, err error) {
		a.decided++
		a.seq, a.head, a.err = seq, head, err
		a.headThen, _, _ = e.db.JournalHead(context.Background(), id)
	}
	return a
}

// wantDecided checks that OnDecided named the run's latest event of typ
// whose payload has reason, and that OnApplied was called n times.
func (e *env) wantDecided(t *testing.T, a *acked, id, typ, reason string, n int) {
	t.Helper()
	ev, ok, err := e.db.LastEvent(context.Background(), id, typ)
	if err != nil || !ok {
		t.Fatalf("no %s event: %v", typ, err)
	}
	if reason != "" && !strings.Contains(ev.Payload, `"reason":"`+reason+`"`) {
		t.Fatalf("latest %s is not the decision's: %s", typ, ev.Payload)
	}
	if a.decided != 1 || a.seq != ev.Seq || a.head != ev.Hash || a.head == "" || a.err != nil {
		t.Errorf("OnDecided called %d times with (%d, %s), want once with the %s event (%d, %s)", a.decided, a.seq, a.head, typ, ev.Seq, ev.Hash)
	}
	if a.applied != n {
		t.Errorf("OnApplied called %d times, want %d", a.applied, n)
	}
}

func TestResumeExpectHead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a", "id: after, depends_on: [a]"), &ran)
	_, head, err := e.db.JournalHead(context.Background(), id)
	if err != nil || head == "" {
		t.Fatalf("head %q, %v", head, err)
	}
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))

	// A moved head refuses before the reconciliation writes anything.
	before := e.eventCount(t, id)
	d := engine.Decisions{Fail: []string{"a"}, ExpectHead: strings.Repeat("0", 64)}
	a := e.track(&d, id)
	_, err = eng.Resume(context.Background(), id, d)
	if !errors.Is(err, engine.ErrStaleHead) || errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), head) || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("message = %v", err)
	}
	if n := e.eventCount(t, id); n != before {
		t.Errorf("%d events appended", n-before)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running})
	if a.applied != 0 || a.decided != 0 {
		t.Errorf("callbacks: %+v", a)
	}

	// The head shown is current: the decision is applied.
	d = engine.Decisions{Fail: []string{"a"}, ExpectHead: head}
	a = e.track(&d, id)
	if _, err := eng.Resume(context.Background(), id, d); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed})
	e.wantDecided(t, a, id, "task.failed", "operator_fail", 1)
}

func TestResumeDecidedPerKind(t *testing.T) {
	t.Parallel()
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	interrupted := func(t *testing.T, e *env) string {
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, "id: a", "id: after, depends_on: [a]"), &ran)
		if _, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	t.Run("retry", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		id := interrupted(t, e)
		d := engine.Decisions{Retry: []string{"a"}}
		a := e.track(&d, id)
		if _, err := e.engine(ex).Resume(context.Background(), id, d); err != nil {
			t.Fatal(err)
		}
		// Later task.pending events of the orchestration come after it.
		evs := e.events(id, "a", "task.pending")
		if len(evs) == 0 || !strings.Contains(evs[len(evs)-1], "operator_retry") {
			t.Fatalf("events = %v", evs)
		}
		if a.decided != 1 || a.applied != 1 || a.seq == 0 || a.seq != a.headThen {
			t.Errorf("callbacks: %+v", a)
		}
	})
	t.Run("fail", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		id := interrupted(t, e)
		d := engine.Decisions{Fail: []string{"a"}, Reason: "gave up"}
		a := e.track(&d, id)
		if _, err := e.engine(ex).Resume(context.Background(), id, d); err != nil {
			t.Fatal(err)
		}
		e.wantDecided(t, a, id, "task.failed", "operator_fail", 1)
	})
	t.Run("approve", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		w, agent := e.humanReview(t)
		d := engine.Decisions{Approve: []string{"impl"}, Reason: "reads fine"}
		a := e.track(&d, w.id)
		if _, err := e.resume(t, agent, w.id, d); err != nil {
			t.Fatal(err)
		}
		e.wantDecided(t, a, w.id, "task.approved", "operator_approve", 1)
	})
	t.Run("accept-changes", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		w, agent := e.humanReview(t)
		writeIn(t, w.wt.Root, "src/a.go", "package src // formatter\n")
		d := engine.Decisions{Approve: []string{"impl"}, AcceptChanges: []string{"impl"}, Reason: "formatter ran"}
		a := e.track(&d, w.id)
		if _, err := e.resume(t, agent, w.id, d); err != nil {
			t.Fatal(err)
		}
		e.wantDecided(t, a, w.id, "task.approved", "operator_approve", 1)
	})
	t.Run("reject", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		w, agent := e.humanReview(t)
		d := engine.Decisions{Reject: []string{"impl"}}
		a := e.track(&d, w.id)
		if _, err := e.resume(t, agent, w.id, d); err != nil {
			t.Fatal(err)
		}
		e.wantDecided(t, a, w.id, "task.rejected", "operator_reject", 1)
	})
	t.Run("assumptions accepted", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		id, _, agent := e.waiting(t, nil)
		d := files(file("api", 1, "a1.1", "a1.2"))
		a := e.track(&d, id)
		if _, err := e.resume(t, agent, id, d); err != nil {
			t.Fatal(err)
		}
		e.wantDecided(t, a, id, "task.assumptions_accepted", "assumptions_accepted", 1)
	})
	t.Run("assumption rejected", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		id, _, agent := e.waiting(t, map[int]string{2: `{"verdict":"pass","result":{"attempt":2},"assumptions":[]}`})
		d := files(file("api", 1, "a1.1", "a1.2=Return 404"))
		a := e.track(&d, id)
		if _, err := e.resume(t, agent, id, d); err != nil {
			t.Fatal(err)
		}
		if a.decided != 1 || a.applied != 1 {
			t.Fatalf("callbacks: %+v", a)
		}
		// The decision's event, not a later task.pending of the task.
		evs, _ := e.db.Events(context.Background(), id)
		for _, ev := range evs {
			if ev.Seq == a.seq {
				if ev.Type != "task.pending" || !strings.Contains(ev.Payload, "assumption_rejected") || ev.Hash != a.head {
					t.Errorf("acknowledged event = %+v", ev)
				}
				return
			}
		}
		t.Errorf("no event %d", a.seq)
	})
	t.Run("budget raise", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		id := interrupted(t, e)
		runs := 5
		d := engine.Decisions{MaxAgentRuns: &runs}
		a := e.track(&d, id)
		if _, err := e.engine(ex).Resume(context.Background(), id, d); err != nil {
			t.Fatal(err)
		}
		e.wantDecided(t, a, id, "run.limits", "", 1)
	})
	t.Run("no decision", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, "id: a", "id: after, depends_on: [a]"), &ran)
		d := engine.Decisions{}
		a := e.track(&d, id)
		if _, err := e.engine(ex).Resume(context.Background(), id, d); err != nil {
			t.Fatal(err)
		}
		// After the reconciliation, with the head then.
		ev, _, _ := e.db.LastEvent(context.Background(), id, "task.interrupted")
		if a.decided != 1 || a.applied != 0 || a.seq != a.headThen || a.seq < ev.Seq {
			t.Errorf("callbacks: %+v, interruption at %d", a, ev.Seq)
		}
	})
}

// A refused decision calls neither callback; one refused after the
// reconciliation leaves the reconciliation's events.
func TestResumeRefusedAppliesNothing(t *testing.T) {
	t.Parallel()
	t.Run("does not fit", func(t *testing.T) {
		e := newEnv(t)
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, "id: a", "id: b"), &ran)
		d := engine.Decisions{Retry: []string{"b"}}
		a := e.track(&d, id)
		before := e.eventCount(t, id)
		_, err := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })).Resume(context.Background(), id, d)
		if !errors.Is(err, engine.ErrBadDecision) || a.applied != 0 || a.decided != 0 || e.eventCount(t, id) != before {
			t.Fatalf("err = %v, callbacks %+v", err, a)
		}
	})
	t.Run("after reconciliation", func(t *testing.T) {
		e := newEnv(t)
		id, dir, agent, _ := crashBesideAWait(t, e)
		late := func() { writeIn(t, dir, "late.go", "package a // written by the orphan\n") }
		e.store.onOpenAttempts.Store(&late)
		d := files(file("api", 1, "a1.1"))
		d.KillOrphans = true
		a := e.track(&d, id)
		_, err := e.resume(t, agent, id, d)
		if !errors.Is(err, engine.ErrBadDecision) || a.applied != 0 || a.decided != 0 {
			t.Fatalf("err = %v, callbacks %+v", err, a)
		}
		if len(e.events(id, "slow", "task.interrupted")) != 1 {
			t.Error("the reconciliation's event is missing")
		}
	})
}

// A decision whose transition fails after another was applied: OnApplied
// was called, OnDecided never is.
func TestResumeSecondDecisionFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a", "id: after, depends_on: [a]"), &ran)
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.store.set(func(tr runmodel.Transition) bool { return tr.TaskID == "a" && tr.Event == "task.failed" })
	defer e.store.set(nil)
	runs := 5
	d := engine.Decisions{MaxAgentRuns: &runs, Fail: []string{"a"}}
	a := e.track(&d, id)
	if _, err := eng.Resume(context.Background(), id, d); err == nil || errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("err = %v", err)
	}
	if a.applied != 1 || a.decided != 0 {
		t.Errorf("callbacks: %+v", a)
	}
	if _, ok, _ := e.db.LastEvent(context.Background(), id, "run.limits"); !ok {
		t.Error("the first decision was not applied")
	}
}

// The decision's event is read only to acknowledge it: without OnDecided
// it is not read, and a failure to read or recognise it never stops a
// resume whose decision is committed. OnDecided then says so, and names
// no event.
func TestResumeDecisionEventUnnamed(t *testing.T) {
	t.Parallel()
	stale := func(ev runmodel.EventRecord, ok bool, err error) (runmodel.EventRecord, bool, error) {
		ev.Seq = 1 // older than anything this resume wrote
		return ev, ok, err
	}
	for name, answer := range map[string]func(runmodel.EventRecord, bool, error) (runmodel.EventRecord, bool, error){
		"read fails": func(runmodel.EventRecord, bool, error) (runmodel.EventRecord, bool, error) {
			return runmodel.EventRecord{}, false, errors.New("disk I/O error")
		},
		"not found": func(runmodel.EventRecord, bool, error) (runmodel.EventRecord, bool, error) {
			return runmodel.EventRecord{}, false, nil
		},
		"an older event": stale,
		"another task's": func(ev runmodel.EventRecord, ok bool, err error) (runmodel.EventRecord, bool, error) {
			ev.TaskID = "after"
			return ev, ok, err
		},
		"not asked": nil,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			var ran atomic.Int32
			id := crash(t, e, wf(t, 1, "id: a", "id: after, depends_on: [a]"), &ran)
			eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))
			if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err != nil {
				t.Fatal(err)
			}
			d := engine.Decisions{Retry: []string{"a"}}
			var a *acked
			if answer != nil {
				a = e.track(&d, id)
				e.store.lastEvent.Store(&answer)
				defer e.store.lastEvent.Store(nil)
			}
			e.store.lastEvents.Store(0)
			res, err := eng.Resume(context.Background(), id, d)
			if err != nil {
				t.Fatalf("resume: %v", err)
			}
			if res.Status != runmodel.RunSucceeded {
				t.Errorf("run %s, want it to go on and succeed", res.Status)
			}
			if _, ok, _ := e.db.LastEvent(context.Background(), id, "task.pending"); !ok {
				t.Error("the retry was not applied")
			}
			if answer == nil {
				if n := e.store.lastEvents.Load(); n != 0 {
					t.Errorf("LastEvent read %d times without OnDecided", n)
				}
				return
			}
			if a.applied != 1 || a.decided != 1 || a.err == nil || a.seq != 0 || a.head != "" {
				t.Errorf("callbacks: %+v", a)
			}
		})
	}
}
