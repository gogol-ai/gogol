package cassette

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func builtinSpec(t *testing.T, name string) string {
	t.Helper()
	r, err := runner.New("", "").Resolve(name)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(r.Spec)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// claudeReply is a recorded claude stream with a verdict line.
func claudeReply(session string) string {
	return `{"type":"system","subtype":"init","session_id":"` + session + `"}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"text","text":"working"}]},"session_id":"` + session + `"}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"result":"done\n{\"verdict\":\"pass\",\"reason\":\"ok\"}","session_id":"` + session + `","total_cost_usd":0.01}` + "\n"
}

type sampleTask struct {
	id     string
	runner string
	deps   []string
	n      int // recorded attempts; the last succeeds, the others end unmet
}

// injectSource writes a cassette of a run with the given agent tasks, each
// with n attempts in iteration 1 (max_attempts 3, max_rate_limit_wait 1h,
// verdict required, rollback task_start), and returns it opened.
func injectSource(t *testing.T, mutate func(*workflow.Workflow), tasks ...sampleTask) *Cassette {
	t.Helper()
	return injectSourceWith(t, mutate, nil, tasks...)
}

// injectSourceWith is injectSource whose manifest edit changes before the
// cassette is written.
func injectSourceWith(t *testing.T, mutate func(*workflow.Workflow), edit func(*Manifest), tasks ...sampleTask) *Cassette {
	t.Helper()
	return injectSourceFiles(t, mutate, func(m *Manifest, _ map[string][]byte) {
		if edit != nil {
			edit(m)
		}
	}, tasks...)
}

// injectSourceFiles is injectSourceWith whose edit may change the files too.
func injectSourceFiles(t *testing.T, mutate func(*workflow.Workflow), edit func(*Manifest, map[string][]byte), tasks ...sampleTask) *Cassette {
	t.Helper()
	wf := workflow.Workflow{Name: "wf", MaxParallel: 1}
	for _, st := range tasks {
		wf.Tasks = append(wf.Tasks, workflow.Task{ID: st.id, Executor: workflow.ExecutorAgent, DependsOn: st.deps,
			Config: map[string]string{runner.ConfigRunnerSpec: builtinSpec(t, st.runner)}, MaxAttempts: 3,
			MaxRateLimitWait: time.Hour, Verdict: workflow.VerdictRequired, Rollback: workflow.RollbackTaskStart})
	}
	if mutate != nil {
		mutate(&wf)
	}
	raw, _ := json.Marshal(wf)
	files := map[string][]byte{WorkflowName: raw}
	m := &Manifest{Format: Format, SourceRun: "r1", Workflow: "wf", BaseCommit: "abc", Expected: Expected{Status: "succeeded"}}
	ended := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for _, st := range tasks {
		for n := 1; n <= st.n; n++ {
			d := recordingDir(st.id, n, false)
			rec := Recording{Task: st.id, Attempt: n, Iteration: 1, Replayable: true, End: &End{Kind: EndExit, ExitCode: intPtr(0)},
				EndedAt: ended, PromptSHA256: sha256Hex([]byte("p")), DeltaPaths: intPtr(0)}
			b, _ := json.MarshalIndent(rec, "", "  ")
			files[d+"/recording.json"] = b
			files[d+"/prompt.md"] = []byte("p")
			files[d+"/stdout.log"] = []byte(claudeReply("s-" + st.id))
			files[d+"/stderr.log"] = nil
			files[d+"/delta.json"] = []byte("[]")
			m.Recordings = append(m.Recordings, RecordingRef{Task: st.id, Attempt: n, Dir: d, Replayable: true})
			x := ExpectedAttempt{Task: st.id, Attempt: n, Agent: true, Outcome: "succeeded", Verdict: "pass", Tree: strings.Repeat("1", 64)}
			if n < st.n {
				x.Outcome, x.Class, x.Verdict = "failed", "unmet", "fail"
			}
			if n > 1 {
				x.RollbackFrom, x.RollbackBefore, x.RollbackAfter = n-1, strings.Repeat("9", 64), strings.Repeat("0", 64)
			}
			m.Expected.Attempts = append(m.Expected.Attempts, x)
		}
	}
	if edit != nil {
		edit(m, files)
	}
	dir := filepath.Join(t.TempDir(), "src")
	if _, err := Write(dir, m, files); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func inject(t *testing.T, c *Cassette, o InjectOptions) (*Cassette, error) {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "dst")
	if _, err := Inject(c, dst, o); err != nil {
		if _, serr := os.Stat(dst); serr == nil {
			t.Errorf("a refused injection left %s", dst)
		}
		return nil, err
	}
	out, err := Open(dst)
	if err != nil {
		t.Fatalf("the injected cassette does not open: %v", err)
	}
	return out, nil
}

func refusedWith(t *testing.T, err error, part string) {
	t.Helper()
	var ref *RefusedError
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), part) {
		t.Fatalf("want a refusal with %q, got %v", part, err)
	}
}

