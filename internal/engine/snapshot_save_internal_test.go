//go:build unix

package engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// saveFailRepo is what an attempt's work reads and changes of a repository
// without files: the attempt's snapshot exists, and writing any snapshot
// file fails. Any other method panics on the nil embedded interface.
type saveFailRepo struct {
	workerRepo
	err   error
	saved *[]string
}

func (r saveFailRepo) LoadSnapshotDir(string) (*snapshot.Snapshot, error) {
	return &snapshot.Snapshot{Files: map[string]snapshot.Entry{}}, nil
}
func (r saveFailRepo) SaveSnapshot(_ *snapshot.Snapshot, path string) error {
	*r.saved = append(*r.saved, path)
	return r.err
}

// The tree a reviewed attempt left is written through the engine's
// Repository, not to the file system: a write that fails there is logged
// as before, and no end.json appears.
func TestRecordEndSaveFails(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	var saved []string
	e := testEngine(gitrepo.Repository{}, stateDir)
	var buf bytes.Buffer
	w := e.worker()
	w.repo = saveFailRepo{err: errors.New("disk full"), saved: &saved}
	w.log = slog.New(slog.NewTextHandler(&buf, nil))

	task := workflow.Task{ID: "a", Review: &workflow.Review{}}
	req := executor.Request{RunID: "r", TaskID: "a", Attempt: 1, WorkDir: t.TempDir()}
	w.recordEnd(context.Background(), task, req, &snapshot.Snapshot{Files: map[string]snapshot.Entry{}})

	want := filepath.Join(stateDir, guardDirRel("r", "a", 1), endName)
	if len(saved) != 1 || saved[0] != want {
		t.Fatalf("SaveSnapshot paths = %v, want [%s]", saved, want)
	}
	if out := buf.String(); !strings.Contains(out, "record the tree the attempt left failed") || !strings.Contains(out, "disk full") {
		t.Fatalf("log = %q, want the failed write", out)
	}
	if _, err := os.Stat(want); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("end.json: %v, want none written", err)
	}
}
