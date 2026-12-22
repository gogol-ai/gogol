package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/notify"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// notifyRecord is what the test's notification command appends per call.
const notifyRecord = `printf '%s|%s|%s|%s|%s|%s|%s\n' "$GOGOL_SUBJECT" "$GOGOL_TASK_ID" "$GOGOL_STATE" "$GOGOL_PREVIOUS_STATE" "$GOGOL_REASON" "$GOGOL_WORKFLOW" "$GOGOL_RUN_ID" >> `

// notifyWorkflow is a workflow of shell tasks with execution.notify; each
// task is the inside of a flow mapping.
func notifyWorkflow(t *testing.T, spec string, tasks ...string) *workflow.Workflow {
	t.Helper()
	y := "version: v1\nname: n\nexecution:\n  notify:\n" + spec + "tasks:\n"
	for _, task := range tasks {
		y += "  - {executor: shell, " + task + "}\n"
	}
	w, err := workflowfile.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func notifyCommand(file string) string {
	b, _ := json.Marshal(notifyRecord + "'" + file + "'")
	return "    command: " + string(b) + "\n"
}

func notified(t *testing.T, file string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// notifyEvents are the run's notification events, by type.
func notifyEvents(t *testing.T, e *env, runID string) (started, finished []map[string]any) {
	t.Helper()
	evs, err := e.db.Events(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		var p map[string]any
		_ = json.Unmarshal([]byte(ev.Payload), &p)
		switch ev.Type {
		case runmodel.EventNotifyStarted:
			started = append(started, p)
		case runmodel.EventNotifyFinished:
			finished = append(finished, p)
		}
	}
	return started, finished
}

func shellEngine(store engine.Store, stateDir string) *engine.Engine {
	return newEngine(store, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, stateDir, nil)
}

// "Notified transitions", "What the command is given".
func TestNotifyTransitions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	out := filepath.Join(t.TempDir(), "notified")
	w := notifyWorkflow(t, notifyCommand(out),
		"id: a, command: 'true'", "id: b, command: 'exit 3'", "id: c, command: 'true', depends_on: [b]")
	id := engine.NewRunID(time.Now())
	res, err := shellEngine(e.db, e.stateDir).Run(context.Background(), id, w, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != runmodel.RunFailed {
		t.Fatalf("status = %s", res.Status)
	}
	got := notified(t, out)
	want := []string{
		"task|a|succeeded|running||n|" + id,
		"task|b|failed|running|failed (exit 3)|n|" + id,
		"run||failed|running|failed: b; blocked: c|n|" + id,
	}
	// a and b run one after the other (max_parallel 1) in the order given.
	if !slices.Equal(got, want) {
		t.Fatalf("notified:\n%q\nwant:\n%q", got, want)
	}
	started, finished := notifyEvents(t, e, id)
	if len(started) != 3 || len(finished) != 3 {
		t.Fatalf("events: %d started, %d finished", len(started), len(finished))
	}
	for i, f := range finished {
		if f["result"] != notify.ResultOK || f["event"] != started[i]["event"] {
			t.Errorf("finished[%d] = %v (started %v)", i, f, started[i])
		}
		if _, err := os.Stat(filepath.Join(e.stateDir, f["stdout"].(string))); err != nil {
			t.Errorf("log of notification %d: %v", i, err)
		}
	}
	if started[2]["subject"] != workflow.NotifyRun || started[0]["task"] != "a" {
		t.Errorf("started = %v", started)
	}
}

// "A notification decides nothing".
func TestNotifyDoesNotBlockOrChangeRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := notifyWorkflow(t, "    command: sleep 30\n    on: [task.succeeded]\n    timeout: 1s\n",
		// b outlasts the start of a's notification, which therefore ends at
		// its own timeout, not at the drain budget's end.
		"id: a, command: 'true'", "id: b, command: 'sleep 0.5', depends_on: [a]")
	id := engine.NewRunID(time.Now())
	start := time.Now()
	res, err := shellEngine(e.db, e.stateDir).Run(context.Background(), id, w, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status = %s", res.Status)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("the run waited %s for its notifications", d)
	}
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// b started while a's notification was still running: it ended at its
	// timeout, after b's start.
	var bStarted, aNotified time.Time
	var aSeq float64
	for _, ev := range evs {
		var p map[string]any
		_ = json.Unmarshal([]byte(ev.Payload), &p)
		switch {
		case ev.TaskID == "b" && p["to"] == string(runmodel.Running):
			bStarted = ev.At
		case ev.TaskID == "a" && p["to"] == string(runmodel.Succeeded):
			aSeq = float64(ev.Seq)
		case ev.Type == runmodel.EventNotifyFinished && p["event"] == aSeq:
			aNotified = ev.At
			if p["result"] != notify.ResultTimeout {
				t.Errorf("result = %v, want timeout", p["result"])
			}
		}
	}
	if bStarted.IsZero() || aNotified.IsZero() || !bStarted.Before(aNotified) {
		t.Fatalf("b started %v, a's notification ended %v", bStarted, aNotified)
	}

	// A command that fails changes nothing either.
	w = notifyWorkflow(t, "    command: exit 7\n", "id: a, command: 'true'")
	id = engine.NewRunID(time.Now())
	res, err = shellEngine(e.db, e.stateDir).Run(context.Background(), id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("status = %s, err = %v", res.Status, err)
	}
	_, finished := notifyEvents(t, e, id)
	if len(finished) != 2 || finished[0]["result"] != notify.ResultFailed || finished[0]["exit_code"] != float64(7) {
		t.Fatalf("finished = %v", finished)
	}
}

// "Notified once".
func TestNotifyNotRepeatedOnResume(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	out := filepath.Join(t.TempDir(), "notified")
	marker := filepath.Join(t.TempDir(), "marker")
	w := notifyWorkflow(t, notifyCommand(out), "id: a, command: \"test -f '"+marker+"'\"")
	id := engine.NewRunID(time.Now())
	eng := shellEngine(e.db, e.stateDir)
	if res, err := eng.Run(context.Background(), id, w, t.TempDir()); err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v %v", res, err)
	}
	if n := len(notified(t, out)); n != 2 {
		t.Fatalf("%d notifications after the run, want 2", n)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	got := notified(t, out)
	want := []string{"task|a|failed", "run||failed", "task|a|succeeded", "run||succeeded"}
	if len(got) != len(want) {
		t.Fatalf("notified:\n%s", strings.Join(got, "\n"))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]+"|") {
			t.Errorf("notification %d = %q, want %q...", i, got[i], want[i])
		}
	}
}