// Each template read with the built-in claude mapping gives the
// class of its kind and, for rate-limit, the reset.
func TestTemplatesWithClaudeMapping(t *testing.T) {
	var spec runner.Spec
	if err := json.Unmarshal([]byte(builtinSpec(t, "claude")), &spec); err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for kind, want := range map[string]string{FaultRateLimit: "rate_limited", FaultRateLimitNoReset: "rate_limited", FaultOverloaded: "transient"} {
		resp, _ := runner.ParseResponse(spec.Output, templateStream(kind, "s", end.Add(40*time.Minute)))
		if resp.Class != want {
			t.Errorf("%s: class %q, want %q", kind, resp.Class, want)
		}
		at, _ := resp.ResetTime(end)
		if kind == FaultRateLimit && (at == nil || !at.Equal(end.Add(40*time.Minute))) {
			t.Errorf("%s: reset %v", kind, at)
		}
		if kind != FaultRateLimit && at != nil {
			t.Errorf("%s: unexpected reset %v", kind, at)
		}
	}
}

func TestInjectInsertRateLimit(t *testing.T) {
	src := injectSource(t, nil, sampleTask{id: "a", runner: "claude", n: 2}, sampleTask{id: "b", runner: "claude", deps: []string{"a"}, n: 1})
	before, _ := os.ReadFile(filepath.Join(src.Dir, ManifestName))
	c, err := inject(t, src, InjectOptions{Task: "a", Attempt: 2, Mode: ModeInsert, Kind: FaultRateLimit, ResetsIn: 40 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(filepath.Join(src.Dir, ManifestName)); string(after) != string(before) {
		t.Fatal("the source cassette changed")
	}
	m := c.Manifest
	if m.Format != FormatDerived || len(m.Injections) != 1 || m.Injections[0].From != src.ID || m.Injections[0].EndsTask || m.Injections[0].ResetsIn != "40m0s" {
		t.Fatalf("manifest: %+v", m.Injections)
	}
	inj, ok := c.Ref(Key{Task: "a", Attempt: 2})
	if !ok || inj.Injected != FaultRateLimit {
		t.Fatalf("injected ref: %+v", inj)
	}
	rec, _ := c.Recording(inj)
	if rec.PromptSHA256 != "" || rec.End.Kind != EndExit || *rec.End.ExitCode != 1 || rec.Iteration != 1 {
		t.Fatalf("injected recording: %+v", rec)
	}
	moved, ok := c.Ref(Key{Task: "a", Attempt: 3})
	if !ok || moved.Injected != "" {
		t.Fatalf("recorded attempt 2 not moved to 3: %+v", moved)
	}
	if mr, _ := c.Recording(moved); mr.Attempt != 3 {
		t.Fatalf("moved recording says attempt %d", mr.Attempt)
	}
	if b, _ := c.Read("attempts/a.3/stdout.log"); !strings.Contains(string(b), "verdict") {
		t.Fatal("moved stdout")
	}
	x2, _ := expectedAttempt(m.Expected, "a", 2)
	x3, _ := expectedAttempt(m.Expected, "a", 3)
	if x2.Injected != FaultRateLimit || x2.Class != "rate_limited" || x2.WaitSeconds != (40*time.Minute+30*time.Second).Seconds() ||
		x2.RollbackFrom != 1 || x2.RollbackBefore != strings.Repeat("9", 64) {
		t.Fatalf("injected expected: %+v", x2)
	}
	// The recorded attempt now starts with a rollback from the fault that
	// leaves the tree as at the task start.
	if x3.Outcome != "succeeded" || x3.RollbackFrom != 2 || x3.RollbackBefore != strings.Repeat("0", 64) || x3.RollbackAfter != strings.Repeat("0", 64) {
		t.Fatalf("shifted expected: %+v", x3)
	}
	if b1, _ := expectedAttempt(m.Expected, "b", 1); b1.AfterInjection {
		t.Fatal("b marked")
	}

	// A second injection lists both, each with its source.
	c2, err := inject(t, c, InjectOptions{Task: "b", Attempt: 1, Mode: ModeReplace, Kind: FaultCut})
	if err != nil {
		t.Fatal(err)
	}
	if ins := c2.Manifest.Injections; len(ins) != 2 || ins[0].From != src.ID || ins[1].From != c.ID || !ins[1].EndsTask || *ins[1].Exit != 1 {
		t.Fatalf("injections: %+v", ins)
	}
}

func TestInjectReplaceEndsTask(t *testing.T) {
	src := injectSource(t, nil, sampleTask{id: "a", runner: "claude", n: 2}, sampleTask{id: "b", runner: "claude", deps: []string{"a"}, n: 1},
		sampleTask{id: "c", runner: "claude", deps: []string{"b"}, n: 1})
	c, err := inject(t, src, InjectOptions{Task: "a", Attempt: 1, Mode: ModeReplace, Kind: FaultCut, Exit: intPtr(0)})
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := c.Recording(RecordingRef{Dir: "attempts/a.1"})
	out, _ := c.Read("attempts/a.1/stdout.log")
	if rec.Injected != FaultCut || *rec.End.ExitCode != 0 || strings.Contains(string(out), `"type":"result"`) || rec.PromptSHA256 == "" {
		t.Fatalf("cut recording %+v\n%s", rec, out)
	}
	m := c.Manifest
	for _, k := range []struct {
		task string
		n    int
		want bool
	}{{"a", 1, false}, {"a", 2, true}, {"b", 1, true}, {"c", 1, true}} {
		if x, _ := expectedAttempt(m.Expected, k.task, k.n); x.AfterInjection != k.want {
			t.Errorf("%s:%d after_injection %v", k.task, k.n, x.AfterInjection)
		}
	}
	if !m.Injections[0].EndsTask {
		t.Fatal("ends_task")
	}
}

func TestInjectDerivedStreams(t *testing.T) {
	src := injectSource(t, nil, sampleTask{id: "a", runner: "claude", n: 1})
	c, err := inject(t, src, InjectOptions{Task: "a", Attempt: 1, Mode: ModeReplace, Kind: FaultBadLine})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := c.Read("attempts/a.1/stdout.log")
	if !strings.Contains(string(out), "unparsable line") || !strings.Contains(string(out), `"type":"result"`) {
		t.Fatalf("bad-line stream:\n%s", out)
	}
	x, _ := expectedAttempt(c.Manifest.Expected, "a", 1)
	if x.Injected != FaultBadLine || x.Verdict != "pass" || x.Tree == "" {
		t.Fatalf("bad-line keeps the recorded facts: %+v", x)
	}
	c, err = inject(t, src, InjectOptions{Task: "a", Attempt: 1, Mode: ModeReplace, Kind: FaultNoVerdict})
	if err != nil {
		t.Fatal(err)
	}
	out, _ = c.Read("attempts/a.1/stdout.log")
	if strings.Contains(string(out), `verdict`) || !strings.Contains(string(out), `"result":"done"`) {
		t.Fatalf("no-verdict stream:\n%s", out)
	}
	if x, _ := expectedAttempt(c.Manifest.Expected, "a", 1); x.Verdict != "missing" || !c.Manifest.Injections[0].EndsTask {
		t.Fatalf("no-verdict expected: %+v", x)
	}
}

// Every refusal writes nothing.
func TestInjectRefusals(t *testing.T) {
	src := injectSource(t, nil, sampleTask{id: "a", runner: "claude", n: 2}, sampleTask{id: "k", runner: "codex", n: 1})
	for _, tc := range []struct {
		o    InjectOptions
		want string
	}{
		{InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: "boom"}, "unknown fault kind"},
		{InjectOptions{Task: "a", Attempt: 1, Kind: FaultStall}, "exactly one of --insert and --replace"},
		{InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultStall, ResetsIn: time.Minute}, "--resets-in is only for"},
		{InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultRateLimit}, "needs --resets-in"},
		{InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultStall, Exit: intPtr(0)}, "--exit is only for"},
		{InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultBadLine}, "use --replace"},
		{InjectOptions{Task: "zz", Attempt: 1, Mode: ModeInsert, Kind: FaultStall}, "has no task zz"},
		{InjectOptions{Task: "a", Attempt: 5, Mode: ModeInsert, Kind: FaultStall}, "no recording for task a attempt 5"},
		{InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultCut}, "ends the task (a stream without its result line"},
		{InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultRateLimit, ResetsIn: 2 * time.Hour}, "exceeds max_rate_limit_wait"},
		{InjectOptions{Task: "a", Attempt: 2, Mode: ModeReplace, Kind: FaultOverloaded}, "use --insert"},
		{InjectOptions{Task: "k", Attempt: 1, Mode: ModeInsert, Kind: FaultRateLimit, ResetsIn: time.Minute}, "runner codex maps no class rate_limited"},
	} {
		_, err := inject(t, src, tc.o)
		refusedWith(t, err, tc.want)
	}
	// A stall on codex is fine: the process end decides it.
	if _, err := inject(t, src, InjectOptions{Task: "k", Attempt: 1, Mode: ModeInsert, Kind: FaultStall}); err != nil {
		t.Fatalf("codex stall: %v", err)
	}
	// max_attempts: the iteration's counted attempts would not fit.
	tight := injectSource(t, func(w *workflow.Workflow) { w.Tasks[0].MaxAttempts = 2 }, sampleTask{id: "a", runner: "claude", n: 2})
	_, err := inject(t, tight, InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultStall})
	refusedWith(t, err, "recorded attempt 2 of task a could never run")
	// max_agent_runs.
	runs := injectSource(t, func(w *workflow.Workflow) { w.MaxAgentRuns = 2 }, sampleTask{id: "a", runner: "claude", n: 2})
	_, err = inject(t, runs, InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultStall})
	refusedWith(t, err, "max_agent_runs is 2")
	// A target that is not empty.
	dst := t.TempDir()
	os.WriteFile(filepath.Join(dst, "x"), nil, 0o644)
	_, err = Inject(src, dst, InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultStall})
	refusedWith(t, err, "exists and is not empty")
}
