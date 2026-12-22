package verify

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
	"github.com/gogol-ai/gogol/internal/worktree"
)

func parse(t *testing.T, y string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\ntasks:\n" + y))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

const defsWF = `
  - id: tests
    executor: shell
    command: "true"
    writes: ["*_test.go"]
  - id: implement
    executor: shell
    command: "true"
    depends_on: [tests]
    protected_files: ["**/*_test.go"]
    env: [HOME]
    checks:
      - {name: vet, command: "go vet ./..."}
      - {name: tests, command: "go test ./..."}
`

func kinds(items []Item) string {
	var b []string
	for _, it := range items {
		b = append(b, it.Task+"|"+it.What+"|"+it.Recorded+"|"+it.Now)
	}
	return strings.Join(b, "\n")
}

func TestCompareDefinitions(t *testing.T) {
	t.Parallel()
	trusted := parse(t, defsWF)
	if d := CompareDefinitions(trusted, parse(t, defsWF), ""); len(d) != 0 {
		t.Fatalf("identical: %s", kinds(d))
	}
	cases := []struct {
		name, from, to, want string
	}{
		{"command replaced", `{name: tests, command: "go test ./..."}`, `{name: tests, command: "true"}`, "implement|definition check tests|true|go test ./..."},
		{"protected removed", `    protected_files: ["**/*_test.go"]` + "\n", "", "implement|definition protected_files|none|**/*_test.go"},
		{"check removed", `      - {name: vet, command: "go vet ./..."}` + "\n", "", "implement|definition check vet|absent|go vet ./..."},
		{"check added", `      - {name: tests, command: "go test ./..."}` + "\n", `      - {name: tests, command: "go test ./..."}` + "\n" + `      - {name: extra, command: "true"}` + "\n", "implement|definition check extra|true|absent"},
		{"env emptied", "env: [HOME]", "env: []", "implement|definition env|[]|HOME"},
		{"writes changed", `writes: ["*_test.go"]`, `writes: ["*"]`, "tests|definition writes|*|*_test.go"},
	}
	for _, c := range cases {
		snap := parse(t, strings.Replace(defsWF, c.from, c.to, 1))
		d := CompareDefinitions(trusted, snap, "")
		if len(d) != 1 || kinds(d) != c.want || d[0].Contrib != Mismatch || d[0].Count != CountDefinition {
			t.Errorf("%s: %s", c.name, kinds(d))
		}
	}
	// A task added to the snapshot.
	snap := parse(t, defsWF+"  - {id: extra, executor: shell, command: \"true\"}\n")
	if d := CompareDefinitions(trusted, snap, ""); kinds(d) != "extra|definition task|defined|absent" {
		t.Errorf("task added: %s", kinds(d))
	}
	// Flags written into the snapshot are not compared.
	snap = parse(t, defsWF)
	snap.Worktree, snap.Sandbox = true, true
	if d := CompareDefinitions(trusted, snap, ""); len(d) != 0 {
		t.Errorf("flags: %s", kinds(d))
	}
	// --task restricts the comparison.
	snap = parse(t, strings.Replace(defsWF, `writes: ["*_test.go"]`, `writes: ["*"]`, 1))
	if d := CompareDefinitions(trusted, snap, "implement"); len(d) != 0 {
		t.Errorf("only implement: %s", kinds(d))
	}
}

// fixture builds a Plan for records tests: tasks tests (no checks) and
// implement (two checks), both Succeeded, with consistent events.
type fixture struct {
	p   *Plan
	wf  *workflow.Workflow
	evs []map[string]any
}

func ip(n int) *int { return &n }

func newFixture(t *testing.T) *fixture {
	t.Helper()
	wf := parse(t, defsWF)
	snap, _ := json.Marshal(wf)
	sum := sha256.Sum256(snap)
	digest := hex.EncodeToString(sum[:])
	p := &Plan{
		Run:      runmodel.RunRecord{ID: "r", Status: runmodel.RunSucceeded, Snapshot: snap, SHA256: digest},
		Snapshot: wf,
		States:   map[string]runmodel.TaskState{"tests": runmodel.Succeeded, "implement": runmodel.Succeeded},
		Attempts: map[string][]runmodel.AttemptRecord{
			"tests":     {{ID: 1, TaskID: "tests", N: 1, Outcome: executor.OutcomeSucceeded, ExitCode: ip(0), Verdict: runmodel.VerdictPass, TreeSHA256: "t1", CommitSHA: "c1", CommitNew: true}},
			"implement": {{ID: 2, TaskID: "implement", N: 1, Outcome: executor.OutcomeSucceeded, ExitCode: ip(0), Verdict: runmodel.VerdictPass, TreeSHA256: "t2", CommitSHA: "c2", CommitNew: true}},
		},
		Checks: map[int64][]runmodel.CheckRecord{2: {
			{N: 1, Name: "vet", Command: "go vet ./...", Outcome: executor.OutcomeSucceeded, ExitCode: ip(0)},
			{N: 2, Name: "tests", Command: "go test ./...", Outcome: executor.OutcomeSucceeded, ExitCode: ip(0)},
		}},
		Inputs: map[int64][]InputCopy{},
	}
	f := &fixture{p: p, wf: wf}
	f.evs = []map[string]any{
		{"_type": "run.created", "sha256": digest},
		{"_type": "task.running", "_task": "tests", "attempt": 1},
		{"_type": "task.succeeded", "_task": "tests", "attempt": 1, "outcome": "succeeded", "verdict": "pass", "tree_sha256": "t1", "commit": "c1"},
		{"_type": "task.running", "_task": "implement", "attempt": 1},
		{"_type": "task.succeeded", "_task": "implement", "attempt": 1, "outcome": "succeeded", "verdict": "pass", "tree_sha256": "t2", "commit": "c2",
			"checks": []any{map[string]any{"name": "vet", "outcome": "succeeded", "exit_code": 0}, map[string]any{"name": "tests", "outcome": "succeeded", "exit_code": 0}}},
		{"_type": "run.succeeded"},
	}
	return f
}

// build turns the fixture's events into journal entries and parsed events.
func (f *fixture) build() []Decision {
	var es []journal.Entry
	for i, m := range f.evs {
		c := map[string]any{}
		for k, v := range m {
			if !strings.HasPrefix(k, "_") {
				c[k] = v
			}
		}
		b, _ := json.Marshal(c)
		e := journal.Entry{Seq: int64(i + 1), RunID: "r", Type: m["_type"].(string), Payload: b, At: "x"}
		if task, ok := m["_task"].(string); ok {
			e.TaskID = &task
		}
		es = append(es, e)
	}
	f.p.Entries, f.p.Events = es, EventsOf(es)
	return Decisions(f.p.Events)
}

func (f *fixture) records(only string) []Item {
	d := f.build()
	var out []Item
	for _, it := range CheckRecords(f.p, f.wf, d, only) {
		if it.Contrib != Neutral || it.Kind != KindNote {
			if it.Kind == KindOK {
				continue
			}
			out = append(out, it)
		}
	}
	return out
}

func TestCheckRecords(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if got := f.records(""); len(got) != 0 {
		t.Fatalf("untouched: %s", kinds(got))
	}

	// A check row edited without the journal.
	f = newFixture(t)
	f.p.Checks[2][1].Outcome, f.p.Checks[2][1].ExitCode = executor.OutcomeFailed, ip(1)
	got := f.records("")
	if len(got) != 2 || !strings.Contains(kinds(got), "implement|record check tests|tests pass 0|fail 1") || got[0].Count != CountRecord {
		t.Errorf("row edited: %s", kinds(got))
	}

	// A check row deleted.
	f = newFixture(t)
	f.p.Checks[2] = f.p.Checks[2][:1]
	got = f.records("")
	if !strings.Contains(kinds(got), "implement|record check tests|absent|defined") {
		t.Errorf("row deleted: %s", kinds(got))
	}
	for _, it := range got {
		if it.What == "record check tests" && it.Recorded == "absent" && it.Kind != KindNotRecorded {
			t.Errorf("not recorded kind: %+v", it)
		}
	}

	// Row and event edited consistently: no record mismatch (left to the
	// re-run and the saved head).
	f = newFixture(t)
	f.p.Checks[2][1].ExitCode = ip(3)
	f.evs[4]["checks"] = []any{map[string]any{"name": "vet", "outcome": "succeeded", "exit_code": 0}, map[string]any{"name": "tests", "outcome": "succeeded", "exit_code": 3}}
	if got := f.records(""); len(got) != 0 {
		t.Errorf("consistent edit: %s", kinds(got))
	}

	// The snapshot bytes changed.
	f = newFixture(t)
	f.p.Run.Snapshot = append(bytes.Clone(f.p.Run.Snapshot), ' ')
	if got := f.records(""); len(got) != 1 || got[0].What != "snapshot" || got[0].Contrib != Mismatch {
		t.Errorf("snapshot: %s", kinds(got))
	}

	// A tree hash and a commit replaced in the row.
	f = newFixture(t)
	f.p.Attempts["implement"][0].TreeSHA256, f.p.Attempts["implement"][0].CommitSHA = "tX", "cX"
	if got := f.records(""); !strings.Contains(kinds(got), "record tree") || !strings.Contains(kinds(got), "record commit") {
		t.Errorf("tree, commit: %s", kinds(got))
	}

	// A succeeded run with a task that is not Succeeded.
	f = newFixture(t)
	f.p.States["tests"] = runmodel.Failed
	if got := f.records(""); !strings.Contains(kinds(got), "tests|state|failed|succeeded run") {
		t.Errorf("state: %s", kinds(got))
	}

	// An input copy altered after its record.
	f = newFixture(t)
	f.p.Inputs[2] = []InputCopy{{Name: "spec", Producer: "tests", Recorded: "aaa", Now: "bbb"}}
	if got := f.records(""); !strings.Contains(kinds(got), "implement|input spec|aaa|bbb") {
		t.Errorf("input: %s", kinds(got))
	}

	// --task restricts the per-task part.
	f = newFixture(t)
	f.p.Checks[2][1].Outcome = executor.OutcomeFailed
	if got := f.records("tests"); len(got) != 0 {
		t.Errorf("only tests: %s", kinds(got))
	}
}

func TestApprovedByOperator(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.p.Checks[2] = nil
	f.p.Attempts["implement"][0].Verdict = runmodel.VerdictHuman
	f.p.Attempts["implement"][0].CommitSHA = "c2"
	f.evs[4] = map[string]any{"_type": "task.needs_human", "_task": "implement", "attempt": 1, "outcome": "succeeded", "verdict": "human", "tree_sha256": "t2"}
	f.evs = append(f.evs[:5], map[string]any{"_type": "run.needs_human"}, map[string]any{"_type": "run.running"},
		map[string]any{"_type": "task.approved", "_task": "implement", "tree_sha256": "t2", "commit": "c2", "commit_new": true}, map[string]any{"_type": "run.succeeded"})
	d := f.build()
	if len(d) != 2 || !d[1].Approved || d[1].Finish != 4 || d[1].Attempt != 1 {
		t.Fatalf("decisions: %+v", d)
	}
	items := CheckRecords(f.p, f.wf, d, "")
	found := false
	for _, it := range items {
		if it.Contrib != Neutral {
			t.Errorf("not neutral: %+v", it)
		}
		found = found || strings.Contains(it.Detail, "approved by the operator")
	}
	if !found {
		t.Errorf("no approval note: %s", kinds(items))
	}
}

func TestReviewRecords(t *testing.T) {
	t.Parallel()
	mk := func(rev *runmodel.ReviewRecord, verdict string) []Item {
		f := newFixture(t)
		f.wf.Tasks[1].Review = &workflow.Review{}
		f.p.Attempts["implement"][0].Review = rev
		if verdict != "" {
			f.evs[4]["review_verdict"] = verdict
		}
		d := f.build()
		var out []Item
		for _, it := range CheckRecords(f.p, f.wf, d, "") {
			if it.What == "review" {
				out = append(out, it)
			}
		}
		return out
	}
	ok := mk(&runmodel.ReviewRecord{Verdict: runmodel.VerdictPass, TreeSHA256: "t2"}, "pass")
	if len(ok) != 1 || ok[0].Kind != KindOK {
		t.Errorf("review ok: %+v", ok)
	}
	other := mk(&runmodel.ReviewRecord{Verdict: runmodel.VerdictPass, TreeSHA256: "tZ"}, "pass")
	if len(other) != 1 || other[0].Contrib != Mismatch || !strings.Contains(other[0].Detail, "another tree") ||
		!strings.Contains(other[0].Recorded, "tZ") || !strings.Contains(other[0].Now, "t2") {
		t.Errorf("review of another tree: %+v", other)
	}
	none := mk(&runmodel.ReviewRecord{Verdict: runmodel.VerdictPass, TreeSHA256: "t2"}, "")
	if len(none) != 1 || none[0].Contrib != Mismatch || !strings.Contains(none[0].Detail, "journal does not record the review") {
		t.Errorf("reviewer not in the journal: %+v", none)
	}
}

func o(outcome executor.Outcome, exit int) Outcome {
	if outcome == executor.OutcomeTimeout || outcome == executor.OutcomeInfraError {
		return Outcome{Outcome: outcome}
	}
	return Outcome{Outcome: outcome, Exit: &exit}
}

func TestClassifyExhaustive(t *testing.T) {
	t.Parallel()
	pass, fail1, fail2 := o(executor.OutcomeSucceeded, 0), o(executor.OutcomeFailed, 1), o(executor.OutcomeFailed, 2)
	timeout, infra := o(executor.OutcomeTimeout, 0), o(executor.OutcomeInfraError, 0)
	all := []Outcome{pass, fail1, fail2, timeout, infra}
	for _, rec := range []Outcome{pass, fail1} {
		for _, first := range all {
			if !NeedsRerun(rec, first) {
				k, c, n := Classify(rec, first, nil)
				switch {
				case !first.ran():
					if k != KindCouldNotRun || c != Unverifiable || n != CountCouldNotRun {
						t.Errorf("%v/%v: %s", rec, first, k)
					}
				case k != KindReproduced || c != Neutral:
					t.Errorf("%v/%v: %s", rec, first, k)
				}
				continue
			}
			for _, second := range all {
				k, c, _ := Classify(rec, first, &second)
				var want string
				var wc Contribution
				switch {
				case !second.ran():
					want, wc = KindCouldNotRun, Unverifiable
				case !same(first, second):
					want, wc = KindFlaky, Unverifiable
				case rec.passed() && !first.passed():
					want, wc = KindDiverged, Mismatch
				case !rec.passed() && first.passed():
					want, wc = KindFailNowPasses, Neutral
				default:
					want, wc = KindExitDiffers, Neutral
				}
				if k != want || c != wc {
					t.Errorf("rec %s first %s second %s: %s (%d), want %s", rec.Text(), first.Text(), second.Text(), k, c, want)
				}
			}
		}
	}
	// Spot checks of the spec's scenarios.
	if k, _, _ := Classify(pass, fail1, &fail1); k != KindDiverged {
		t.Errorf("diverged: %s", k)
	}
	if k, _, _ := Classify(pass, fail1, &pass); k != KindFlaky {
		t.Errorf("flaky: %s", k)
	}
	if k, _, _ := Classify(fail1, pass, &pass); k != KindFailNowPasses {
		t.Errorf("fail now passes: %s", k)
	}
	if k, _, _ := Classify(fail1, fail2, &fail2); k != KindExitDiffers {
		t.Errorf("exit differs: %s", k)
	}
}

func TestVerdict(t *testing.T) {
	t.Parallel()
	r := &Report{RunStatus: runmodel.RunSucceeded}
	if r.Result() != runmodel.VerifyVerified {
		t.Error("empty")
	}
	item := func(kind string) Item {
		k, c, n := kind, Neutral, ""
		switch kind {
		case KindDiverged:
			c, n = Mismatch, CountDiverged
		case KindCouldNotRun:
			c, n = Unverifiable, CountCouldNotRun
		case KindFlaky:
			c, n = Unverifiable, CountFlaky
		case KindFailNowPasses:
			n = CountFailNowPasses
		}
		return Item{Kind: k, Contrib: c, Count: n}
	}
	for _, c := range []struct {
		kinds []string
		want  string
	}{
		{[]string{KindDiverged, KindCouldNotRun}, runmodel.VerifyMismatch},
		{[]string{KindFlaky}, runmodel.VerifyUnverifiable},
		{[]string{KindFailNowPasses}, runmodel.VerifyVerified},
	} {
		r := &Report{RunStatus: runmodel.RunSucceeded}
		for _, k := range c.kinds {
			r.Add(item(k))
		}
		if r.Result() != c.want {
			t.Errorf("%v: %s", c.kinds, r.Result())
		}
	}
}

func ev(typ, task string, kv ...any) Event {
	p := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		p[kv[i].(string)] = kv[i+1]
	}
	return Event{Type: typ, Task: task, P: p}
}