// dropNotify fails the journaling of selected notification events, leaving
// the journal as a process that died at that point would.
type dropNotify struct {
	engine.Store
	drop func(typ string, detail map[string]any) bool
}

func (d *dropNotify) AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error {
	if d.drop != nil && d.drop(typ, detail) {
		return errors.New("injected storage failure")
	}
	return d.Store.AppendRunEvent(ctx, runID, typ, detail, at)
}

// "Notified once", "Catching up".
func TestNotifyAfterLostRecords(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	out := filepath.Join(t.TempDir(), "notified")
	marker := filepath.Join(t.TempDir(), "marker")
	w := notifyWorkflow(t, notifyCommand(out)+"    on: [task.failed, run.failed, run.succeeded]\n    timeout: 1s\n",
		"id: a, command: \"test -f '"+marker+"'\"")
	// The task's notification runs and its result is lost (as if gogol
	// died while it ran); the run's start is never journaled, however often
	// it is tried, until the drain budget (the 1s timeout) is spent.
	store := &dropNotify{Store: e.db, drop: func(typ string, d map[string]any) bool {
		return (typ == runmodel.EventNotifyFinished && d["result"] != notify.ResultUnknown) ||
			(typ == runmodel.EventNotifyStarted && d["subject"] == workflow.NotifyRun)
	}}
	id := engine.NewRunID(time.Now())
	if res, err := shellEngine(store, e.stateDir).Run(context.Background(), id, w, t.TempDir()); err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v %v", res, err)
	}
	if got := notified(t, out); len(got) != 1 || !strings.HasPrefix(got[0], "task|a|failed|") {
		t.Fatalf("notified after the run: %q", got)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := shellEngine(e.db, e.stateDir).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	got := notified(t, out)
	want := []string{"task|a|failed", "run||failed", "run||succeeded"}
	if len(got) != len(want) {
		t.Fatalf("notified:\n%s", strings.Join(got, "\n"))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]+"|") {
			t.Errorf("notification %d = %q, want %q...", i, got[i], want[i])
		}
	}
	started, finished := notifyEvents(t, e, id)
	if len(started) != 3 || len(finished) != 3 {
		t.Fatalf("events: %v / %v", started, finished)
	}
	if finished[0]["result"] != notify.ResultUnknown || finished[0]["event"] != started[0]["event"] {
		t.Errorf("the lost result is not closed as unknown: %v", finished[0])
	}
}

