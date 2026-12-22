//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestFmtBytes(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{0: "0 B", 999: "999 B", 1000: "1.0 KB", 14300: "14.3 KB", 999_949: "999.9 KB",
		999_950: "1.0 MB", 17412096: "17.4 MB", 33_600_000: "33.6 MB", 1e9: "1.0 GB", 61_234_000_000: "61.2 GB"} {
		if got := fmtBytes(n); got != want {
			t.Errorf("fmtBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// "Pruned run", "Incomplete prune shown" and "Never pruned": the
// Pruned line sums every run.pruned event, with the time of the last.
func TestPrunedLine(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	run := runmodel.RunRecord{ID: "20260101-000000-abcdef"}
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	evs := []runmodel.EventRecord{
		{Type: "run.created"},
		{Type: runmodel.EventPruned, At: at, Payload: `{"dirs":["guard/implement.1/files","guard/implement.2/files","guard/implement.3/files","guard/tests.1/files"],"files":10,"bytes":17412096}`},
	}
	if got, want := prunedLine(state, run, evs), "Pruned:   guard copies removed 2026-12-14 10:00:00, 17.4 MB freed (4 directories)"; got != want {
		t.Errorf("pruned line:\n%s\nwant\n%s", got, want)
	}
	for _, d := range []string{"implement.2/files", "tests.1/files.pruning"} {
		os.MkdirAll(filepath.Join(rundir.Dir(state, run.ID), "guard", filepath.FromSlash(d)), 0o700)
	}
	if got := prunedLine(state, run, evs); !strings.HasSuffix(got, "(4 directories); incomplete: 2 of 4 directories remain (run gogol prune 20260101-000000-abcdef --apply again)") {
		t.Errorf("incomplete prune: %s", got)
	}
	if got := prunedLine(state, run, evs[:1]); got != "" {
		t.Errorf("never pruned: %q", got)
	}
}