func TestBoundary(t *testing.T) {
	t.Parallel()
	evs := []Event{
		ev("run.created", ""),
		ev("task.running", "tests", "attempt", 1.0),
		ev("task.succeeded", "tests", "attempt", 1.0, "outcome", "succeeded"),
		ev("task.running", "implement", "attempt", 1.0),
		ev("task.succeeded", "implement", "attempt", 1.0, "outcome", "succeeded"),
	}
	for i := range evs {
		evs[i].Index = i
	}
	decs := []Decision{{Task: "tests", Attempt: 1, Event: 2, Finish: 2}, {Task: "implement", Attempt: 1, Event: 4, Finish: 4}}
	commits := map[string]string{"tests": "A", "implement": "B"}
	rs := Ranges(evs, decs, func(string) bool { return true }, func(d Decision) string { return commits[d.Task] }, "BASE", "TIP")
	if len(rs) != 2 || rs[0].From != "BASE" || rs[0].To != "A" || rs[1].From != "A" || rs[1].To != "B" || rs[1].FromEvent != 2 {
		t.Fatalf("ranges: %+v", rs)
	}
	// A task without a commit ends at the target.
	commits["implement"] = ""
	if rs := Ranges(evs, decs, func(string) bool { return true }, func(d Decision) string { return commits[d.Task] }, "BASE", "TIP"); rs[1].To != "TIP" {
		t.Errorf("no commit: %+v", rs[1])
	}

	rules := guard.Rules{Protected: []string{"**/*_test.go"}, Writes: []string{"*.go"}}
	ch := func(p string, st byte) worktree.RawChange {
		return worktree.RawChange{Path: p, Status: st, OldID: "1", NewID: "2"}
	}
	strict := Attribute(evs, 2, 4, "implement")
	if !strict.Strict() {
		t.Fatalf("strict: %+v", strict)
	}
	got := Judge("implement", rules, []worktree.RawChange{ch("parse_test.go", 'M')}, "", strict)
	if len(got) != 1 || got[0].Kind != KindViolation || got[0].Now != "parse_test.go modified" || got[0].Detail != "(protected)" || got[0].Contrib != Mismatch {
		t.Errorf("violation: %+v", got)
	}
	// Another task's attempt in the range.
	shared := Attribute(evs, 0, 4, "implement")
	got = Judge("implement", rules, []worktree.RawChange{ch("parse_test.go", 'M')}, "", shared)
	if got[0].Kind != KindUnattributed || !strings.Contains(got[0].Detail, "tests") || got[0].Contrib != Unverifiable {
		t.Errorf("unattributed: %+v", got)
	}
	// A stop and resume in the range.
	resumed := append(append([]Event{}, evs[:3]...), ev("run.interrupted", ""), ev("run.running", ""), evs[3], evs[4])
	got = Judge("implement", rules, []worktree.RawChange{ch("parse_test.go", 'M')}, "", Attribute(resumed, 2, 6, "implement"))
	if got[0].Kind != KindUnattributed || !strings.Contains(got[0].Detail, "stopped and resumed") {
		t.Errorf("resumed: %+v", got)
	}
	// Outside writes, outside the subdirectory, all allowed.
	got = Judge("implement", rules, []worktree.RawChange{ch("sub/x.txt", 'A')}, "sub", strict)
	if got[0].Kind != KindViolation || got[0].Detail != "(outside_writes)" || got[0].Now != "x.txt created" {
		t.Errorf("outside writes: %+v", got)
	}
	got = Judge("implement", rules, []worktree.RawChange{ch("other/x.txt", 'A'), ch("sub/a.go", 'M')}, "sub", strict)
	if len(got) != 2 || got[0].Kind != KindHeld || got[0].Now != "1 path" || got[1].Kind != KindNote || !strings.Contains(got[1].Detail, "outside the working directory") {
		t.Errorf("held and note: %+v", got)
	}
}

