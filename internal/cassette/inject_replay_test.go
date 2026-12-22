package cassette

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/procrun"
)

// injectedSample is a format 2 cassette with an injected fault at a:1
// (no prompt), the recorded attempt now a:2, and b:1 untouched.
func injectedSample(t *testing.T) *Cassette {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cas")
	p := sha256Hex([]byte("p"))
	rec := func(task string, n int, injected string) string {
		s := `{"task":"` + task + `","attempt":` + itoa(n) + `,"iteration":1,"replayable":true,"end":{"kind":"exit","exit_code":0},"delta_paths":0`
		if injected != "" {
			return s + `,"injected":"` + injected + `"}`
		}
		return s + `,"prompt_sha256":"` + p + `"}`
	}
	files := map[string][]byte{WorkflowName: []byte(`{"name":"wf"}`)}
	for _, r := range []struct {
		task     string
		n        int
		injected string
	}{{"a", 1, "stall"}, {"a", 2, ""}, {"b", 1, ""}} {
		d := recordingDir(r.task, r.n, false)
		files[d+"/recording.json"] = []byte(rec(r.task, r.n, r.injected))
		files[d+"/stdout.log"] = []byte("out\n")
		files[d+"/stderr.log"] = nil
		files[d+"/delta.json"] = []byte("[]")
		if r.injected == "" {
			files[d+"/prompt.md"] = []byte("p")
		}
	}
	m := &Manifest{Format: FormatDerived, SourceRun: "r1", Workflow: "wf", BaseCommit: "abc",
		Recordings: []RecordingRef{
			{Task: "a", Attempt: 1, Dir: "attempts/a.1", Replayable: true, Injected: "stall"},
			{Task: "a", Attempt: 2, Dir: "attempts/a.2", Replayable: true},
			{Task: "b", Attempt: 1, Dir: "attempts/b.1", Replayable: true}},
		Injections: []Injection{{Task: "a", Attempt: 1, Kind: "stall", Mode: "insert", From: "x"}}}
	if _, err := Write(dir, m, files); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func replayOne(t *testing.T, r *Replayer, task string, n int, prompt string) executor.Result {
	t.Helper()
	dir := t.TempDir()
	req := executor.Request{TaskID: task, Attempt: n, Iteration: 1, WorkDir: t.TempDir(),
		StdoutPath: filepath.Join(dir, "stdout"), StderrPath: filepath.Join(dir, "stderr")}
	return r.Replay(context.Background(), req, prompt, procrun.Command{}).Result
}

// An injected recording's prompt is never compared; a later
// attempt of the same task is served with its drift marked expected;
// another task stays strict.
func TestReplayPromptAfterInjection(t *testing.T) {
	c := injectedSample(t)
	r, err := NewReplayer(c, Values{Worktree: "/w", State: "/s", Repo: "/r", Home: "/h", Run: "run"}, "/s", false, gitrepo.New())
	if err != nil {
		t.Fatal(err)
	}
	if res := replayOne(t, r, "a", 1, "anything"); res.Outcome != executor.OutcomeSucceeded || res.Agent.PromptDrift != nil {
		t.Fatalf("injected attempt: %+v", res)
	}
	res := replayOne(t, r, "a", 2, "p plus an earlier-attempts block")
	if res.Outcome != executor.OutcomeSucceeded || res.Agent.PromptDrift == nil || !res.Agent.PromptDrift.Expected {
		t.Fatalf("attempt after the injection: %+v", res)
	}
	if got := r.ExpectedDrifts(); len(got) != 1 || !strings.Contains(got[0], "task a attempt 2") || len(r.Drifts()) != 0 {
		t.Fatalf("drifts: expected %q, accepted %q", got, r.Drifts())
	}
	if res := replayOne(t, r, "b", 1, "edited"); res.Outcome != executor.OutcomeInfraError || !strings.Contains(res.Error, "cassette stale") {
		t.Fatalf("other task: %+v", res)
	}
	if res := replayOne(t, r, "a", 2, "p"); res.Agent.PromptDrift != nil {
		t.Fatalf("unchanged prompt: %+v", res)
	}
}
