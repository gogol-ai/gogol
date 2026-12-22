//go:build unix

package engine_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/clocktest"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

var marker = &runmodel.ReplayMarker{Cassette: strings.Repeat("ab", 32), SourceRun: "20261214-000000-aaaaaa"}

// "Rate-limit wait": in a replayed run the wait is not slept
// (the fake clock never moves), while the attempt stores the wait the logic
// computed; completion events of agent attempts say replayed.
func TestReplayDoesNotSleepWaits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0) // never fast-forwarded: a sleep would block
	a := newRLAgent(c, func(_ string, n int, now time.Time) executor.Result {
		if n == 1 {
			return limited(now, 40*time.Minute)
		}
		return passed()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	id := engine.NewRunID(time.Now())
	res, err := e.rlEngine(c, a.exec()).RunReplay(ctx, id, parseWF(t, "  - {id: a, "+rlTask+", max_attempts: 1}\n"), t.TempDir(), nil, runmodel.WorkflowSource{}, marker)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	calls := a.of("a")
	if len(calls) != 2 || !calls[1].at.Equal(t0) {
		t.Fatalf("calls = %+v, want the second at once", calls)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || atts[0].WaitUntil == nil || !atts[0].WaitUntil.Equal(t0.Add(40*time.Minute+30*time.Second)) {
		t.Fatalf("attempts = %+v", atts)
	}
	for _, ev := range append(e.events(id, "a", "task.retry_waiting"), e.events(id, "a", "task.succeeded")...) {
		if !strings.Contains(ev, `"replayed":true`) {
			t.Errorf("event lacks replayed: %s", ev)
		}
	}
	run, err := e.db.GetRun(context.Background(), id)
	if err != nil || run.Replay == nil || *run.Replay != *marker {
		t.Fatalf("run marker = %+v %v", run.Replay, err)
	}
	// Resuming a replayed run is refused.
	if _, err := e.rlEngine(c, a.exec()).Resume(context.Background(), id, engine.Decisions{}); !errors.Is(err, engine.ErrBadDecision) {
		t.Errorf("resume: %v", err)
	}
}

// A real run's events carry none of the replay keys.
func TestRealRunHasNoReplayKeys(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(string, int, time.Time) executor.Result { return passed() })
	id, res := e.rlRun(t, c, a, "  - {id: a, "+rlTask+"}\n")
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		for _, k := range []string{`"replay"`, `"replayed"`, `"review_replayed"`, `"replay_prompt_drift"`} {
			if strings.Contains(ev.Payload, k) {
				t.Errorf("%s has %s: %s", ev.Type, k, ev.Payload)
			}
		}
	}
	if run, _ := e.db.GetRun(context.Background(), id); run.Replay != nil {
		t.Errorf("real run marker = %+v", run.Replay)
	}
}