func TestRender(t *testing.T) {
	t.Parallel()
	r := &Report{RunID: "r", RunStatus: runmodel.RunSucceeded, Order: []string{"tests", "implement"},
		Header: []string{"Journal:   ok, 5 events, head h", "Workflow:  wf.yaml at base b (sha256 s): snapshot matches", "Target:    branch gogol/r tip t   Sandbox: none"}}
	r.Add(Item{Task: "implement", What: "check vet", Recorded: "pass 0", Now: "pass 0", Kind: KindReproduced, Detail: "at t", Count: CountReproduced})
	r.Add(Item{Task: "tests", What: "boundary", Now: "1 path", Kind: KindHeld})
	var b bytes.Buffer
	r.Render(&b)
	want := `Journal:   ok, 5 events, head h
Workflow:  wf.yaml at base b (sha256 s): snapshot matches
Target:    branch gogol/r tip t   Sandbox: none
TASK       ITEM       RECORDED  NOW     RESULT
tests      boundary   -         1 path  held
implement  check vet  pass 0    pass 0  reproduced  at t
verify: verified: 1 reproduced (run succeeded)
`
	if b.String() != want {
		t.Errorf("verified:\n%s\nwant:\n%s", b.String(), want)
	}

	// A mismatch, with --task and an appended event.
	r.Task, r.Appended, r.JournalLine = "implement", true, "Journal: 6 events, head x"
	for i := 0; i < 3; i++ {
		r.Add(Item{Task: "implement", What: "check t", Kind: KindReproduced, Count: CountReproduced})
	}
	r.Add(Item{Task: "implement", What: "check tests", Recorded: "pass 0", Now: "fail 1 / fail 1", Kind: KindDiverged, Contrib: Mismatch, Count: CountDiverged})
	b.Reset()
	r.Render(&b)
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if lines[len(lines)-2] != "verify: not verified: 4 reproduced, 1 diverged (run succeeded, task implement)" || lines[len(lines)-1] != "Journal: 6 events, head x" {
		t.Errorf("mismatch:\n%s", b.String())
	}

	// Cannot verify, a run without a worktree.
	r = &Report{RunStatus: runmodel.RunSucceeded, Header: []string{"Target:    none"}}
	r.Add(Item{What: "checks", Kind: KindCannotVerify, Contrib: Unverifiable, Detail: "checks not re-run: the run has no commits; commit its results and give --at COMMIT"})
	b.Reset()
	r.Render(&b)
	if !strings.Contains(b.String(), "give --at COMMIT") || !strings.HasSuffix(b.String(), "verify: cannot verify: nothing compared (run succeeded)\n") {
		t.Errorf("cannot verify:\n%s", b.String())
	}
	if c := CountsText(map[string]int{CountRecord: 2, CountViolations: 1}); c != "1 violation, 2 record mismatches" {
		t.Errorf("counts: %s", c)
	}
}