// "Drain budget". What is left when the run's command is
// done gets one timeout in all; what did not start is notified by the next
// resume, and nothing is notified twice.
func TestNotifyDrainBudget(t *testing.T) {
	t.Parallel()
	t.Run("journal", func(t *testing.T) { testNotifyDrainBudget(t, false) })
	// The budget ends while a start is being journaled: the start is given
	// back (not_run) and the resume notifies the change. A busy machine
	// does this at random; a slow write of a start does it always.
	t.Run("start given back", func(t *testing.T) { testNotifyDrainBudget(t, true) })
}

// slowStartDelay is how long slowStart holds the start it delays. The
// start is journaled within the budget (one notification timeout, 1s in
// testNotifyDrainBudget) after the run's command is done, or shortly before
// it is done; held this long, its write still goes on when the budget ends,
// and ends well within the journal's grace after the budget.
const slowStartDelay = 2500 * time.Millisecond

// slowStart makes the first start of a notification journaled once the run
// has ended take longer than the drain budget. The run's command is done
// then, or about to be: its budget ends while the start is written. That
// start must come within the budget: with notification commands that run
// until their timeout, one started after the run's command was done would
// be stopped by the budget, and no start would follow it, so the test
// uses commands that return at once.
type slowStart struct {
	engine.Store
	delay time.Duration
	done  atomic.Bool
}

