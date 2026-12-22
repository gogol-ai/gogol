//go:build unix

package telemetry

import (
	"bytes"
	"encoding/json"
	"flag"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var t0 = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

// at is t0 plus m minutes.
func at(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }

func ptr[T any](v T) *T { return &v }

func mustEncode(t *testing.T, tr *Trace) []byte {
	t.Helper()
	doc, err := Encode(tr)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return doc
}

// fixture builds a gathered run by hand: the records and the journal as the
// store would return them.
type fixture struct {
	r   *Run
	seq int64
	ids int64
}

func newFixture(status runmodel.RunStatus, tasks ...workflow.Task) *fixture {
	f := &fixture{r: &Run{
		Record:   runmodel.RunRecord{ID: "20261216-100000-abcdef", Name: "fx", Status: status, SHA256: "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e", CreatedAt: t0},
		Workflow: workflow.Workflow{Name: "fx", Tasks: tasks},
		Tasks:    map[string]runmodel.TaskRecord{}, Attempts: map[string][]runmodel.AttemptRecord{}, Checks: map[int64][]runmodel.CheckRecord{},
	}}
	for _, t := range tasks {
		f.state(t.ID, runmodel.Pending)
	}
	f.event("", "run.created", t0, `{}`)
	return f
}

func shell(id string) workflow.Task { return workflow.Task{ID: id, Executor: workflow.ExecutorShell} }

func agent(id, runner, model string) workflow.Task {
	return workflow.Task{ID: id, Executor: workflow.ExecutorAgent,
		Config: map[string]string{workflow.ConfigRunner: runner, workflow.ConfigModel: model}}
}

func (f *fixture) event(task, typ string, when time.Time, payload string) {
	f.raw(task, typ, when.Format(time.RFC3339Nano), payload)
}

// raw appends a journal entry with its time as stored text.
func (f *fixture) raw(task, typ, when, payload string) {
	f.seq++
	e := journal.Entry{Seq: f.seq, RunID: f.r.Record.ID, Type: typ, At: when, Payload: []byte(payload)}
	if task != "" {
		e.TaskID = &task
	}
	f.r.Events = append(f.r.Events, e)
}

func (f *fixture) state(task string, st runmodel.TaskState) {
	rec := f.r.Tasks[task]
	rec.RunID, rec.TaskID, rec.State = f.r.Record.ID, task, st
	f.r.Tasks[task] = rec
}

// attempt stores an attempt with the events the engine records with it:
// its start, and the transition that ends it (after its review).
func (f *fixture) attempt(task string, a runmodel.AttemptRecord) {
	f.ids++
	a.ID = f.ids
	f.r.Attempts[task] = append(f.r.Attempts[task], a)
	rec := f.r.Tasks[task]
	rec.Attempts = len(f.r.Attempts[task])
	f.r.Tasks[task] = rec
	f.event(task, "task.running", a.StartedAt, `{"attempt":`+itoa(a.N)+`}`)
	if a.FinishedAt != nil {
		end := *a.FinishedAt
		if a.Review != nil && a.Review.FinishedAt.After(end) {
			end = a.Review.FinishedAt
		}
		f.event(task, "task.attempt_finished", end, `{"attempt":`+itoa(a.N)+`}`)
	}
}

func itoa(n int) string { return string(rune('0' + n%10)) }

func finished(n int, start, end time.Time, out executor.Outcome) runmodel.AttemptRecord {
	return runmodel.AttemptRecord{N: n, StartedAt: start, FinishedAt: ptr(end), Outcome: out, Iteration: 1}
}

// build builds the trace with the chain verified or broken.
func (f *fixture) build(verified bool) *Trace {
	if verified {
		f.r.Chain = journal.Report{Total: len(f.r.Events), Chained: len(f.r.Events), Head: strings.Repeat("ab", 32)}
	} else {
		f.r.Chain = journal.Report{Total: len(f.r.Events), Break: &journal.Break{Seq: 2, Type: "task.running", Detail: "hash differs"}}
	}
	return Build(f.r, "test")
}

// find returns the span named name of task and number n.
func find(t *testing.T, tr *Trace, name, task string, n int) *span {
	t.Helper()
	for _, s := range tr.Spans {
		if s.name == name && s.task == task && s.n == n {
			return s
		}
	}
	t.Fatalf("no span %s %q %d among %d", name, task, n, len(tr.Spans))
	return nil
}

func has(tr *Trace, name, task string) bool {
	for _, s := range tr.Spans {
		if s.name == name && s.task == task {
			return true
		}
	}
	return false
}

func val(s *span, key string) (any, bool) {
	for _, a := range s.attrs {
		if a.key == key {
			return a.val, true
		}
	}
	return nil, false
}

func wantAttr(t *testing.T, s *span, key string, want any) {
	t.Helper()
	if v, ok := val(s, key); !ok || v != want {
		t.Errorf("%s %s: %s = %v (%T, set %v), want %v (%T)", s.name, s.task, key, v, v, ok, want, want)
	}
}

func noAttr(t *testing.T, s *span, key string) {
	t.Helper()
	if v, ok := val(s, key); ok {
		t.Errorf("%s %s: %s = %v, want none", s.name, s.task, key, v)
	}
}

// checkInvariants checks what every trace holds (spec: Time invariants):
// each span starts no later than it ends and within its parent, every
// event lies in its span, every time is one stored in the run, and when the
// chain verified nothing is later than the latest event time.
func checkInvariants(t *testing.T, r *Run, tr *Trace) {
	t.Helper()
	stored := map[time.Time]bool{r.Record.CreatedAt: true}
	var latest time.Time
	for _, e := range r.Events {
		if when, err := time.Parse(time.RFC3339Nano, e.At); err == nil {
			stored[when] = true
			if when.After(latest) {
				latest = when
			}
		}
	}
	for _, atts := range r.Attempts {
		for _, a := range atts {
			stored[a.StartedAt] = true
			if a.FinishedAt != nil {
				stored[*a.FinishedAt] = true
			}
			if a.Review != nil {
				stored[a.Review.StartedAt], stored[a.Review.FinishedAt] = true, true
			}
		}
	}
	byID := map[string]*span{}
	for _, s := range tr.Spans {
		byID[s.id] = s
	}
	for _, s := range tr.Spans {
		if s.end.Before(s.start) {
			t.Errorf("%s %s ends before it starts", s.name, s.task)
		}
		if !stored[s.start] || !stored[s.end] {
			t.Errorf("%s %s has a time not stored in the run: %v %v", s.name, s.task, s.start, s.end)
		}
		if p := byID[s.parent]; s.parent != "" && (p == nil || s.start.Before(p.start) || s.end.After(p.end)) {
			t.Errorf("%s %s is not within its parent %v", s.name, s.task, p)
		}
		for _, e := range s.events {
			if e.at.Before(s.start) || e.at.After(s.end) || !stored[e.at] {
				t.Errorf("event %s of %s %s at %v outside [%v, %v] or not stored", e.name, s.name, s.task, e.at, s.start, s.end)
			}
		}
		if r.Chain.Break == nil && s.end.After(latest) {
			t.Errorf("%s %s ends at %v, after the latest event %v", s.name, s.task, s.end, latest)
		}
	}
	if len(tr.Spans) == 0 || tr.Spans[0].name != "gogol.run" || tr.Spans[0].parent != "" {
		t.Errorf("the first span is not the run's root")
	}
}

// lifecycle is a run with most kinds of span: a retried task, an approval
// an hour after its attempt, a review ending after its attempt, a task with
// only a running attempt, a blocked task, a review recorded by recovery,
// a lane merge, a lane conflict and an open lane intent.
func lifecycle() *fixture {
	f := newFixture(runmodel.RunFailed, shell("retried"), agent("approved", "claude", "opus"), agent("reviewed", "claude", ""),
		shell("running"), shell("blocked"), agent("recovered", "codex", ""), shell("merged"), shell("conflicted"), shell("open"))
	a := finished(1, at(1), at(2), executor.OutcomeFailed)
	a.ErrorClass, a.ExitCode = executor.ClassTransient, ptr(1)
	f.attempt("retried", a)
	f.attempt("retried", finished(2, at(3), at(4), executor.OutcomeSucceeded))
	f.state("retried", runmodel.Succeeded)

	a = finished(1, at(5), at(10), executor.OutcomeSucceeded)
	a.Verdict, a.WaitCause = runmodel.VerdictHuman, runmodel.WaitAgent
	f.attempt("approved", a)
	f.event("approved", "task.approved", at(70), `{"from":"needs_human","to":"succeeded","reason":"operator_approve","overrides_verdict":"human","operator_reason":"MARKER-reason"}`)
	f.state("approved", runmodel.Succeeded)

	a = finished(1, at(11), at(12), executor.OutcomeSucceeded)
	a.Verdict = runmodel.VerdictPass
	a.Review = &runmodel.ReviewRecord{Runner: "codex", Model: "gpt", Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictFail,
		Reason: "MARKER-review", StartedAt: at(12), FinishedAt: at(15)}
	f.attempt("reviewed", a)
	f.state("reviewed", runmodel.Failed)

	f.attempt("running", runmodel.AttemptRecord{N: 1, StartedAt: at(16), Outcome: ""})
	f.state("running", runmodel.Running)
	f.state("blocked", runmodel.Blocked)

	a = finished(1, at(17), at(18), executor.OutcomeSucceeded)
	a.Review = &runmodel.ReviewRecord{Runner: "codex", StartedAt: at(18)}
	f.attempt("recovered", a)
	f.state("recovered", runmodel.NeedsHuman)

	f.attempt("merged", finished(1, at(19), at(20), executor.OutcomeSucceeded))
	f.event("merged", "lane.ready", at(20), `{"generation":1}`)
	f.event("merged", "lane.merge_intent", at(21), `{"generation":1,"candidate":"c0ffee0000000000000000000000000000000000"}`)
	f.event("merged", "lane.merged", at(22), `{"generation":1,"candidate":"c0ffee0000000000000000000000000000000000","tree_sha256":"7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e"}`)
	f.state("merged", runmodel.Succeeded)

	a = finished(1, at(23), at(24), executor.OutcomeSucceeded)
	f.attempt("conflicted", a)
	f.event("conflicted", "lane.ready", at(24), `{"generation":1}`)
	f.event("conflicted", "lane.conflict", at(25), `{"generation":1,"reason":"conflict","paths":[{"path":"MARKER-path"}]}`)
	f.r.Attempts["conflicted"][0].ErrorClass = executor.ClassMergeConflict
	f.state("conflicted", runmodel.Failed)

	f.attempt("open", finished(1, at(26), at(27), executor.OutcomeSucceeded))
	f.event("open", "lane.ready", at(27), `{"generation":1}`)
	f.event("open", "lane.merge_intent", at(28), `{"generation":1}`)
	f.state("open", runmodel.Running)
	f.event("", "run.halted", at(29), `{"reason":"merge_conflict","task":"conflicted"}`)
	return f
}

func TestSpansOfALifecycle(t *testing.T) {
	f := lifecycle()
	tr := f.build(true)
	checkInvariants(t, f.r, tr)

	if a1, a2 := find(t, tr, "gogol.attempt", "retried", 1), find(t, tr, "gogol.attempt", "retried", 2); a1.parent != a2.parent ||
		a1.parent != find(t, tr, "gogol.task", "retried", 0).id {
		t.Errorf("retried attempts are not under their task")
	}
	ap := find(t, tr, "gogol.task", "approved", 0)
	if !ap.start.Equal(at(5)) || !ap.end.Equal(at(70)) || len(ap.events) != 1 || ap.events[0].name != "gogol.task.approved" {
		t.Errorf("approval: task span %v-%v events %+v", ap.start, ap.end, ap.events)
	}
	if rv := find(t, tr, "gogol.attempt", "reviewed", 1); !rv.end.Equal(at(15)) {
		t.Errorf("attempt with a later review ends at %v", rv.end)
	}
	if find(t, tr, "gogol.review", "reviewed", 1).parent != find(t, tr, "gogol.attempt", "reviewed", 1).id {
		t.Errorf("review is not under its attempt")
	}
	for _, task := range []string{"running", "blocked"} {
		if has(tr, "gogol.task", task) || has(tr, "gogol.attempt", task) {
			t.Errorf("task %s has a span", task)
		}
	}
	if has(tr, "gogol.review", "recovered") {
		t.Errorf("a review recorded by recovery has a span")
	}
	run := tr.Spans[0]
	wantAttr(t, run, "gogol.tasks.running", int64(2))
	wantAttr(t, run, "gogol.tasks.blocked", int64(1))
	noAttr(t, run, "gogol.export.skipped")

	m := find(t, tr, "gogol.lane.merge", "merged", 1)
	if !m.start.Equal(at(20)) || !m.end.Equal(at(22)) || m.status != statusOK || len(m.events) != 1 || m.events[0].name != "gogol.lane.merge_intent" {
		t.Errorf("lane merge: %v-%v status %d events %+v", m.start, m.end, m.status, m.events)
	}
	wantAttr(t, m, "gogol.lane.result", "merged")
	wantAttr(t, m, "gogol.commit", "c0ffee0000000000000000000000000000000000")
	c := find(t, tr, "gogol.lane.merge", "conflicted", 1)
	if c.status != statusError || c.message != "merge_conflict" {
		t.Errorf("lane conflict: %d %q", c.status, c.message)
	}
	wantAttr(t, c, "error.type", "merge_conflict")
	if has(tr, "gogol.lane.merge", "open") {
		t.Errorf("an open merge intent has a span")
	}
	if o := find(t, tr, "gogol.task", "open", 0); o.end.After(at(29)) {
		t.Errorf("task with an open intent ends at %v", o.end)
	}
	// Pre-order: run, then tasks in workflow order, each followed by its
	// attempts (each followed by its review) and lanes.
	var order []string
	for _, s := range tr.Spans {
		order = append(order, strings.TrimPrefix(s.name, "gogol.")+":"+s.task)
	}
	want := "run: task:retried attempt:retried attempt:retried task:approved attempt:approved task:reviewed attempt:reviewed review:reviewed " +
		"task:recovered attempt:recovered task:merged attempt:merged lane.merge:merged task:conflicted attempt:conflicted lane.merge:conflicted task:open attempt:open"
	if got := strings.Join(order, " "); got != want {
		t.Errorf("order:\n%s\nwant:\n%s", got, want)
	}
}

func TestSpanStatus(t *testing.T) {
	f := lifecycle()
	tr := f.build(true)
	a := find(t, tr, "gogol.attempt", "retried", 1)
	if a.status != statusError || a.message != "transient" {
		t.Errorf("failed attempt: %d %q", a.status, a.message)
	}
	wantAttr(t, a, "error.type", "transient")
	wantAttr(t, a, "gogol.error_class", "transient")
	if s := find(t, tr, "gogol.attempt", "retried", 2); s.status != statusOK {
		t.Errorf("succeeded attempt: %d", s.status)
	}
	if s := find(t, tr, "gogol.attempt", "approved", 1); s.status != statusUnset {
		t.Errorf("attempt waiting for a person: %d", s.status)
	}
	if s := find(t, tr, "gogol.review", "reviewed", 1); s.status != statusOK {
		t.Errorf("review with verdict fail: %d", s.status)
	} else {
		wantAttr(t, s, "gogol.verdict", "fail")
	}
	if s := find(t, tr, "gogol.task", "reviewed", 0); s.status != statusError {
		t.Errorf("failed task: %d", s.status)
	}
	if s := find(t, tr, "gogol.task", "recovered", 0); s.status != statusUnset {
		t.Errorf("needs_human task: %d", s.status)
	} else {
		wantAttr(t, s, "gogol.task.state", "needs_human")
	}
	if tr.Spans[0].status != statusError {
		t.Errorf("failed run: %d", tr.Spans[0].status)
	}

	// An exit without a class, a review that gave no verdict, and one
	// that could not run.
	g := newFixture(runmodel.RunNeedsHuman, shell("exit"), agent("rev", "claude", ""), agent("rev2", "claude", ""))
	g.attempt("exit", runmodel.AttemptRecord{N: 1, StartedAt: at(1), FinishedAt: ptr(at(2)), Outcome: executor.OutcomeFailed, ExitCode: ptr(3)})
	g.state("exit", runmodel.Failed)
	r := finished(1, at(3), at(4), executor.OutcomeSucceeded)
	r.Review = &runmodel.ReviewRecord{Runner: "claude", Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictMissing, StartedAt: at(4), FinishedAt: at(5)}
	g.attempt("rev", r)
	r = finished(1, at(6), at(7), executor.OutcomeSucceeded)
	r.Review = &runmodel.ReviewRecord{Runner: "claude", Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassFatal, StartedAt: at(7), FinishedAt: at(8)}
	g.attempt("rev2", r)
	g.state("rev", runmodel.NeedsHuman)
	tr = g.build(true)
	checkInvariants(t, g.r, tr)
	e := find(t, tr, "gogol.attempt", "exit", 1)
	if e.status != statusError || e.message != "failed" {
		t.Errorf("exit 3: %d %q", e.status, e.message)
	}
	wantAttr(t, e, "error.type", "failed")
	noAttr(t, e, "gogol.error_class")
	if s := find(t, tr, "gogol.task", "exit", 0); s.status != statusError || s.message != "failed" {
		t.Errorf("task of exit 3: %d %q", s.status, s.message)
	}
	if s := find(t, tr, "gogol.review", "rev", 1); s.status != statusError || s.message != "missing" {
		t.Errorf("review without a verdict: %d %q", s.status, s.message)
	}
	if s := find(t, tr, "gogol.review", "rev2", 1); s.status != statusError || s.message != "fatal" {
		t.Errorf("review that failed: %d %q", s.status, s.message)
	} else {
		wantAttr(t, s, "error.type", "fatal")
	}
	if tr.Spans[0].status != statusUnset {
		t.Errorf("needs_human run: %d", tr.Spans[0].status)
	}

	// A cancelled run with a cancelled attempt: nothing is an error.
	c := newFixture(runmodel.RunCancelled, shell("a"))
	c.attempt("a", finished(1, at(1), at(2), executor.OutcomeCancelled))
	c.state("a", runmodel.Cancelled)
	tr = c.build(true)
	for _, s := range tr.Spans {
		if s.status != statusUnset {
			t.Errorf("cancelled run: %s %s has status %d", s.name, s.task, s.status)
		}
	}
	wantAttr(t, tr.Spans[0], "gogol.run.complete", true)
}

func TestRateLimitIsAnEvent(t *testing.T) {
	f := newFixture(runmodel.RunInterrupted, agent("a", "claude", ""))
	a := finished(1, at(1), at(3), executor.OutcomeFailed)
	a.ErrorClass, a.WaitUntil, a.ResetAt = executor.ClassRateLimited, ptr(at(33)), ptr(at(32))
	f.attempt("a", a)
	f.state("a", runmodel.RetryWaiting)
	f.event("", "run.interrupted", at(5), `{}`)
	tr := f.build(true)
	checkInvariants(t, f.r, tr)
	s := find(t, tr, "gogol.attempt", "a", 1)
	if len(s.events) != 1 || s.events[0].name != "gogol.rate_limit.scheduled" || !s.events[0].at.Equal(at(3)) {
		t.Fatalf("events: %+v", s.events)
	}
	ev := &span{attrs: s.events[0].attrs}
	wantAttr(t, ev, "gogol.wait.scheduled_duration_ms", int64(1800000))
	wantAttr(t, ev, "gogol.wait.until", "2026-12-16T10:33:00Z")
	wantAttr(t, ev, "gogol.rate_limit.reset_at", "2026-12-16T10:32:00Z")
	for _, x := range tr.Spans {
		if x.end.After(at(5)) {
			t.Errorf("%s ends at %v, after the last stored time", x.name, x.end)
		}
	}
	wantAttr(t, tr.Spans[0], "gogol.run.complete", false)
}

func TestEventsCarryNoText(t *testing.T) {
	f := newFixture(runmodel.RunSucceeded, shell("a"))
	f.attempt("a", finished(1, at(1), at(2), executor.OutcomeSucceeded))
	f.state("a", runmodel.Succeeded)
	f.event("a", "task.assumptions_decided", at(3), `{"attempt":1,"decisions":[{"id":"A1","decision":"accept","answer":"MARKER"},{"id":"A2","decision":"reject"}],"operator_reason":"MARKER"}`)
	f.event("a", "task.pending", at(4), `{"from":"failed","to":"pending","reason":"assumption_rejected"}`)
	f.event("", "run.landed", at(5), `{"branch":"main","commit":"c100000000000000000000000000000000000000","land_commit":"c100000000000000000000000000000000000000","mode":"squash","reason":"MARKER","accepted_changes":true}`)
	f.event("", "run.verified", at(6), `{"result":"verified","target":"c100000000000000000000000000000000000000","counts":{"passed":3,"MARKER Bad":1}}`)
	f.event("", "run.pushed", at(7), `{"destination_id":"d","destination":"origin","remote":"MARKER-url","branch":"feature/x","commit":"c100000000000000000000000000000000000000","outcome":"pushed","verified":{"result":"verified"}}`)
	f.event("", "run.halted", at(8), `{"reason":"MARKER halt"}`)
	tr := f.build(true)
	checkInvariants(t, f.r, tr)
	task := find(t, tr, "gogol.task", "a", 0)
	if len(task.events) != 1 || task.events[0].name != "gogol.task.assumptions_decided" {
		t.Fatalf("task events: %+v", task.events)
	}
	var names []string
	for _, e := range tr.Spans[0].events {
		names = append(names, e.name)
	}
	if strings.Join(names, " ") != "gogol.run.landed gogol.run.verified gogol.run.pushed gogol.run.halted" {
		t.Errorf("run events: %v", names)
	}
	if doc := mustEncode(t, tr); bytes.Contains(doc, []byte("MARKER")) {
		t.Errorf("text exported:\n%s", doc)
	}
	l := &span{attrs: tr.Spans[0].events[0].attrs}
	wantAttr(t, l, "gogol.land.mode", "squash")
	wantAttr(t, l, "gogol.commit", "c100000000000000000000000000000000000000")
}

func TestJournalThatDoesNotVerify(t *testing.T) {
	// An attempt stored with an end after every event.
	f := newFixture(runmodel.RunSucceeded, shell("a"))
	f.attempt("a", finished(1, at(1), at(2), executor.OutcomeSucceeded))
	f.r.Attempts["a"][0].FinishedAt = ptr(at(100))
	f.state("a", runmodel.Succeeded)
	tr := f.build(false)
	checkInvariants(t, f.r, tr)
	if s := find(t, tr, "gogol.attempt", "a", 1); !s.end.Equal(at(100)) || !tr.Spans[0].end.Equal(at(100)) {
		t.Errorf("stored end not kept: attempt %v run %v", s.end, tr.Spans[0].end)
	}
	wantAttr(t, tr.Spans[0], "gogol.journal.verified", false)
	noAttr(t, tr.Spans[0], "gogol.journal.head")
	noAttr(t, tr.Spans[0], "gogol.export.skipped")
	if !tr.Broken {
		t.Errorf("trace not marked broken")
	}

	// An approval whose time does not parse.
	f = newFixture(runmodel.RunSucceeded, shell("a"))
	f.attempt("a", finished(1, at(1), at(2), executor.OutcomeSucceeded))
	f.raw("a", "task.approved", "not a time", `{"reason":"operator_approve"}`)
	f.state("a", runmodel.Succeeded)
	tr = f.build(false)
	checkInvariants(t, f.r, tr)
	wantAttr(t, tr.Spans[0], "gogol.export.skipped", int64(1))
	if s := find(t, tr, "gogol.task", "a", 0); len(s.events) != 0 {
		t.Errorf("event with a bad time exported: %+v", s.events)
	}

	// An attempt that ends before it starts, with a review and a rate-limit
	// event: all left out and counted.
	f = newFixture(runmodel.RunSucceeded, agent("a", "claude", ""), shell("b"))
	a := finished(1, at(5), at(4), executor.OutcomeFailed)
	a.WaitUntil = ptr(at(9))
	a.Review = &runmodel.ReviewRecord{Runner: "claude", Verdict: runmodel.VerdictPass, StartedAt: at(4), FinishedAt: at(4)}
	f.attempt("a", a)
	f.attempt("b", finished(1, at(6), at(7), executor.OutcomeSucceeded))
	tr = f.build(false)
	checkInvariants(t, f.r, tr)
	if has(tr, "gogol.attempt", "a") || has(tr, "gogol.review", "a") || has(tr, "gogol.task", "a") {
		t.Errorf("an attempt that ends before it starts is exported")
	}
	wantAttr(t, tr.Spans[0], "gogol.export.skipped", int64(2))
}

func TestAttributes(t *testing.T) {
	f := newFixture(runmodel.RunSucceeded, agent("codex", "codex", "gpt-5"), agent("claude", "claude", "opus"), agent("nocache", "custom", ""), agent("none", "custom", ""))
	f.r.Workflow.Tasks[0].Checks = []workflow.Check{{Name: "one"}, {Name: "two"}}
	a := finished(1, at(1), at(2), executor.OutcomeSucceeded)
	a.Usage = &executor.Usage{Input: ptr(int64(14427)), CacheRead: ptr(int64(64128)), CacheWrite: ptr(int64(0)), Output: ptr(int64(253))}
	a.CostUSD, a.TreeSHA256, a.CommitSHA, a.ContinuedSession, a.SessionID = ptr(0.25), "7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e", "c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0", "MARKER-session", "MARKER-session"
	f.attempt("codex", a)
	f.r.Checks[f.r.Attempts["codex"][0].ID] = []runmodel.CheckRecord{{N: 1, Name: "one", Outcome: executor.OutcomeSucceeded}, {N: 2, Name: "two", Outcome: executor.OutcomeFailed}}
	a = finished(1, at(3), at(4), executor.OutcomeSucceeded)
	a.Usage = &executor.Usage{Input: ptr(int64(1200)), CacheRead: ptr(int64(30000)), CacheWrite: ptr(int64(500)), Output: ptr(int64(800)), Reasoning: ptr(int64(90))}
	a.CostEstimateMicros = ptr(int64(1500000))
	f.attempt("claude", a)
	a = finished(1, at(5), at(6), executor.OutcomeSucceeded)
	a.Usage = &executor.Usage{Input: ptr(int64(10)), Output: ptr(int64(5))}
	f.attempt("nocache", a)
	f.attempt("none", finished(1, at(7), at(8), executor.OutcomeSucceeded))
	tr := f.build(true)
	checkInvariants(t, f.r, tr)

	c := find(t, tr, "gogol.attempt", "codex", 1)
	for k, v := range map[string]any{
		"gen_ai.usage.input_tokens": int64(78555), "gen_ai.usage.cache_read.input_tokens": int64(64128),
		"gen_ai.usage.cache_write.input_tokens": int64(0), "gen_ai.usage.output_tokens": int64(253),
		"gogol.usage.input": int64(14427), "gogol.usage.cache_read": int64(64128), "gogol.usage.cache_write": int64(0),
		"gogol.usage.output": int64(253), "gogol.cost_usd": 0.25, "gogol.runner": "codex", "gen_ai.request.model": "gpt-5",
		"gogol.checks.passed": int64(1), "gogol.checks.total": int64(2), "gogol.tree_sha256": "7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e7e", "gogol.commit": "c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0",
		"gogol.continued_session": true, "gogol.attempt.n": int64(1), "gogol.iteration": int64(1), "gogol.outcome": "succeeded",
	} {
		wantAttr(t, c, k, v)
	}
	cl := find(t, tr, "gogol.attempt", "claude", 1)
	wantAttr(t, cl, "gen_ai.usage.input_tokens", int64(31700))
	wantAttr(t, cl, "gogol.usage.input", int64(1200))
	wantAttr(t, cl, "gen_ai.usage.reasoning.output_tokens", int64(90))
	wantAttr(t, cl, "gogol.cost_estimate_usd", 1.5)
	nc := find(t, tr, "gogol.attempt", "nocache", 1)
	wantAttr(t, nc, "gogol.usage.input", int64(10))
	wantAttr(t, nc, "gen_ai.usage.output_tokens", int64(5))
	noAttr(t, nc, "gen_ai.usage.input_tokens")
	noAttr(t, nc, "gen_ai.request.model")
	n := find(t, tr, "gogol.attempt", "none", 1)
	for _, s := range tr.Spans {
		for _, a := range s.attrs {
			if a.key == "gen_ai.operation.name" || (s == n && (strings.HasPrefix(a.key, "gogol.usage.") || strings.HasPrefix(a.key, "gen_ai.usage."))) {
				t.Errorf("%s %s has %s", s.name, s.task, a.key)
			}
		}
	}
	task := find(t, tr, "gogol.task", "codex", 0)
	wantAttr(t, task, "gogol.task.executor", "agent")
	wantAttr(t, task, "gogol.task.attempts", int64(1))
	run := tr.Spans[0]
	for k, v := range map[string]any{"gogol.run.id": "20261216-100000-abcdef", "gogol.run.status": "succeeded",
		"gogol.workflow.name": "fx", "gogol.workflow.sha256": "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e", "gogol.journal.verified": true, "gogol.journal.head": strings.Repeat("ab", 32)} {
		wantAttr(t, run, k, v)
	}
	doc := mustEncode(t, tr)
	if !bytes.Contains(doc, []byte(`"schemaUrl": "https://opentelemetry.io/schemas/1.45.0"`)) || bytes.Contains(doc, []byte("MARKER")) {
		t.Errorf("schema URL missing or session id exported:\n%s", doc)
	}
}

// Text planted in every free-text field of the records, the paths and the
// workflow's own configuration is nowhere in the export; an identifier the
// author wrote is exported as written.
func TestNoGeneratedText(t *testing.T) {
	const m = "SECRET-123"
	task := agent("deploy-SECRET-456", "claude", "opus")
	task.Config["prompt_file"] = "/home/" + m + "/prompt.md"
	task.Config["prompt"] = m
	task.Checks = []workflow.Check{{Name: "c", Command: "echo " + m}}
	task.Env = []string{"TOKEN=" + m}
	task.Review = &workflow.Review{Config: map[string]string{workflow.ConfigRunner: "codex", "prompt": m}}
	f := newFixture(runmodel.RunSucceeded, task)
	f.r.Record.WorkDir = "/home/" + m
	f.r.Record.Worktree = &runmodel.Worktree{Root: "/home/" + m + "/wt", Branch: "gogol/" + m, BaseCommit: "base"}
	a := finished(1, at(1), at(2), executor.OutcomeFailed)
	a.Error, a.VerdictReason, a.SessionID, a.ErrorClass = m, m, m, executor.ClassUnmet
	a.Review = &runmodel.ReviewRecord{Runner: "codex", Verdict: runmodel.VerdictFail, Reason: m, StartedAt: at(2), FinishedAt: at(3)}
	f.attempt(task.ID, a)
	f.r.Checks[f.r.Attempts[task.ID][0].ID] = []runmodel.CheckRecord{{N: 1, Name: "c", Command: "echo " + m, Error: m, StdoutPath: m + "/out"}}
	f.event(task.ID, "task.approved", at(4), `{"reason":"operator_approve","operator_reason":"`+m+`","verdict_reason":"`+m+`"}`)
	f.event(task.ID, "task.assumptions_decided", at(5), `{"decisions":[{"id":"A1","decision":"reject","answer":"`+m+`","text":"`+m+`"}],"operator_reason":"`+m+`"}`)
	f.event("", "run.created", at(0), `{"workflow_file":"`+m+`"}`)
	f.state(task.ID, runmodel.Succeeded)
	doc := mustEncode(t, f.build(true))
	if strings.Count(string(doc), m) != 0 {
		t.Errorf("%s exported:\n%s", m, doc)
	}
	if !bytes.Contains(doc, []byte(`"stringValue": "deploy-SECRET-456"`)) {
		t.Errorf("task id not exported as written")
	}
}

func TestEventsInJournalOrder(t *testing.T) {
	f := newFixture(runmodel.RunSucceeded, shell("a"))
	a := finished(1, at(1), at(2), executor.OutcomeFailed)
	a.WaitUntil = ptr(at(3))
	f.attempt("a", a)
	f.event("a", "task.adopted", at(2), `{}`)
	f.event("a", "task.rolled_back", at(2), `{}`)
	f.event("a", "task.adopted", at(2), `{}`)
	f.state("a", runmodel.Succeeded)
	tr := f.build(true)
	var got []string
	for _, e := range find(t, tr, "gogol.task", "a", 0).events {
		got = append(got, e.name+"#"+string(rune('0'+e.seq)))
	}
	// Journal events of equal time in sequence order.
	if strings.Join(got, " ") != "gogol.task.adopted#4 gogol.task.rolled_back#5 gogol.task.adopted#6" {
		t.Errorf("order: %v", got)
	}
	// On an attempt, the record-derived event comes first.
	ev := find(t, tr, "gogol.attempt", "a", 1).events
	if len(ev) != 1 || ev[0].source != sourceRecord {
		t.Errorf("attempt events: %+v", ev)
	}
}

func TestIDs(t *testing.T) {
	hex := regexp.MustCompile(`^[0-9a-f]+$`)
	tr, tr2 := TraceID("run-a"), TraceID("run-b")
	if len(tr) != 32 || !hex.MatchString(tr) || tr == tr2 || TraceID("run-a") != tr {
		t.Errorf("trace ids: %s %s", tr, tr2)
	}
	ids := map[string]bool{}
	for _, id := range []string{SpanID("r", kindRun, "", 0), SpanID("r", kindTask, "a", 0), SpanID("r", kindAttempt, "a", 1),
		SpanID("r", kindAttempt, "a", 2), SpanID("r", kindReview, "a", 1), SpanID("r", kindLane, "a", 1), SpanID("q", kindAttempt, "a", 1),
		SpanID("r", kindAttempt, "a\x001", 0)} {
		if len(id) != 16 || !hex.MatchString(id) || ids[id] {
			t.Errorf("span id %s invalid or repeated", id)
		}
		ids[id] = true
	}
	if SpanID("r", kindAttempt, "a", 1) != SpanID("r", kindAttempt, "a", 1) {
		t.Errorf("span id not stable")
	}
	if got := validID(make([]byte, 8)); string(got) != "\x00\x00\x00\x00\x00\x00\x00\x01" {
		t.Errorf("all-zero id: %x", got)
	}
	if got := validID([]byte{0, 5}); got[1] != 5 {
		t.Errorf("non-zero id changed: %x", got)
	}
}

// The OTLP/JSON shape, decoded strictly: every field is one OTLP defines.
type (
	otlpRequest struct {
		ResourceSpans []struct {
			Resource struct {
				Attributes []otlpKV `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Scope struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"scope"`
				Spans []struct {
					TraceID           string   `json:"traceId"`
					SpanID            string   `json:"spanId"`
					ParentSpanID      string   `json:"parentSpanId"`
					Name              string   `json:"name"`
					Kind              int      `json:"kind"`
					StartTimeUnixNano string   `json:"startTimeUnixNano"`
					EndTimeUnixNano   string   `json:"endTimeUnixNano"`
					Attributes        []otlpKV `json:"attributes"`
					Events            []struct {
						TimeUnixNano string   `json:"timeUnixNano"`
						Name         string   `json:"name"`
						Attributes   []otlpKV `json:"attributes"`
					} `json:"events"`
					Status *struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					} `json:"status"`
				} `json:"spans"`
			} `json:"scopeSpans"`
			SchemaURL string `json:"schemaUrl"`
		} `json:"resourceSpans"`
	}
	otlpKV struct {
		Key   string `json:"key"`
		Value struct {
			StringValue *string  `json:"stringValue"`
			IntValue    *string  `json:"intValue"`
			DoubleValue *float64 `json:"doubleValue"`
			BoolValue   *bool    `json:"boolValue"`
		} `json:"value"`
	}
)