// Probe definition compared.
func TestCompareDefinitionsDoneIf(t *testing.T) {
	t.Parallel()
	const base = `
  - {id: build, executor: shell, command: "true"}
  - {id: publish, executor: shell, command: "true", done_if: {command: "test -f m", timeout: 30s}}
`
	trusted := parse(t, base)
	if d := CompareDefinitions(trusted, parse(t, base), ""); len(d) != 0 {
		t.Fatalf("identical: %s", kinds(d))
	}
	for _, c := range []struct{ name, from, to, want string }{
		{"timeout changed", "timeout: 30s", "timeout: 10s", "publish|definition done_if timeout|10s|30s"},
		{"command changed", `command: "test -f m"`, `command: "true"`, "publish|definition done_if|true|test -f m"},
		{"probe removed", `, done_if: {command: "test -f m", timeout: 30s}`, "", "publish|definition done_if|absent|test -f m"},
		{"probe added", `command: "true"}`, `command: "true", done_if: {command: "x"}}`, "build|definition done_if|x|absent"},
	} {
		d := CompareDefinitions(trusted, parse(t, strings.Replace(base, c.from, c.to, 1)), "")
		if len(d) != 1 || kinds(d) != c.want || d[0].Contrib != Mismatch || d[0].Count != CountDefinition {
			t.Errorf("%s: %s", c.name, kinds(d))
		}
	}
}
