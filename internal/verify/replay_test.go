package verify

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

func createdEvent(p map[string]any) Event { return Event{Type: "run.created", P: p} }

// "Replay marker removed": the run's record and
// run.created must agree on the replay marker.
func TestReplayMarkerCrossCheck(t *testing.T) {
	t.Parallel()
	m := &runmodel.ReplayMarker{Cassette: strings.Repeat("ab", 32), SourceRun: "src"}
	obj := map[string]any{"replay": map[string]any{"cassette": m.Cassette, "source_run": "src", "allow_prompt_drift": false}}
	for name, tc := range map[string]struct {
		rec     *runmodel.ReplayMarker
		created map[string]any
		ok      bool
	}{
		"real run":        {nil, map[string]any{}, true},
		"replayed run":    {m, obj, true},
		"marker removed":  {nil, obj, false},
		"marker added":    {m, map[string]any{}, false},
		"marker replaced": {&runmodel.ReplayMarker{Cassette: m.Cassette, SourceRun: "other"}, obj, false},
	} {
		p := &Plan{Run: runmodel.RunRecord{Replay: tc.rec}, Events: []Event{createdEvent(tc.created)}}
		it, ok := replayMarker(p)
		if ok != tc.ok {
			t.Errorf("%s: ok = %v, item %+v", name, ok, it)
		}
		if !ok && (it.Contrib != Mismatch || it.Count != CountRecord) {
			t.Errorf("%s: item %+v", name, it)
		}
	}
}

func TestReplayedVerdictLine(t *testing.T) {
	t.Parallel()
	r := &Report{RunStatus: runmodel.RunSucceeded, Replayed: true}
	if l := r.VerdictLine(); !strings.HasSuffix(l, " (replayed run)") {
		t.Errorf("verdict line %q", l)
	}
	r.Replayed = false
	if l := r.VerdictLine(); strings.Contains(l, "replayed") {
		t.Errorf("verdict line %q", l)
	}
}
