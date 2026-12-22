//go:build unix

package telemetry

import (
	"encoding/json"
	"slices"
	"sort"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Span status codes of OTLP.
const (
	statusUnset = 0
	statusOK    = 1
	statusError = 2
)

// Event sources, the second key of an event's order (D11): events derived
// from a record come before journal events of the same time.
const (
	sourceRecord  = 0
	sourceJournal = 1
)

// attr is one attribute; val is a string, an int64, a float64 or a bool.
type attr struct {
	key string
	val any
}

// event is a span event.
type event struct {
	at     time.Time
	source int
	seq    int64
	name   string
	attrs  []attr
}

// span is one span of the trace before encoding. own is set when the span
// has times of its own (D4); a task has none.
type span struct {
	kind, task string
	n          int
	name       string
	id, parent string
	own        bool
	ownStart   time.Time
	ownEnd     time.Time
	start, end time.Time
	attrs      []attr
	events     []event
	status     int
	message    string
	children   []*span
}

// Trace is a run as spans, in the order they are encoded (D11).
type Trace struct {
	RunID   string
	Version string
	Spans   []*span
	// Complete is the run's gogol.run.complete (D12); Broken that the
	// journal chain did not verify because it is broken; Skipped how many
	// events and records were left out because their times could not be
	// used (D16).
	Complete bool
	Broken   bool
	Skipped  int
	// Invalid is how many attribute values were left out because they
	// failed the check of their kind (values.go).
	Invalid int
}

// SpanCount is the number of spans in the trace.
func (t *Trace) SpanCount() int { return len(t.Spans) }

// Complete reports whether a run's stored status is final (D12).
func Complete(s runmodel.RunStatus) bool {
	return s == runmodel.RunSucceeded || s == runmodel.RunFailed || s == runmodel.RunCancelled
}

// Build turns a gathered run into a trace (D4-D11, D16). version is gogol's
// version, which goes into the resource and the scope.
func Build(r *Run, version string) *Trace {
	tr := &Trace{RunID: r.Record.ID, Version: version, Complete: Complete(r.Record.Status), Broken: r.Chain.Break != nil}
	var evs []runmodel.EventRecord
	var last time.Time
	for _, e := range r.Events {
		at, err := time.Parse(time.RFC3339Nano, e.At)
		if err != nil || !validTime(at) {
			tr.Skipped++
			continue
		}
		ev := runmodel.EventRecord{Seq: e.Seq, RunID: e.RunID, Type: e.Type, Payload: string(e.Payload), At: at}
		if e.TaskID != nil {
			ev.TaskID = *e.TaskID
		}
		evs = append(evs, ev)
		if at.After(last) {
			last = at
		}
	}
	// The run's own times: its creation to its latest event; a creation
	// time that cannot be exported is left out and counted (D16).
	run := &span{kind: kindRun, name: "gogol.run", own: true, ownStart: r.Record.CreatedAt, ownEnd: r.Record.CreatedAt}
	if !validTime(r.Record.CreatedAt) {
		tr.Skipped++
		run.ownStart, run.ownEnd, run.own = last, last, !last.IsZero()
	}
	if last.After(run.ownEnd) {
		run.ownEnd = last
	}
	byTask := map[string][]runmodel.EventRecord{}
	for _, ev := range evs {
		if ev.TaskID != "" {
			byTask[ev.TaskID] = append(byTask[ev.TaskID], ev)
			continue
		}
		if e, ok := runEvent(ev); ok {
			run.events = append(run.events, e)
		}
	}
	for _, def := range r.Workflow.Tasks {
		if t := buildTask(r, def, byTask[def.ID], tr); t != nil {
			run.children = append(run.children, t)
		}
	}
	run.attrs = runAttrs(r, tr)
	switch r.Record.Status {
	case runmodel.RunSucceeded:
		run.status = statusOK
	case runmodel.RunFailed:
		run.status = statusError
	}
	finish(run, tr, "")
	if tr.Invalid > 0 {
		run.attrs = append(run.attrs, attr{"gogol.export.invalid", int64(tr.Invalid)})
		sortAttrs(run.attrs)
	}
	tr.Spans = preorder(run, nil)
	return tr
}

// buildTask builds a task's span, nil when it has no exported child and no
// event (D4).
func buildTask(r *Run, def workflow.Task, evs []runmodel.EventRecord, tr *Trace) *span {
	rec := r.Tasks[def.ID]
	t := &span{kind: kindTask, task: def.ID, name: "gogol.task"}
	stops := spendStops(evs)
	atts := slices.Clone(r.Attempts[def.ID])
	sort.Slice(atts, func(i, j int) bool { return atts[i].N < atts[j].N })
	for _, a := range atts {
		if a.FinishedAt == nil {
			continue
		}
		if !validSpan(a.StartedAt, *a.FinishedAt) {
			tr.Skipped++
			if a.Review != nil && !a.Review.FinishedAt.IsZero() {
				tr.Skipped++
			}
			continue
		}
		t.children = append(t.children, buildAttempt(r, def, a, stops[a.N], tr))
	}
	t.children = append(t.children, buildLanes(def.ID, evs, tr)...)
	for _, ev := range evs {
		if e, ok := taskEvent(ev); ok {
			t.events = append(t.events, e)
		}
	}
	if len(t.children) == 0 && len(t.events) == 0 {
		return nil
	}
	t.attrs = []attr{
		{"gogol.task.attempts", int64(rec.Attempts)},
		{"gogol.task.executor", def.Executor},
		{"gogol.task.id", def.ID},
		{"gogol.task.state", string(rec.State)},
	}
	switch rec.State {
	case runmodel.Succeeded:
		t.status = statusOK
	case runmodel.Failed:
		t.status = statusError
		if n := len(atts); n > 0 {
			if cause := failure(atts[n-1]); cause != "" {
				setError(t, cause)
			}
		}
	}
	return t
}

// failure is why an attempt failed (D7): its failure class, else its
// outcome when it failed, timed out or could not run; "" when it did not
// fail.
func failure(a runmodel.AttemptRecord) string {
	if a.ErrorClass != "" {
		return errorType(string(a.ErrorClass))
	}
	switch a.Outcome {
	case executor.OutcomeFailed, executor.OutcomeTimeout, executor.OutcomeInfraError:
		return string(a.Outcome)
	}
	return ""
}

// setError marks s as failed with cause, which errorType checked: error.type
// is cause, and so is the status message unless the cause is unknown.
func setError(s *span, cause string) {
	s.status = statusError
	s.attrs = append(s.attrs, attr{"error.type", cause})
	if cause != otherError {
		s.message = cause
	}
}

// validSpan reports whether a span's stored start and end can be exported:
// both valid times, the end not before the start (D16).
func validSpan(start, end time.Time) bool {
	return validTime(start) && validTime(end) && !end.Before(start)
}

// stop is the live spend stop recorded for an attempt and its review.
type stop struct{ attempt, review string }

// spendStops reads, from a task's completion events, the limit kind of each
// attempt or review the live spend stop ended, by attempt number.
func spendStops(evs []runmodel.EventRecord) map[int]stop {
	out := map[int]stop{}
	for _, ev := range evs {
		var p struct {
			Attempt *int `json:"attempt"`
			Stop    *struct {
				Limit string `json:"limit"`
			} `json:"spend_stop"`
			ReviewStop *struct {
				Limit string `json:"limit"`
			} `json:"review_spend_stop"`
		}
		if json.Unmarshal([]byte(ev.Payload), &p) != nil || p.Attempt == nil || (p.Stop == nil && p.ReviewStop == nil) {
			continue
		}
		s := out[*p.Attempt]
		if p.Stop != nil {
			s.attempt = p.Stop.Limit
		}
		if p.ReviewStop != nil {
			s.review = p.ReviewStop.Limit
		}
		out[*p.Attempt] = s
	}
	return out
}

// buildAttempt builds an attempt's span with its review and its rate-limit
// event (D5).
func buildAttempt(r *Run, def workflow.Task, a runmodel.AttemptRecord, st stop, tr *Trace) *span {
	s := &span{kind: kindAttempt, task: def.ID, n: a.N, name: "gogol.attempt", own: true,
		ownStart: a.StartedAt, ownEnd: *a.FinishedAt}
	s.attrs = []attr{
		{"gogol.task.id", def.ID},
		{"gogol.attempt.n", int64(a.N)},
		{"gogol.iteration", int64(max(a.Iteration, 1))},
		{"gogol.outcome", string(a.Outcome)},
	}
	if a.ExitCode != nil {
		s.attrs = append(s.attrs, attr{"gogol.exit_code", int64(*a.ExitCode)})
	}
	if a.Verdict != "" {
		s.attrs = append(s.attrs, attr{"gogol.verdict", string(a.Verdict)})
	}
	if n := len(def.Checks); n > 0 {
		passed := 0
		for _, c := range r.Checks[a.ID] {
			if c.Passed() {
				passed++
			}
		}
		s.attrs = append(s.attrs, attr{"gogol.checks.passed", int64(passed)}, attr{"gogol.checks.total", int64(n)})
	}
	if a.TreeSHA256 != "" {
		s.attrs = append(s.attrs, attr{"gogol.tree_sha256", a.TreeSHA256})
	}
	if a.CommitSHA != "" {
		s.attrs = append(s.attrs, attr{"gogol.commit", a.CommitSHA})
	}
	if def.Caps().Session {
		s.attrs = append(s.attrs, attr{"gogol.continued_session", a.ContinuedSession != ""})
	}
	if def.Caps().Runner {
		s.attrs = append(s.attrs, agentAttrs(def.Config[workflow.ConfigRunner], def.Config[workflow.ConfigModel], a.Usage, a.CostUSD, a.CostEstimateMicros)...)
	}
	if st.attempt != "" {
		s.attrs = append(s.attrs, attr{"gogol.spend_stop", st.attempt})
	}
	if a.ErrorClass != "" {
		s.attrs = append(s.attrs, attr{"gogol.error_class", string(a.ErrorClass)})
	}
	if cause := failure(a); cause != "" {
		setError(s, cause)
	} else if a.Outcome == executor.OutcomeSucceeded && a.WaitCause == "" {
		s.status = statusOK
	}
	if a.WaitUntil != nil && !validTime(*a.WaitUntil) {
		tr.Invalid++
	} else if a.WaitUntil != nil {
		e := event{at: *a.FinishedAt, source: sourceRecord, name: "gogol.rate_limit.scheduled", attrs: []attr{
			{"gogol.wait.until", a.WaitUntil.UTC().Format(time.RFC3339Nano)},
			{"gogol.wait.scheduled_duration_ms", a.WaitUntil.Sub(*a.FinishedAt).Milliseconds()},
		}}
		if a.ResetAt != nil && !validTime(*a.ResetAt) {
			tr.Invalid++
		} else if a.ResetAt != nil {
			e.attrs = append(e.attrs, attr{"gogol.rate_limit.reset_at", a.ResetAt.UTC().Format(time.RFC3339Nano)})
		}
		s.events = append(s.events, e)
	}
	if rv := a.Review; rv != nil && !rv.FinishedAt.IsZero() {
		if !validSpan(rv.StartedAt, rv.FinishedAt) {
			tr.Skipped++
		} else {
			s.children = append(s.children, buildReview(def, a.N, *rv, st.review))
		}
	}
	return s
}

// buildReview builds a review's span (D7: a verdict read is ok, whatever it
// says).
func buildReview(def workflow.Task, n int, rv runmodel.ReviewRecord, stopKind string) *span {
	s := &span{kind: kindReview, task: def.ID, n: n, name: "gogol.review", own: true, ownStart: rv.StartedAt, ownEnd: rv.FinishedAt}
	model := rv.Model
	if model == "" && def.Review != nil {
		model = def.Review.Config[workflow.ConfigModel]
	}
	runner := rv.Runner
	if runner == "" && def.Review != nil {
		runner = def.Review.Config[workflow.ConfigRunner]
	}
	if rv.Verdict != "" {
		s.attrs = append(s.attrs, attr{"gogol.verdict", string(rv.Verdict)})
	}
	s.attrs = append(s.attrs, agentAttrs(runner, model, rv.Usage, rv.CostUSD, rv.CostEstimateMicros)...)
	if stopKind != "" {
		s.attrs = append(s.attrs, attr{"gogol.spend_stop", stopKind})
	}
	switch rv.Verdict {
	case runmodel.VerdictPass, runmodel.VerdictFail, runmodel.VerdictHuman:
		s.status = statusOK
	default:
		// The review failed: its class, else its outcome when it did not
		// succeed, else the verdict value (missing or invalid).
		cause := string(rv.ErrorClass)
		switch {
		case cause != "":
			s.attrs = append(s.attrs, attr{"gogol.error_class", cause})
			cause = errorType(cause)
		case rv.Outcome != "" && rv.Outcome != executor.OutcomeSucceeded:
			cause = string(rv.Outcome)
		case verdictValue(string(rv.Verdict)):
			cause = string(rv.Verdict)
		default:
			cause = string(runmodel.VerdictMissing)
		}
		setError(s, cause)
	}
	return s
}

// agentAttrs are the runner, model, usage and cost attributes of an agent
// attempt or review, with the GenAI projection of the usage (D10).
func agentAttrs(runner, model string, u *executor.Usage, cost *float64, estimate *int64) []attr {
	var out []attr
	if runner != "" {
		out = append(out, attr{"gogol.runner", runner})
	}
	if model != "" {
		out = append(out, attr{"gen_ai.request.model", model})
	}
	if cost != nil {
		out = append(out, attr{"gogol.cost_usd", *cost})
	}
	if estimate != nil {
		out = append(out, attr{"gogol.cost_estimate_usd", float64(*estimate) / 1e6})
	}
	if u == nil {
		return out
	}
	kinds := []struct {
		key, genai string
		v          *int64
	}{
		{"input", "", u.Input},
		{"cache_read", "gen_ai.usage.cache_read.input_tokens", u.CacheRead},
		{"cache_write", "gen_ai.usage.cache_write.input_tokens", u.CacheWrite},
		{"output", "gen_ai.usage.output_tokens", u.Output},
		{"reasoning", "gen_ai.usage.reasoning.output_tokens", u.Reasoning},
	}
	for _, k := range kinds {
		if k.v == nil {
			continue
		}
		out = append(out, attr{"gogol.usage." + k.key, *k.v})
		if k.genai != "" {
			out = append(out, attr{k.genai, *k.v})
		}
	}
	if u.Input != nil && u.CacheRead != nil && u.CacheWrite != nil {
		// A sum that overflows (only damaged records hold such counts) is
		// given no value, which keep leaves out and counts as invalid.
		var v any
		if total, ok := sum(*u.Input, *u.CacheRead, *u.CacheWrite); ok {
			v = total
		}
		out = append(out, attr{"gen_ai.usage.input_tokens", v})
	}
	return out
}

// lane is what the journal says of one generation of a task's lane.
type lane struct {
	gen           int
	ready, intent *runmodel.EventRecord
	result        *runmodel.EventRecord
	candidate     string
	resultKind    string
}

// buildLanes builds the spans of a task's finished lane integrations: from
// the generation's lane.ready (or, without one, the result) to its result;
// an intent is an event on the span (D4).
func buildLanes(task string, evs []runmodel.EventRecord, tr *Trace) []*span {
	lanes := map[int]*lane{}
	get := func(g int) *lane {
		if lanes[g] == nil {
			lanes[g] = &lane{gen: g}
		}
		return lanes[g]
	}
	for i := range evs {
		ev := &evs[i]
		var p struct {
			Generation *int   `json:"generation"`
			Candidate  string `json:"candidate"`
		}
		switch ev.Type {
		case runmodel.EventLaneReady, runmodel.EventLaneIntent, runmodel.EventLaneMerged, runmodel.EventLaneConflict, runmodel.EventLaneUnverified:
		default:
			continue
		}
		if json.Unmarshal([]byte(ev.Payload), &p) != nil || p.Generation == nil {
			continue
		}
		l := get(*p.Generation)
		switch ev.Type {
		case runmodel.EventLaneReady:
			l.ready = ev
		case runmodel.EventLaneIntent:
			l.intent = ev
		default:
			if l.result == nil {
				l.result, l.candidate = ev, p.Candidate
				l.resultKind = map[string]string{runmodel.EventLaneMerged: "merged", runmodel.EventLaneConflict: "conflict", runmodel.EventLaneUnverified: "unverified"}[ev.Type]
			}
		}
	}
	var gens []int
	for g, l := range lanes {
		if l.result != nil {
			gens = append(gens, g)
		}
	}
	sort.Ints(gens)
	var out []*span
	for _, g := range gens {
		l := lanes[g]
		start := l.result.At
		if l.ready != nil {
			start = l.ready.At
		}
		if l.result.At.Before(start) {
			tr.Skipped++
			continue
		}
		s := &span{kind: kindLane, task: task, n: g, name: "gogol.lane.merge", own: true, ownStart: start, ownEnd: l.result.At}
		s.attrs = []attr{{"gogol.task.id", task}, {"gogol.lane.generation", int64(g)}, {"gogol.lane.result", l.resultKind}}
		if l.resultKind == "merged" && l.candidate != "" {
			s.attrs = append(s.attrs, attr{"gogol.commit", l.candidate})
		}
		switch l.resultKind {
		case "merged":
			s.status = statusOK
		case "conflict":
			s.status, s.message = statusError, string(executor.ClassMergeConflict)
		case "unverified":
			s.status, s.message = statusError, string(executor.ClassMergeUnverified)
		}
		if s.status == statusError {
			s.attrs = append(s.attrs, attr{"gogol.error_class", s.message}, attr{"error.type", s.message})
		}
		if l.intent != nil {
			s.events = append(s.events, event{at: l.intent.At, source: sourceJournal, seq: l.intent.Seq, name: "gogol." + runmodel.EventLaneIntent})
		}
		out = append(out, s)
	}
	return out
}

// operatorReasons are the payload reasons that make a transition an
// operator's decision; only these enum values are exported.
var operatorReasons = map[string]string{
	"task.approved": "operator_approve",
	"task.rejected": "operator_reject",
	"task.pending":  "operator_retry",
	"task.failed":   "operator_fail",
}

// taskEvent maps a task's journal event to a span event (D6), reading only
// typed fields; ok is false for an event that is not one.
func taskEvent(ev runmodel.EventRecord) (event, bool) {
	var p struct {
		Reason      string `json:"reason"`
		Overrides   string `json:"overrides_verdict"`
		AcceptedChg bool   `json:"accepted_changes"`
		Attempt     *int   `json:"attempt"`
		Decisions   []struct {
			Decision string `json:"decision"`
		} `json:"decisions"`
	}
	_ = json.Unmarshal([]byte(ev.Payload), &p)
	e := event{at: ev.At, source: sourceJournal, seq: ev.Seq, name: "gogol." + ev.Type}
	switch ev.Type {
	case "task.approved", "task.rejected", "task.pending", "task.failed":
		if p.Reason != operatorReasons[ev.Type] {
			return event{}, false
		}
		e.attrs = append(e.attrs, attr{"gogol.reason", p.Reason})
		if verdictValue(p.Overrides) {
			e.attrs = append(e.attrs, attr{"gogol.overrides_verdict", p.Overrides})
		}
		if p.AcceptedChg {
			e.attrs = append(e.attrs, attr{"gogol.accepted_changes", true})
		}
	case runmodel.EventRolledBack, runmodel.EventAdopted:
	case "task.assumptions_decided":
		acc, rej := 0, 0
		for _, d := range p.Decisions {
			if d.Decision == "accept" {
				acc++
			} else {
				rej++
			}
		}
		e.attrs = append(e.attrs, attr{"gogol.assumptions.accepted", int64(acc)}, attr{"gogol.assumptions.rejected", int64(rej)})
	default:
		return event{}, false
	}
	if p.Attempt != nil {
		e.attrs = append(e.attrs, attr{"gogol.attempt.n", int64(*p.Attempt)})
	}
	return e, true
}

// verdictValue reports whether v is one of gogol's verdict values.
func verdictValue(v string) bool {
	switch runmodel.Verdict(v) {
	case runmodel.VerdictPass, runmodel.VerdictFail, runmodel.VerdictHuman, runmodel.VerdictMissing, runmodel.VerdictInvalid:
		return true
	}
	return false
}

// runEvent maps a run's journal event to a span event (D6).
func runEvent(ev runmodel.EventRecord) (event, bool) {
	e := event{at: ev.At, source: sourceJournal, seq: ev.Seq, name: "gogol." + ev.Type}
	switch ev.Type {
	case runmodel.EventLanded:
		l, err := runmodel.ParseLanded(ev)
		if err != nil {
			return e, true
		}
		e.attrs = append(e.attrs, attr{"gogol.land.mode", l.Mode})
		if l.Commit != "" {
			e.attrs = append(e.attrs, attr{"gogol.commit", l.Commit})
		}
	case runmodel.EventVerified:
		v, err := runmodel.ParseVerified(ev)
		if err != nil {
			return e, true
		}
		e.attrs = append(e.attrs, attr{"gogol.verify.result", v.Result})
		for k, n := range v.Counts {
			e.attrs = append(e.attrs, attr{"gogol.verify.counts." + k, int64(n)})
		}
	case runmodel.EventPushed:
		p, err := runmodel.ParsePushed(ev)
		if err != nil {
			return e, true
		}
		e.attrs = append(e.attrs, attr{"gogol.push.outcome", p.Outcome}, attr{"gogol.commit", p.Commit})
	case runmodel.EventPruned, runmodel.EventHaltCleared:
	case runmodel.EventHalted:
		var p struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal([]byte(ev.Payload), &p)
		if p.Reason == runmodel.HaltMergeConflict || p.Reason == runmodel.HaltRunTreeChanged {
			e.attrs = append(e.attrs, attr{"gogol.halt.reason", p.Reason})
		}
	default:
		return event{}, false
	}
	return e, true
}

// runAttrs are the run span's attributes (D9).
func runAttrs(r *Run, tr *Trace) []attr {
	rec := r.Record
	name := r.Workflow.Name
	if name == "" {
		name = rec.Name
	}
	out := []attr{
		{"gogol.run.id", rec.ID},
		{"gogol.run.status", string(rec.Status)},
		{"gogol.run.complete", tr.Complete},
		{"gogol.workflow.name", name},
		{"gogol.workflow.sha256", rec.SHA256},
		{"gogol.journal.verified", r.Chain.OK()},
	}
	if r.Chain.OK() {
		out = append(out, attr{"gogol.journal.head", r.Chain.Head})
	}
	if rec.Worktree != nil && rec.Worktree.BaseCommit != "" {
		out = append(out, attr{"gogol.run.base_commit", rec.Worktree.BaseCommit})
	}
	if rec.Replay != nil {
		out = append(out, attr{"gogol.run.replay", true})
	}
	counts := map[runmodel.TaskState]int{}
	for _, def := range r.Workflow.Tasks {
		if t, ok := r.Tasks[def.ID]; ok {
			counts[t.State]++
		}
	}
	for st, n := range counts {
		out = append(out, attr{"gogol.tasks." + string(st), int64(n)})
	}
	if tr.Skipped > 0 {
		out = append(out, attr{"gogol.export.skipped", int64(tr.Skipped)})
	}
	return out
}

// finish computes a span's exported times from its own times, its
// children's and its events' (D4), its id and its parent's, and sorts its
// events (D11) and attributes.
func finish(s *span, tr *Trace, parent string) {
	s.id, s.parent = SpanID(tr.RunID, s.kind, s.task, s.n), parent
	var n int
	s.attrs, n = keep(s.attrs)
	tr.Invalid += n
	for i := range s.events {
		s.events[i].attrs, n = keep(s.events[i].attrs)
		tr.Invalid += n
	}
	first := true
	widen := func(a, b time.Time) {
		if first {
			s.start, s.end, first = a, b, false
			return
		}
		if a.Before(s.start) {
			s.start = a
		}
		if b.After(s.end) {
			s.end = b
		}
	}
	if s.own {
		widen(s.ownStart, s.ownEnd)
	}
	for _, c := range s.children {
		finish(c, tr, s.id)
		widen(c.start, c.end)
	}
	for _, e := range s.events {
		widen(e.at, e.at)
	}
	sort.SliceStable(s.events, func(i, j int) bool {
		a, b := s.events[i], s.events[j]
		if !a.at.Equal(b.at) {
			return a.at.Before(b.at)
		}
		if a.source != b.source {
			return a.source < b.source
		}
		return a.seq < b.seq
	})
	sortAttrs(s.attrs)
	for _, e := range s.events {
		sortAttrs(e.attrs)
	}
}

func sortAttrs(a []attr) { sort.SliceStable(a, func(i, j int) bool { return a[i].key < a[j].key }) }

// preorder lists s and its descendants: a span before its children, which
// keep the order they were built in (D11).
func preorder(s *span, out []*span) []*span {
	out = append(out, s)
	for _, c := range s.children {
		out = preorder(c, out)
	}
	return out
}