func TestEncode(t *testing.T) {
	f := lifecycle()
	doc := mustEncode(t, f.build(true))
	if again := mustEncode(t, lifecycle().build(true)); !bytes.Equal(doc, again) {
		t.Fatalf("two exports differ")
	}
	golden := filepath.Join("testdata", "lifecycle.json")
	if *update {
		if err := os.WriteFile(golden, doc, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(doc, want) {
		t.Errorf("differs from %s (go test -run TestEncode -update to rewrite):\n%s", golden, doc)
	}
	var req otlpRequest
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("not the OTLP/JSON shape: %v", err)
	}
	digits := regexp.MustCompile(`^[0-9]+$`)
	rs := req.ResourceSpans[0]
	if rs.SchemaURL != SchemaURL || len(rs.ScopeSpans) != 1 || rs.ScopeSpans[0].Scope.Name != "gogol" {
		t.Errorf("resource or scope: %+v", rs)
	}
	for _, s := range rs.ScopeSpans[0].Spans {
		if len(s.TraceID) != 32 || len(s.SpanID) != 16 || s.Kind != spanKindInternal ||
			!digits.MatchString(s.StartTimeUnixNano) || !digits.MatchString(s.EndTimeUnixNano) {
			t.Errorf("span %s: %+v", s.Name, s)
		}
		for _, kv := range s.Attributes {
			v := kv.Value
			n := 0
			for _, set := range []bool{v.StringValue != nil, v.IntValue != nil, v.DoubleValue != nil, v.BoolValue != nil} {
				if set {
					n++
				}
			}
			if n != 1 || (v.IntValue != nil && !regexp.MustCompile(`^-?[0-9]+$`).MatchString(*v.IntValue)) {
				t.Errorf("attribute %s: %+v", kv.Key, v)
			}
		}
	}
}

// The live spend stop's limit kind, from the attempt's completion event.
func TestSpendStop(t *testing.T) {
	f := newFixture(runmodel.RunFailed, agent("a", "claude", ""))
	a := finished(1, at(1), at(2), executor.OutcomeFailed)
	a.ErrorClass = executor.ClassBudget
	a.Review = &runmodel.ReviewRecord{Runner: "claude", Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassBudget, StartedAt: at(2), FinishedAt: at(3)}
	f.attempt("a", a)
	f.event("a", "task.failed", at(3), `{"attempt":1,"spend_stop":{"limit":"task","limit_usd":0.1,"estimate_usd":0.2},"review_spend_stop":{"limit":"run","limit_usd":1,"estimate_usd":1.2}}`)
	f.state("a", runmodel.Failed)
	tr := f.build(true)
	wantAttr(t, find(t, tr, "gogol.attempt", "a", 1), "gogol.spend_stop", "task")
	wantAttr(t, find(t, tr, "gogol.review", "a", 1), "gogol.spend_stop", "run")
	if tr.SpanCount() != 4 {
		t.Errorf("%d spans", tr.SpanCount())
	}
}

// Every class gogol defines is exported as itself, none as invalid.
func TestEveryErrorClassIsExported(t *testing.T) {
	for _, c := range runmodel.ErrorClasses {
		f := newFixture(runmodel.RunFailed, agent("a", "claude", "opus"))
		a := finished(1, at(1), at(2), executor.OutcomeFailed)
		a.ErrorClass = c
		f.attempt("a", a)
		f.state("a", runmodel.Failed)
		tr := f.build(false)
		span := find(t, tr, "gogol.attempt", "a", 1)
		wantAttr(t, span, "gogol.error_class", string(c))
		wantAttr(t, span, "error.type", string(c))
		if span.message != string(c) {
			t.Errorf("%s: message %q", c, span.message)
		}
		if v, ok := val(tr.Spans[0], "gogol.export.invalid"); ok && v.(int64) != 0 {
			t.Errorf("%s: gogol.export.invalid = %v", c, v)
		}
	}
}

// Records and journal payloads damaged or edited by hand: text in a field
// meant for an enumeration or a hash is left out and counted, never
// exported; an unknown failure class becomes error.type _OTHER.
func TestCorruptedValuesAreNotExported(t *testing.T) {
	const m = "SECRET-123"
	task := agent("a", "claude", "opus")
	f := newFixture(runmodel.RunStatus(m), task, shell("lane"))
	f.r.Workflow.Tasks[1].Executor = m
	f.r.Record.SHA256 = m
	f.r.Record.Worktree = &runmodel.Worktree{BaseCommit: m}
	a := finished(1, at(1), at(2), executor.Outcome(m))
	a.ErrorClass, a.Verdict, a.TreeSHA256, a.CommitSHA = executor.ErrorClass(m), runmodel.Verdict(m), m, m
	a.CostUSD, a.CostEstimateMicros = ptr(math.NaN()), ptr(int64(5))
	a.Review = &runmodel.ReviewRecord{Runner: "codex", Outcome: executor.OutcomeFailed, ErrorClass: executor.ErrorClass(m),
		Verdict: runmodel.Verdict(m), CostUSD: ptr(math.Inf(1)), StartedAt: at(2), FinishedAt: at(3)}
	f.attempt("a", a)
	f.event("a", "task.failed", at(3), `{"attempt":1,"spend_stop":{"limit":"`+m+`"},"review_spend_stop":{"limit":"`+m+`"}}`)
	f.event("a", "task.approved", at(4), `{"reason":"operator_approve","overrides_verdict":"`+m+`"}`)
	f.state("a", runmodel.TaskState(m))
	f.attempt("lane", finished(1, at(5), at(6), executor.OutcomeSucceeded))
	f.event("lane", "lane.ready", at(6), `{"generation":1}`)
	f.event("lane", "lane.merged", at(7), `{"generation":1,"candidate":"`+m+`"}`)
	f.state("lane", runmodel.Succeeded)
	f.event("", "run.landed", at(8), `{"branch":"main","commit":"`+m+`","land_commit":"`+m+`","mode":"`+m+`"}`)
	f.event("", "run.verified", at(9), `{"result":"`+m+`","counts":{"`+m+`":1,"reproduced":2}}`)
	f.event("", "run.pushed", at(10), `{"destination_id":"d","destination":"x","remote":"r","branch":"`+m+`","commit":"`+m+`","outcome":"`+m+`","verified":{"result":"verified"}}`)
	f.event("", "run.halted", at(11), `{"reason":"`+m+`"}`)
	tr := f.build(false)
	checkInvariants(t, f.r, tr)
	doc := mustEncode(t, tr)
	if strings.Contains(string(doc), m) {
		t.Errorf("%s exported:\n%s", m, doc)
	}
	if v, ok := val(tr.Spans[0], "gogol.export.invalid"); !ok || v.(int64) < 15 {
		t.Errorf("gogol.export.invalid = %v", v)
	}
	at1 := find(t, tr, "gogol.attempt", "a", 1)
	if at1.status != statusError || at1.message != "" {
		t.Errorf("attempt with an unknown class: %d %q", at1.status, at1.message)
	}
	wantAttr(t, at1, "error.type", "_OTHER")
	wantAttr(t, at1, "gogol.cost_estimate_usd", 5e-06)
	noAttr(t, at1, "gogol.cost_usd")
	wantAttr(t, find(t, tr, "gogol.review", "a", 1), "error.type", "_OTHER")
	wantAttr(t, find(t, tr, "gogol.task", "a", 0), "gogol.task.id", "a")
	if !bytes.Contains(doc, []byte(`"key": "gogol.verify.counts.reproduced"`)) {
		t.Errorf("a valid count was dropped")
	}
}

// Every attribute key the lifecycle fixture exports has a kind, so a valid
// value is never dropped for want of one.
func TestEveryKeyHasAKind(t *testing.T) {
	for _, f := range []*fixture{lifecycle()} {
		tr := f.build(true)
		if v, ok := val(tr.Spans[0], "gogol.export.invalid"); ok {
			t.Errorf("valid fixture lost %v values", v)
		}
	}
}

func TestValidTime(t *testing.T) {
	epoch := time.Unix(0, 0)
	for when, want := range map[time.Time]bool{
		{}:                           false,
		epoch:                        false,
		epoch.Add(-time.Second):      false,
		epoch.Add(time.Nanosecond):   true,
		t0:                           true,
		maxTime:                      true,
		maxTime.Add(time.Nanosecond): false,
		time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC): false,
	} {
		if validTime(when) != want {
			t.Errorf("validTime(%v) = %v", when, !want)
		}
	}
}