func (s *slowStart) AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error {
	if typ == runmodel.EventNotifyStarted && !s.done.Load() {
		evs, err := s.Store.Events(ctx, runID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(evs, func(ev runmodel.EventRecord) bool { return ev.Type == "run.failed" }) {
			s.done.Store(true)
			time.Sleep(s.delay)
		}
	}
	return s.Store.AppendRunEvent(ctx, runID, typ, detail, at)
}

// runFailedAt returns when the run's failure was journaled.
func runFailedAt(t *testing.T, e *env, runID string) time.Time {
	t.Helper()
	evs, err := e.db.Events(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(evs, func(ev runmodel.EventRecord) bool { return ev.Type == "run.failed" })
	if i < 0 {
		t.Fatal("no run.failed event")
	}
	return evs[i].At
}

func testNotifyDrainBudget(t *testing.T, slow bool) {
	e := newEnv(t)
	var store engine.Store = e.db
	fast := filepath.Join(t.TempDir(), "fast")
	if slow {
		store = &slowStart{Store: e.db, delay: slowStartDelay}
		if err := os.WriteFile(fast, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(t.TempDir(), "marker")
	tasks := []string{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		tasks = append(tasks, "id: "+id+", command: 'true'")
	}
	tasks = append(tasks, "id: last, command: \"test -f '"+marker+"'\"")
	w := notifyWorkflow(t, "    command: \"test -f '"+fast+"' || sleep 30\"\n    timeout: 1s\n", tasks...)
	id := engine.NewRunID(time.Now())
	res, err := shellEngine(store, e.stateDir).Run(context.Background(), id, w, t.TempDir())
	returned := time.Now()
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v %v", res, err)
	}
	// Ten notifications of a second each would take ten seconds. The time is
	// counted from the end of the run, not from its start: the budget does
	// not bound the tasks, and on a busy machine they take seconds.
	if d := returned.Sub(runFailedAt(t, e, id)); d > 6*time.Second {
		t.Fatalf("the notifications left took %s after the run ended", d)
	}
	started, finished := notifyEvents(t, e, id)
	if len(started) == 0 || len(started) >= 10 || len(finished) != len(started) {
		t.Fatalf("after the run: %d started, %d finished", len(started), len(finished))
	}

	if err := os.WriteFile(fast, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := shellEngine(e.db, e.stateDir).Resume(context.Background(), id, engine.Decisions{Retry: []string{"last"}}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	// Every change on the list was delivered exactly once: started, not
	// counting the starts given back (closed as not_run), which ran nothing.
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	want := map[float64]int{}
	for _, ev := range evs {
		var p map[string]any
		_ = json.Unmarshal([]byte(ev.Payload), &p)
		to, _ := p["to"].(string)
		if (ev.TaskID != "" && slices.Contains(workflow.NotifyDefault, to)) ||
			ev.Type == "run.failed" || ev.Type == "run.succeeded" {
			want[float64(ev.Seq)] = 0
		}
	}
	started, finished = notifyEvents(t, e, id)
	for _, s := range started {
		seq := s["event"].(float64)
		if _, ok := want[seq]; !ok {
			t.Errorf("notified event %v is not a change on the list", seq)
		}
		want[seq]++
	}
	givenBack := 0
	for _, f := range finished {
		if f["result"] == notify.ResultNotRun {
			want[f["event"].(float64)]--
			givenBack++
		}
	}
	for seq, n := range want {
		if n != 1 {
			t.Errorf("event %v delivered %d times", seq, n)
		}
	}
	if slow && givenBack == 0 {
		t.Errorf("no start was given back")
	}
	if len(finished) != len(started) {
		t.Errorf("%d started, %d finished", len(started), len(finished))
	}
}

// "Notified once" — a start that cannot be journaled is
// tried again, not dropped.
func TestNotifyStartWriteRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	out := filepath.Join(t.TempDir(), "notified")
	var failures int
	store := &dropNotify{Store: e.db, drop: func(typ string, _ map[string]any) bool {
		if typ == runmodel.EventNotifyStarted && failures < 3 {
			failures++
			return true
		}
		return false
	}}
	w := notifyWorkflow(t, notifyCommand(out), "id: a, command: 'true'")
	id := engine.NewRunID(time.Now())
	if res, err := shellEngine(store, e.stateDir).Run(context.Background(), id, w, t.TempDir()); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v %v", res, err)
	}
	got := notified(t, out)
	if len(got) != 2 || !strings.HasPrefix(got[0], "task|a|succeeded|") || !strings.HasPrefix(got[1], "run||succeeded|") {
		t.Fatalf("notified: %q", got)
	}
	if started, _ := notifyEvents(t, e, id); len(started) != 2 {
		t.Fatalf("%d starts journaled", len(started))
	}
}

// "Replay" — a replayed run runs no notification.
func TestNotifyNotInReplay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	out := filepath.Join(t.TempDir(), "notified")
	w := notifyWorkflow(t, notifyCommand(out), "id: a, command: 'true'")
	id := engine.NewRunID(time.Now())
	res, err := shellEngine(e.db, e.stateDir).RunReplay(context.Background(), id, w, t.TempDir(), nil, runmodel.WorkflowSource{}, marker)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("replay: %+v %v", res, err)
	}
	if got := notified(t, out); got != nil {
		t.Fatalf("a replay notified: %q", got)
	}
	if started, finished := notifyEvents(t, e, id); len(started)+len(finished) > 0 {
		t.Fatalf("notification events in a replay: %v %v", started, finished)
	}
	// A replayed run cannot be resumed, so no resume notifies it either.
	if _, err := shellEngine(e.db, e.stateDir).Resume(context.Background(), id, engine.Decisions{}); !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("resume of a replayed run: %v", err)
	}
	if got := notified(t, out); got != nil {
		t.Fatalf("a resume of a replay notified: %q", got)
	}
	if started, finished := notifyEvents(t, e, id); len(started)+len(finished) > 0 {
		t.Fatalf("notification events after a resume of a replay: %v %v", started, finished)
	}
}

