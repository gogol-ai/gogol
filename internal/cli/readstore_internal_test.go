//go:build unix

package cli

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// A reader in a snapshot reads one state of the store: a write another
// process commits while it reads is not seen, through runReader or
// serveStore alike.
func TestSQLiteReaderSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// The writer: a store of its own on the same database, as another
	// gogol process has.
	w, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	at := time.Now()
	if err := s.CreateRun(ctx, runmodel.NewRun{ID: "r1", Name: "wf", WorkDir: "/tmp", Snapshot: []byte(`{}`), SHA256: "abc",
		TaskIDs: []string{"a"}, At: at}); err != nil {
		t.Fatal(err)
	}
	status := func(r runReader) runmodel.RunStatus {
		t.Helper()
		run, err := r.GetRun(ctx, "r1")
		if err != nil {
			t.Fatal(err)
		}
		return run.Status
	}
	before := status(sqliteReader{s})

	var rr runReader = sqliteReader{s}
	err = rr.InSnapshot(ctx, func(v runReader) error {
		first := status(v)
		if err := w.SetRunStatus(ctx, "r1", runmodel.RunFailed, at); err != nil {
			t.Fatal(err)
		}
		if got := status(v); got != first {
			t.Errorf("runReader snapshot: status %s after a write, want %s", got, first)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := status(sqliteReader{s}); got != runmodel.RunFailed || before == runmodel.RunFailed {
		t.Fatalf("outside a snapshot: status %s (before %s), want the write seen", got, before)
	}

	var ss serveStore = sqliteReader{s}
	err = ss.InServeSnapshot(ctx, func(v serveStore) error {
		first := status(v)
		if err := w.SetRunStatus(ctx, "r1", runmodel.RunSucceeded, at); err != nil {
			t.Fatal(err)
		}
		if got := status(v); got != first {
			t.Errorf("serveStore snapshot: status %s after a write, want %s", got, first)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