// Times OTLP cannot hold are damaged records: left out and counted, never
// converted.
func TestUnrepresentableTimes(t *testing.T) {
	f := newFixture(runmodel.RunSucceeded, shell("zero"), shell("old"), shell("future"), shell("ok"), agent("rev", "claude", ""))
	f.attempt("zero", runmodel.AttemptRecord{N: 1, Outcome: executor.OutcomeSucceeded, FinishedAt: ptr(at(1))})
	f.attempt("old", finished(1, time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC), at(1), executor.OutcomeSucceeded))
	f.attempt("future", finished(1, at(1), time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC), executor.OutcomeSucceeded))
	a := finished(1, at(1), at(2), executor.OutcomeFailed)
	a.WaitUntil, a.ResetAt = ptr(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)), ptr(at(3))
	f.attempt("ok", a)
	r := finished(1, at(3), at(4), executor.OutcomeSucceeded)
	r.Review = &runmodel.ReviewRecord{Runner: "claude", Verdict: runmodel.VerdictPass, StartedAt: time.Unix(0, 0), FinishedAt: at(4)}
	f.attempt("rev", r)
	f.raw("ok", "task.approved", "1960-01-01T00:00:00Z", `{"reason":"operator_approve"}`)
	tr := f.build(false)
	checkInvariants(t, f.r, tr)
	for _, task := range []string{"zero", "old", "future"} {
		if has(tr, "gogol.attempt", task) {
			t.Errorf("attempt %s with an unrepresentable time exported", task)
		}
	}
	if has(tr, "gogol.review", "rev") {
		t.Errorf("review starting at the epoch exported")
	}
	if ev := find(t, tr, "gogol.attempt", "ok", 1).events; len(ev) != 0 {
		t.Errorf("rate-limit event with a wait in year 3000: %+v", ev)
	}
	// Three attempts, the review, the approval, and the start or end events
	// the engine recorded at the attempts' bad times.
	wantAttr(t, tr.Spans[0], "gogol.export.skipped", int64(8))
	wantAttr(t, tr.Spans[0], "gogol.export.invalid", int64(1))
	mustEncode(t, tr)

	// A run whose every time is unrepresentable has no span time at all:
	// the encoding fails and nothing is returned.
	g := newFixture(runmodel.RunSucceeded)
	g.r.Record.CreatedAt = time.Time{}
	g.r.Events[0].At = "1960-01-01T00:00:00Z"
	if doc, err := Encode(g.build(true)); err == nil || doc != nil {
		t.Errorf("encode of a run without times: %v, %d bytes", err, len(doc))
	}
}