// hangStore makes selected notification writes wait until their context
// ends, as a store that hangs would.
type hangStore struct {
	engine.Store
	hang  func(typ string) bool
	delay time.Duration // > 0: wait this long, then write
	// ended, when set, is closed once the run's status is set to
	// RunFailed, and a delayed write waits for it before its delay.
	ended     chan struct{}
	closeOnce sync.Once
}

func (h *hangStore) AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error {
	if h.hang(typ) {
		if h.delay == 0 {
			<-ctx.Done()
			return ctx.Err()
		}
		if h.ended != nil {
			<-h.ended
		}
		time.Sleep(h.delay)
	}
	return h.Store.AppendRunEvent(ctx, runID, typ, detail, at)
}

func (h *hangStore) SetRunStatus(ctx context.Context, runID string, status runmodel.RunStatus, at time.Time) error {
	err := h.Store.SetRunStatus(ctx, runID, status, at)
	if h.ended != nil && status == runmodel.RunFailed {
		h.closeOnce.Do(func() { close(h.ended) })
	}
	return err
}

// "Drain budget" — a journal that hangs holds the run's
// command for the budget and the journal's grace, no longer.
func TestNotifyHangingJournalBounded(t *testing.T) {
	defer engine.SetNotifyJournalGrace(engine.SetNotifyJournalGrace(time.Second))
	e := newEnv(t)
	store := &hangStore{Store: e.db, hang: func(typ string) bool { return typ == runmodel.EventNotifyStarted }}
	w := notifyWorkflow(t, "    command: 'true'\n    timeout: 1s\n", "id: a, command: 'true'")
	id := engine.NewRunID(time.Now())
	start := time.Now()
	res, err := shellEngine(store, e.stateDir).Run(context.Background(), id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v %v", res, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the run's command took %s with a hanging journal", d)
	}
	if started, _ := notifyEvents(t, e, id); len(started) != 0 {
		t.Fatalf("starts journaled: %v", started)
	}
}

// "Notified once" — a start journaled after the budget
// ended runs nothing and is given back; the resume notifies the change.
func TestNotifyStartAfterBudgetGivenBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	out := filepath.Join(t.TempDir(), "notified")
	marker := filepath.Join(t.TempDir(), "marker")
	w := notifyWorkflow(t, notifyCommand(out)+"    on: [task.succeeded]\n    timeout: 1s\n",
		"id: a, command: 'true'", "id: b, command: \"test -f '"+marker+"'\"")
	// A start is journaled only after the run has ended, and takes longer
	// than the whole budget. Without waiting for the end, a start taken
	// while task b still runs could finish before the budget began, and its
	// command would rightly run.
	slow := &hangStore{Store: e.db, delay: 3 * time.Second, ended: make(chan struct{}),
		hang: func(typ string) bool { return typ == runmodel.EventNotifyStarted }}
	id := engine.NewRunID(time.Now())
	if res, err := shellEngine(slow, e.stateDir).Run(context.Background(), id, w, t.TempDir()); err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v %v", res, err)
	}
	if got := notified(t, out); got != nil {
		t.Fatalf("a command ran after the budget: %q", got)
	}
	started, finished := notifyEvents(t, e, id)
	if len(started) != 1 || len(finished) != 1 || finished[0]["result"] != notify.ResultNotRun {
		t.Fatalf("after the run: %v / %v", started, finished)
	}

	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := shellEngine(e.db, e.stateDir).Resume(context.Background(), id, engine.Decisions{Retry: []string{"b"}}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	got := notified(t, out)
	if len(got) != 2 || !strings.HasPrefix(got[0], "task|a|succeeded|") || !strings.HasPrefix(got[1], "task|b|succeeded|") {
		t.Fatalf("notified: %q", got)
	}
	started, finished = notifyEvents(t, e, id)
	if len(started) != 3 || finished[1]["result"] != notify.ResultOK || finished[1]["event"] != started[0]["event"] {
		t.Fatalf("after the resume: %v / %v", started, finished)
	}
}
