//go:build unix

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

func TestOperatorDecisions(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	ev := func(task, typ, payload string) runmodel.EventRecord {
		return runmodel.EventRecord{TaskID: task, Type: typ, Payload: payload, At: at}
	}
	evs := []runmodel.EventRecord{
		ev("", "run.created", `{}`),
		ev("a", "task.succeeded", `{"from":"running","to":"succeeded","attempt":1}`),
		ev("", "run.limits", `{"max_spend_usd":{"old":null,"new":5},"max_agent_runs":{"old":3,"new":6},"operator_reason":"more"}`),
		ev("b", "task.pending", `{"from":"failed","to":"pending","reason":"operator_retry","max_attempts":2}`),
		ev("c", "task.failed", `{"from":"interrupted","to":"failed","reason":"operator_fail"}`),
		ev("d", "task.rejected", `{"from":"needs_human","to":"failed","reason":"operator_reject","overrides_verdict":"human","verdict_reason":"AGENT"}`),
		ev("e", "task.assumptions_decided", `{"attempt":2,"decisions":[{"id":"A1","decision":"accept"},{"id":"A2","decision":"reject","answer":"no"}],"operator_reason":"why"}`),
		ev("e", "task.pending", `{"from":"needs_human","to":"pending","reason":"assumption_rejected","operator_reason":"why"}`),
		ev("f", "task.approved", `{"from":"needs_human","to":"succeeded","reason":"operator_approve","overrides_verdict":"fail","accepted_changes":true}`),
		ev("", "run.landed", `{"mode":"ff","accepted_changes":false,"reason":""}`),
		ev("", "run.landed", `{"mode":"squash","accepted_changes":false,"accepted_unverified":true,"reason":"gate flaky"}`),
	}
	var got []string
	for _, d := range operatorDecisions(evs) {
		got = append(got, d.task+"|"+d.what+"|"+d.reason)
	}
	want := []string{
		"|set run limits: max spend none → 5.00, agent runs 3 → 6|more",
		"b|retried (one more attempt)|",
		"c|failed|",
		"d|rejected over verdict human|",
		"e|decided assumptions: 1 accepted, 1 rejected (attempt 2)|why",
		"f|approved over verdict fail, accepting changes to its tree|",
		"|landed with --accept-unverified|gate flaky",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("decisions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMarkdownEscaping(t *testing.T) {
	t.Parallel()
	if got := mdText("a\n\tb  *c* | <d> @e ~f~ `g` ok", 100); got != `a b \*c\* \| \<d\> \@e \~f\~ \`+"`"+`g\`+"`"+` ok` {
		t.Errorf("mdText: %q", got)
	}
	if got := mdText(strings.Repeat("x", 10), 5); got != "xxxx…" {
		t.Errorf("clipped: %q", got)
	}
	if got := mdSafe("~$0.53 (marked ~) ≥ $1"); got != `\~$0.53 (marked \~) ≥ $1` {
		t.Errorf("mdSafe: %q", got)
	}
	if got := mdCode("a`b"); got != "a\\`b" {
		t.Errorf("mdCode: %q", got)
	}
}

func TestLastFinished(t *testing.T) {
	t.Parallel()
	atts := []runmodel.AttemptRecord{{N: 1, Outcome: executor.OutcomeFailed}, {N: 2, Outcome: executor.OutcomeSucceeded}, {N: 3}}
	if a := lastFinished(atts); a == nil || a.N != 2 {
		t.Errorf("with an attempt in progress: %+v", a)
	}
	if a := lastFinished(atts[2:]); a != nil {
		t.Errorf("none finished: %+v", a)
	}
}

// reportRun runs a one-task shell workflow in process and returns its
// state directory and run id.
func reportRun(t *testing.T) (state, id string) {
	t.Helper()
	dir := t.TempDir()
	state = filepath.Join(dir, "state")
	wf := filepath.Join(dir, "wf.yaml")
	os.WriteFile(wf, []byte("version: v1\nname: f\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n"), 0o644)
	var out, errb bytes.Buffer
	if code := Run(context.Background(), []string{"run", wf, "--state-dir", state}, &out, &errb); code != 0 {
		t.Fatalf("run: %d %s %s", code, out.String(), errb.String())
	}
	return state, regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out.String())[1]
}

// An event committed by another process while the report reads is in
// neither its journal head nor its decisions: everything comes from one
// snapshot. The next report has it.
func TestReportReadsOneSnapshot(t *testing.T) {
	state, id := reportRun(t)
	report := func() string {
		var out, errb bytes.Buffer
		if code := Run(context.Background(), []string{"report", id, "--state-dir", state}, &out, &errb); code != 0 {
			t.Fatalf("report: %d %s", code, errb.String())
		}
		return out.String()
	}
	first := report()
	called := false
	reportRead = func(run string) {
		called = true
		other, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if err := other.AppendRunEvent(context.Background(), run, "run.limits",
			map[string]any{"max_agent_runs": map[string]any{"old": nil, "new": 9}, "operator_reason": "later"}, time.Now()); err != nil {
			t.Errorf("append while the report reads: %v", err)
		}
	}
	t.Cleanup(func() { reportRead = nil })
	during := report()
	if !called || during != first {
		t.Errorf("a write during the report changed it (hook called: %v):\n%s\n---\n%s", called, first, during)
	}
	reportRead = nil
	if after := report(); after == first || !strings.Contains(after, "set run limits: agent runs none → 9 | later") {
		t.Errorf("the next report lacks the event:\n%s", after)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// A report that cannot be written to stdout is a failure.
func TestReportWriteFailure(t *testing.T) {
	t.Parallel()
	state, id := reportRun(t)
	var errb bytes.Buffer
	code := Run(context.Background(), []string{"report", id, "--state-dir", state}, failingWriter{}, &errb)
	if code != 1 || !strings.Contains(errb.String(), "the report of run "+id+" could not be written: disk full") {
		t.Errorf("write failure: %d %s", code, errb.String())
	}
}