func TestEncodeRefusesNonFinite(t *testing.T) {
	tr := newFixture(runmodel.RunSucceeded).build(true)
	tr.Spans[0].attrs = append(tr.Spans[0].attrs, attr{"x", math.NaN()})
	if doc, err := Encode(tr); err == nil || doc != nil {
		t.Errorf("NaN encoded: %v", err)
	}
	tr.Spans[0].attrs = []attr{{"x", int(1)}}
	if _, err := Encode(tr); err == nil {
		t.Errorf("unsupported kind encoded")
	}
}

// Token counts whose sum overflows give no gen_ai.usage.input_tokens; the
// counts themselves are exported, and the left-out value is counted.
func TestInputTokensOverflow(t *testing.T) {
	for _, c := range []struct {
		a, b, c int64
		ok      bool
	}{
		{1, 2, 3, true},
		{math.MaxInt64 - 2, 1, 1, true},
		{math.MaxInt64, 1, 0, false},
		{math.MaxInt64 - 1, 0, 2, false},
		{math.MaxInt64, math.MaxInt64, math.MaxInt64, false},
		{math.MinInt64, -1, 0, false},
		{-5, 2, 3, true},
	} {
		if s, ok := sum(c.a, c.b, c.c); ok != c.ok || (ok && s != c.a+c.b+c.c) {
			t.Errorf("sum(%d, %d, %d) = %d, %v", c.a, c.b, c.c, s, ok)
		}
	}
	f := newFixture(runmodel.RunSucceeded, agent("a", "claude", ""))
	a := finished(1, at(1), at(2), executor.OutcomeSucceeded)
	a.Usage = &executor.Usage{Input: ptr(int64(math.MaxInt64)), CacheRead: ptr(int64(1)), CacheWrite: ptr(int64(0))}
	f.attempt("a", a)
	tr := f.build(true)
	s := find(t, tr, "gogol.attempt", "a", 1)
	noAttr(t, s, "gen_ai.usage.input_tokens")
	wantAttr(t, s, "gogol.usage.input", int64(math.MaxInt64))
	wantAttr(t, tr.Spans[0], "gogol.export.invalid", int64(1))
	mustEncode(t, tr)
}
