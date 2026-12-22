package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// pagedStore records the notifier's reads of the journal and can fail
// chosen ones.
type pagedStore struct {
	engine.Store
	mu    sync.Mutex
	calls []int // the limit of each EventsAfter, in order
	fail  func(call int) bool
}

func (p *pagedStore) EventsAfter(ctx context.Context, runID string, after int64, limit int) ([]runmodel.EventRecord, error) {
	p.mu.Lock()
	p.calls = append(p.calls, limit)
	n := len(p.calls)
	p.mu.Unlock()
	if p.fail != nil && p.fail(n) {
		return nil, errors.New("injected read failure")
	}
	return p.Store.EventsAfter(ctx, runID, after, limit)
}

func (p *pagedStore) reads() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

// withNotifyBatch sets the notifier's batch for one test.
func withNotifyBatch(t *testing.T, n int) {
	t.Helper()
	old := engine.SetNotifyBatch(n)
	t.Cleanup(func() { engine.SetNotifyBatch(old) })
}

// notifyBatchRun runs a workflow of three tasks whose notifications are
// recorded, through store, and returns the notifications and the run's
// journal length.
func notifyBatchRun(t *testing.T, e *env, store engine.Store) ([]string, int) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "notified")
	w := notifyWorkflow(t, notifyCommand(out),
		"id: a, command: 'true'", "id: b, command: 'exit 3'", "id: c, command: 'true', depends_on: [b]")
	id := engine.NewRunID(time.Now())
	if res, err := shellEngine(store, e.stateDir).Run(context.Background(), id, w, t.TempDir()); err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v %v", res, err)
	}
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	got := notified(t, out)
	for i := range got { // the run id differs from run to run
		got[i] = strings.TrimSuffix(got[i], "|"+id)
	}
	started, finished := notifyEvents(t, e, id)
	if len(started) != len(got) || len(finished) != len(got) {
		t.Fatalf("%d notifications, %d started, %d finished", len(got), len(started), len(finished))
	}
	return got, len(evs)
}

// The journal is read in batches, by EventsAfter, with no
// event lost or taken twice at a batch's edge.
func TestNotifyReadsInBatches(t *testing.T) {
	e := newEnv(t)
	want, total := notifyBatchRun(t, e, e.db)
	if len(want) != 3 {
		t.Fatalf("baseline notified %q", want)
	}
	// One event per batch, the journal one short of a batch, exactly a
	// batch and one over: the edges of a short batch.
	for _, batch := range []int{1, 2, total - 1, total, total + 1} {
		t.Run("", func(t *testing.T) {
			withNotifyBatch(t, batch)
			store := &pagedStore{Store: e.db}
			got, _ := notifyBatchRun(t, e, store)
			if !slices.Equal(got, want) {
				t.Fatalf("batch %d: notified\n%q\nwant\n%q", batch, got, want)
			}
			reads := store.reads()
			if len(reads) == 0 {
				t.Fatalf("batch %d: the journal was never read by EventsAfter", batch)
			}
			for _, l := range reads {
				if l != batch {
					t.Fatalf("batch %d: read with limit %d", batch, l)
				}
			}
			if batch < total && len(reads) < 2 {
				t.Errorf("batch %d of a %d-event journal: %d reads", batch, total, len(reads))
			}
		})
	}
}

// A read that fails between two batches is taken up
// where it stopped by the next read (a poll, or the drain once the run's
// command is done). A second failure during the drain would leave the
// notifications to the next run or resume, by design.
func TestNotifyBatchReadFailureRetried(t *testing.T) {
	e := newEnv(t)
	want, _ := notifyBatchRun(t, e, e.db)
	withNotifyBatch(t, 1)
	store := &pagedStore{Store: e.db, fail: func(call int) bool { return call == 2 }}
	got, _ := notifyBatchRun(t, e, store)
	if !slices.Equal(got, want) {
		t.Fatalf("notified\n%q\nwant\n%q", got, want)
	}
}

// "Notified once". A resume reads, one event per batch,
// each transition and its notify.started in different batches, and
// notifies nothing again.
func TestNotifyNotRepeatedOnResumeAcrossBatches(t *testing.T) {
	withNotifyBatch(t, 1)
	e := newEnv(t)
	out := filepath.Join(t.TempDir(), "notified")
	marker := filepath.Join(t.TempDir(), "marker")
	w := notifyWorkflow(t, notifyCommand(out), "id: a, command: \"test -f '"+marker+"'\"")
	id := engine.NewRunID(time.Now())
	if res, err := shellEngine(e.db, e.stateDir).Run(context.Background(), id, w, t.TempDir()); err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v %v", res, err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	store := &pagedStore{Store: e.db}
	if res, err := shellEngine(store, e.stateDir).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	got := notified(t, out)
	want := []string{"task|a|failed", "run||failed", "task|a|succeeded", "run||succeeded"}
	if len(got) != len(want) {
		t.Fatalf("notified:\n%s", strings.Join(got, "\n"))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]+"|") {
			t.Errorf("notification %d = %q, want %q...", i, got[i], want[i])
		}
	}
	if n := len(store.reads()); n < 2 {
		t.Errorf("the resume read the journal %d times, want one per event", n)
	}
}
