package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestRunEventAndLastEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "r1", "a")
	if _, ok, err := s.LastEvent(ctx, "r1", "run.landed"); ok || err != nil {
		t.Fatalf("no event yet: ok=%v err=%v", ok, err)
	}
	at := time.Date(2026, 12, 13, 14, 2, 0, 0, time.FixedZone("x", 3600))
	if err := s.AppendRunEvent(ctx, "r1", "run.landed", map[string]any{"branch": "main", "commit": "abc"}, at); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendRunEvent(ctx, "r1", "run.landed", map[string]any{"branch": "main", "commit": "def"}, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendRunEvent(ctx, "nope", "run.landed", nil, at); !errors.Is(err, runmodel.ErrNotFound) {
		t.Errorf("unknown run: %v", err)
	}
	ev, ok, err := s.LastEvent(ctx, "r1", "run.landed")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil || p["commit"] != "def" {
		t.Errorf("payload = %s", ev.Payload)
	}
	if ev.At.Location() != time.UTC || !ev.At.Equal(at.Add(time.Minute)) || ev.TaskID != "" {
		t.Errorf("event = %+v", ev)
	}
	s.Close()
	// The schema is unchanged: the database opens as before.
	s2 := open(t, path)
	var n int
	if err := s2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil || n != len(migrations) {
		t.Errorf("schema version %d, err %v", n, err)
	}
	if _, ok, _ := s2.LastEvent(ctx, "r1", "run.landed"); !ok {
		t.Error("landing lost after reopening")
	}
}
