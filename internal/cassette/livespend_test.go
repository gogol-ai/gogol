package cassette

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func f64(v float64) *float64 { return &v }

// meteredSample is a format 3 cassette whose a:1 was stopped at its cap,
// b:1 succeeded with meter notes, c:1 timed out with an excess, and d:1
// was stopped at the run's limit.
func meteredSample(t *testing.T) *Cassette {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cas")
	files := map[string][]byte{WorkflowName: []byte(`{"name":"wf"}`)}
	m := &Manifest{Format: FormatMetered, SourceRun: "r1", Workflow: "wf", BaseCommit: "abc"}
	for _, r := range []struct {
		task string
		end  End
	}{
		{"a", End{Kind: EndSpendStop, SpendStop: &runmodel.SpendStopDetail{Limit: "task", LimitUSD: 0.5, EstimateUSD: 0.52},
			LiveMeter: &runmodel.LiveMeterDetail{ExcessUSD: 0.02}}},
		{"b", End{Kind: EndExit, ExitCode: intPtr(0), LiveMeter: &runmodel.LiveMeterDetail{UnpricedModels: []string{"m-x"}, DiscardedUsageLines: 2}}},
		{"c", End{Kind: EndTimeout, LiveMeter: &runmodel.LiveMeterDetail{ExcessUSD: 1.2}}},
		{"d", End{Kind: EndSpendStop, SpendStop: &runmodel.SpendStopDetail{Limit: "run", LimitUSD: 5, EstimateUSD: 1.5,
			SpentUSD: f64(2), ExcessUSD: f64(0.5), RunningUSD: f64(3)}}},
	} {
		d := recordingDir(r.task, 1, false)
		rec := Recording{Task: r.task, Attempt: 1, Iteration: 1, Replayable: true, End: &r.end, PromptSHA256: sha256Hex([]byte("p")), DeltaPaths: intPtr(0)}
		b, _ := json.Marshal(rec)
		files[d+"/recording.json"] = b
		files[d+"/prompt.md"] = []byte("p")
		files[d+"/stdout.log"] = []byte(`{"type":"assistant"}` + "\n")
		files[d+"/stderr.log"] = nil
		files[d+"/delta.json"] = []byte("[]")
		m.Recordings = append(m.Recordings, RecordingRef{Task: r.task, Attempt: 1, Dir: d, Replayable: true})
	}
	if _, err := Write(dir, m, files); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A recorded spend stop is replayed as recorded, and what the meter said
// (notes, excess) comes back in the result whatever the end; nothing is
// metered.
func TestReplayMeteringData(t *testing.T) {
	c := meteredSample(t)
	r, err := NewReplayer(c, Values{Worktree: "/w", State: "/s", Repo: "/r", Home: "/h", Run: "run"}, "/s", false, gitrepo.New())
	if err != nil {
		t.Fatal(err)
	}
	res := replayOne(t, r, "a", 1, "p")
	if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassBudget || res.Agent.SpendStop == nil ||
		res.Agent.SpendStop.Limit != executor.SpendLimitTask || res.Agent.SpendStop.LimitMicros != 500000 || res.Agent.SpendStop.EstimateMicros != 520000 ||
		!strings.Contains(res.Error, "stopped by gogol") || res.Agent.LiveMeter == nil || res.Agent.LiveMeter.ExcessMicros != 20000 {
		t.Fatalf("spend stop: %+v %+v %+v", res, res.Agent.SpendStop, res.Agent.LiveMeter)
	}
	res = replayOne(t, r, "b", 1, "p")
	if res.Outcome != executor.OutcomeSucceeded || res.Agent.SpendStop != nil || res.Agent.LiveMeter == nil ||
		!slices.Equal(res.Agent.LiveMeter.UnpricedModels, []string{"m-x"}) || res.Agent.LiveMeter.DiscardedLines != 2 || res.Agent.LiveMeter.ExcessMicros != 0 {
		t.Fatalf("notes: %+v %+v", res, res.Agent.LiveMeter)
	}
	res = replayOne(t, r, "c", 1, "p")
	if res.Outcome != executor.OutcomeTimeout || res.Agent.SpendStop != nil || res.Agent.LiveMeter == nil || res.Agent.LiveMeter.ExcessMicros != 1200000 {
		t.Fatalf("timeout with an excess: %+v %+v", res, res.Agent.LiveMeter)
	}
	res = replayOne(t, r, "d", 1, "p")
	if s := res.Agent.SpendStop; s == nil || s.Limit != executor.SpendLimitRun || s.SpentMicros != 2000000 || s.ExcessMicros != 500000 ||
		s.RunningMicros != 3000000 || res.Agent.LiveMeter != nil || !strings.Contains(res.Error, "the run's spend limit 5.00 was passed") {
		t.Fatalf("run limit: %+v %+v", res, s)
	}
}

// meteredInjectSource is injectSource whose a:1 was stopped at its cap
// with an excess of 0.02 (the run's other tasks as given), format 3.
func meteredInjectSource(t *testing.T, mutate func(*workflow.Workflow), tasks ...sampleTask) *Cassette {
	t.Helper()
	return injectSourceFiles(t, mutate, func(m *Manifest, files map[string][]byte) {
		m.Format = FormatMetered
		p := recordingDir("a", 1, false) + "/recording.json"
		var rec Recording
		if err := json.Unmarshal(files[p], &rec); err != nil {
			t.Fatal(err)
		}
		rec.End = &End{Kind: EndSpendStop, SpendStop: &runmodel.SpendStopDetail{Limit: "task", LimitUSD: 0.5, EstimateUSD: 0.52},
			LiveMeter: &runmodel.LiveMeterDetail{ExcessUSD: 0.02}}
		files[p], _ = json.Marshal(rec)
		for i, x := range m.Expected.Attempts {
			if x.Task == "a" && x.Attempt == 1 {
				m.Expected.Attempts[i].Outcome, m.Expected.Attempts[i].Class, m.Expected.Attempts[i].Verdict = "failed", "budget", ""
			}
		}
	}, tasks...)
}

func endOf(t *testing.T, c *Cassette, task string, n int) *End {
	t.Helper()
	ref, ok := c.Ref(Key{Task: task, Attempt: n})
	if !ok {
		t.Fatalf("no recording of %s#%d", task, n)
	}
	rec, err := c.Recording(ref)
	if err != nil {
		t.Fatal(err)
	}
	return rec.End
}

// Replacing a spend-stopped attempt by a fault with another end drops its
// stop and excess (format 2 when nothing else is metered), unless a task
// of the run never started: the recording may have refused it for that
// excess, and the cassette holds no attempt of it. A task whose fate the
// injected fault decides does not count. An insert keeps the stop.
func TestInjectAndMeteringData(t *testing.T) {
	oneAttempt := func(w *workflow.Workflow) {
		for i := range w.Tasks {
			if w.Tasks[i].ID == "a" {
				w.Tasks[i].MaxAttempts = 1
			}
		}
	}
	src := meteredInjectSource(t, oneAttempt, sampleTask{id: "a", runner: "claude", n: 1}, sampleTask{id: "b", runner: "claude", n: 1})
	c, err := inject(t, src, InjectOptions{Task: "a", Attempt: 1, Mode: ModeReplace, Kind: FaultStall})
	if err != nil {
		t.Fatal(err)
	}
	if e := endOf(t, c, "a", 1); c.Manifest.Format != FormatDerived || e.Kind != EndStalled || e.metered() {
		t.Fatalf("replaced: format %d, end %+v", c.Manifest.Format, e)
	}

	// c never started: refused, nothing written.
	src = meteredInjectSource(t, func(w *workflow.Workflow) {
		oneAttempt(w)
		w.Tasks = append(w.Tasks, workflow.Task{ID: "c", Executor: workflow.ExecutorShell, Config: map[string]string{"command": "true"}})
	}, sampleTask{id: "a", runner: "claude", n: 1}, sampleTask{id: "b", runner: "claude", n: 1})
	_, err = inject(t, src, InjectOptions{Task: "a", Attempt: 1, Mode: ModeReplace, Kind: FaultStall})
	refusedWith(t, err, "task c never started: without that excess a replay could start c")

	// c depends on a, whose injected fault ends it: c's fate follows.
	src = meteredInjectSource(t, func(w *workflow.Workflow) {
		oneAttempt(w)
		w.Tasks = append(w.Tasks, workflow.Task{ID: "c", Executor: workflow.ExecutorShell, Config: map[string]string{"command": "true"}, DependsOn: []string{"a"}})
	}, sampleTask{id: "a", runner: "claude", n: 1}, sampleTask{id: "b", runner: "claude", n: 1})
	if _, err := inject(t, src, InjectOptions{Task: "a", Attempt: 1, Mode: ModeReplace, Kind: FaultStall}); err != nil {
		t.Fatalf("dependent of the ended task: %v", err)
	}

	// An insert before the stopped attempt keeps its stop and excess.
	src = meteredInjectSource(t, nil, sampleTask{id: "a", runner: "claude", n: 1}, sampleTask{id: "b", runner: "claude", n: 1})
	c, err = inject(t, src, InjectOptions{Task: "a", Attempt: 1, Mode: ModeInsert, Kind: FaultStall})
	if err != nil {
		t.Fatal(err)
	}
	e := endOf(t, c, "a", 2)
	if c.Manifest.Format != FormatMeteredDerived || e.Kind != EndSpendStop || e.SpendStop == nil || e.LiveMeter == nil || e.LiveMeter.ExcessUSD != 0.02 {
		t.Fatalf("inserted: format %d, moved end %+v", c.Manifest.Format, e)
	}
	if e := endOf(t, c, "a", 1); e.metered() {
		t.Fatalf("the injected attempt has metering data: %+v", e)
	}
}

// rehash keeps a cassette that holds a spend stop metered (format 4) and
// makes one whose metering data was edited away format 2.
func TestRehashMeteringData(t *testing.T) {
	c := meteredSample(t)
	if _, err := Rehash(c.Dir); err != nil {
		t.Fatal(err)
	}
	got, err := Open(c.Dir)
	if err != nil || got.Manifest.Format != FormatMeteredDerived || !got.Manifest.Edited {
		t.Fatalf("rehash: %v, format %d", err, got.Manifest.Format)
	}
	for _, task := range []string{"a", "b", "c", "d"} {
		p := filepath.Join(c.Dir, recordingDir(task, 1, false), recordingName)
		rec := Recording{Task: task, Attempt: 1, Iteration: 1, Replayable: true, End: &End{Kind: EndExit, ExitCode: intPtr(0)},
			PromptSHA256: sha256Hex([]byte("p")), DeltaPaths: intPtr(0)}
		b, _ := json.Marshal(rec)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Rehash(c.Dir); err != nil {
		t.Fatal(err)
	}
	if got, err := Open(c.Dir); err != nil || got.Manifest.Format != FormatDerived {
		t.Fatalf("rehash without metering data: %v, format %d", err, got.Manifest.Format)
	}
}
