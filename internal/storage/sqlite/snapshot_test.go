package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A read snapshot does not see what another process commits while it is
// open, and does not block that writer; the store sees it afterwards.
func TestReadSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "r1", "a")
	other := open(t, path) // another process's connection
	before, err := s.Events(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	err = s.ReadSnapshot(ctx, func(v *Store) error {
		if _, err := v.GetRun(ctx, "r1"); err != nil {
			return err
		}
		if err := other.AppendRunEvent(ctx, "r1", "run.test", map[string]any{"x": 1}, time.Now()); err != nil {
			t.Errorf("writer blocked by the snapshot: %v", err)
		}
		evs, err := v.Events(ctx, "r1")
		if err != nil {
			return err
		}
		es, err := v.ChainEntries(ctx, "r1")
		if err != nil {
			return err
		}
		if len(evs) != len(before) || len(es) != len(before) {
			t.Errorf("snapshot saw a later write: %d events, %d entries, want %d", len(evs), len(es), len(before))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	after, err := s.Events(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+1 {
		t.Errorf("after the snapshot: %d events, want %d", len(after), len(before)+1)
	}
}
