package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The events of a checkout's setup are paired by the store: a process or
// an end names a setup.started of the run, and a start ends once.
func TestRecordSetupPairing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "api")
	newRun(t, s, "r2", "api")
	at := time.Now()
	refused := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
	}
	count := func() int {
		t.Helper()
		evs, err := s.Events(ctx, "r1")
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}

	id, err := s.RecordSetup(ctx, "r1", "", runmodel.EventSetupStarted, map[string]any{"for": "run", "base_tree": "h"}, at)
	if err != nil || id == 0 {
		t.Fatalf("started: %d, %v", id, err)
	}
	evs, _ := s.Events(ctx, "r1")
	if last := evs[len(evs)-1]; last.Seq != id || last.Type != runmodel.EventSetupStarted || last.TaskID != "" || last.Hash == "" {
		t.Fatalf("event = %+v", last)
	}
	before := count()

	// An end that names nothing, an event that is no start, another run's
	// start, or a start that does not exist.
	_, err = s.RecordSetup(ctx, "r1", "", runmodel.EventSetupFinished, map[string]any{"result": "ok"}, at)
	refused(err, "names no setup")
	_, err = s.RecordSetup(ctx, "r1", "", runmodel.EventSetupFinished, map[string]any{"setup_id": evs[0].Seq}, at)
	refused(err, "is no setup.started")
	_, err = s.RecordSetup(ctx, "r1", "", runmodel.EventSetupFinished, map[string]any{"setup_id": id + 1000}, at)
	refused(err, "is no setup.started")
	_, err = s.RecordSetup(ctx, "r2", "", runmodel.EventSetupFinished, map[string]any{"setup_id": id}, at)
	refused(err, "is no setup.started")
	_, err = s.RecordSetup(ctx, "r1", "", "setup.other", map[string]any{"setup_id": id}, at)
	refused(err, "is no setup event")
	if _, err = s.RecordSetup(ctx, "nope", "", runmodel.EventSetupStarted, nil, at); !errors.Is(err, runmodel.ErrNotFound) {
		t.Fatalf("unknown run: %v", err)
	}
	if _, err = s.RecordSetup(ctx, "r1", "nope", runmodel.EventSetupStarted, nil, at); !errors.Is(err, runmodel.ErrNotFound) {
		t.Fatalf("unknown task: %v", err)
	}
	if count() != before {
		t.Fatal("a refused setup event was stored")
	}

	if _, err = s.RecordSetup(ctx, "r1", "", runmodel.EventSetupProcess, map[string]any{"setup_id": id, "pgid": 42}, at); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RecordSetup(ctx, "r1", "", runmodel.EventSetupFinished, map[string]any{"setup_id": id, "result": "ok", "exit_code": 0}, at); err != nil {
		t.Fatal(err)
	}
	// A second end, or a process after the end.
	before = count()
	_, err = s.RecordSetup(ctx, "r1", "", runmodel.EventSetupFinished, map[string]any{"setup_id": id, "result": "failed"}, at)
	refused(err, "has finished")
	_, err = s.RecordSetup(ctx, "r1", "", runmodel.EventSetupProcess, map[string]any{"setup_id": id, "pgid": 43}, at)
	refused(err, "has finished")
	if count() != before {
		t.Fatal("a refused setup event was stored")
	}

	// A lane's setup is an event of its task; the journal reads back whole.
	lane, err := s.RecordSetup(ctx, "r1", "api", runmodel.EventSetupStarted, map[string]any{"for": "lane", "lane_task": "api", "lane_generation": 1}, at)
	if err != nil {
		t.Fatal(err)
	}
	evs, _ = s.Events(ctx, "r1")
	recs := engine.Setups(evs)
	if len(recs) != 2 || !recs[0].OK() || recs[0].PGID != 42 || recs[1].ID != lane || recs[1].Finished || recs[1].LaneTask != "api" || recs[1].Generation != 1 {
		t.Fatalf("setups = %+v", recs)
	}
	if evs[len(evs)-1].TaskID != "api" {
		t.Fatalf("lane event = %+v", evs[len(evs)-1])
	}
}
