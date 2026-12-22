package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readOnly(t *testing.T, path string) *Store {
	t.Helper()
	s, err := OpenReadOnly(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// fileBytes reads the database and its WAL, if any.
func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	var out []byte
	for _, p := range []string{path, path + "-wal"} {
		b, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
	return out
}

func TestOpenReadOnlyReadsWithoutWriting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	w := open(t, path)
	newRun(t, w, "run", "a")
	if err := w.db.Close(); err != nil {
		t.Fatal(err)
	}
	before := fileBytes(t, path)

	r := readOnly(t, path)
	if _, err := r.ReadStatus(ctx, "run"); err != nil {
		t.Fatal(err)
	}
	if runs, err := r.ListRuns(ctx); err != nil || len(runs) != 1 {
		t.Fatalf("runs %v, %v", runs, err)
	}
	if err := r.AppendRunEvent(ctx, "run", "x", nil, time.Now()); err == nil {
		t.Fatal("a read-only store appended an event")
	}
	r.Close()
	if !bytes.Equal(before, fileBytes(t, path)) {
		t.Fatal("the database changed")
	}
}

func TestOpenReadOnlyMissingCreatesNothing(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "state")
	_, err := OpenReadOnly(context.Background(), filepath.Join(dir, "state.db"))
	if !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the directory was made: %v", err)
	}
}

// A database whose file exists but whose schema is not written yet (the
// first command is creating it) has nothing to read: it is not an error.
func TestOpenReadOnlyBeforeSchema(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(context.Background(), path); !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("empty file: err = %v", err)
	}
	if size := len(fileBytes(t, path)); size != 0 {
		t.Fatalf("the file was written: %d bytes", size)
	}
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	r, err := OpenReadOnly(context.Background(), path)
	if err != nil {
		t.Fatalf("after the schema was written: %v", err)
	}
	r.Close()
}

func TestOpenReadOnlySchemaMismatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		sql  string
		have int
	}{
		{"older", `DELETE FROM schema_migrations WHERE version = (SELECT MAX(version) FROM schema_migrations)`, len(migrations) - 1},
		{"newer", `INSERT INTO schema_migrations(version, applied_at) VALUES (100000, '2026-01-01T00:00:00Z')`, 100000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			w := open(t, path)
			if _, err := w.db.Exec(tc.sql); err != nil {
				t.Fatal(err)
			}
			w.db.Close()
			before := fileBytes(t, path)
			_, err := OpenReadOnly(context.Background(), path)
			var se *SchemaError
			if !errors.As(err, &se) || se.Have != tc.have || se.Want != len(migrations) {
				t.Fatalf("err = %v", err)
			}
			if !bytes.Equal(before, fileBytes(t, path)) {
				t.Fatal("the database changed")
			}
		})
	}
}

func TestEventsAfterAndChangeProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	w := open(t, path)
	newRun(t, w, "run", "a")
	newRun(t, w, "other", "a")
	r := readOnly(t, path)
	probe, err := r.NewChangeProbe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if ch, err := probe.Changed(ctx); err != nil || !ch {
		t.Fatalf("first call: %v %v", ch, err)
	}
	if ch, err := probe.Changed(ctx); err != nil || ch {
		t.Fatalf("idle: %v %v", ch, err)
	}
	all, err := r.EventsAfter(ctx, "run", 0, 100)
	if err != nil || len(all) == 0 {
		t.Fatalf("events %v, %v", all, err)
	}
	last := all[len(all)-1].Seq
	for _, id := range []string{"other", "run", "run"} {
		if err := w.AppendRunEvent(ctx, id, "test.event", nil, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if ch, err := probe.Changed(ctx); err != nil || !ch {
		t.Fatalf("after a commit by another connection: %v %v", ch, err)
	}
	more, err := r.EventsAfter(ctx, "run", last, 1)
	if err != nil || len(more) != 1 || more[0].Seq <= last || more[0].Type != "test.event" {
		t.Fatalf("after %d: %+v, %v", last, more, err)
	}
	rest, err := r.EventsAfter(ctx, "run", more[0].Seq, 100)
	if err != nil || len(rest) != 1 || rest[0].Seq <= more[0].Seq {
		t.Fatalf("rest: %+v, %v", rest, err)
	}
	// A limit below one reads every later event, as Events does.
	whole, err := r.Events(ctx, "run")
	if err != nil {
		t.Fatal(err)
	}
	unbounded, err := r.EventsAfter(ctx, "run", 0, 0)
	if err != nil || len(unbounded) != len(whole) || len(whole) != len(all)+2 {
		t.Fatalf("limit 0: %d events, Events %d, want %d: %v", len(unbounded), len(whole), len(all)+2, err)
	}
	// A reader holding its probe connection keeps no transaction open: a
	// checkpoint by the writer can reset the whole WAL.
	var busy, logged, done int
	if err := w.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logged, &done); err != nil || busy != 0 {
		t.Fatalf("checkpoint busy=%d: %v", busy, err)
	}
}

func TestReadOnlyStoreKeepsWALConnectionsReadable(t *testing.T) {
	t.Parallel()
	// A WAL database whose -wal and -shm files are gone (the last writer
	// closed cleanly) opens read-only too.
	path := filepath.Join(t.TempDir(), "state.db")
	w := open(t, path)
	newRun(t, w, "run", "a")
	w.db.Close()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := readOnly(t, path).ListRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
}
