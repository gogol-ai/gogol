//go:build unix

package engine_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/push"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// fakeRepo is a Repository without git: the methods a test does not set
// panic on the nil embedded interface, so a push that reaches further than
// the test expects fails loudly.
type fakeRepo struct {
	engine.Repository
	same       bool
	gitVersion error
}

func (f fakeRepo) TopLevel(_ context.Context, dir string) (string, error) { return dir, nil }
func (f fakeRepo) CommonDir(_ context.Context, dir string) (string, error) {
	return filepath.Join(dir, ".git"), nil
}
func (f fakeRepo) SameRepository(context.Context, string, string) (bool, error) { return f.same, nil }
func (f fakeRepo) Contains(context.Context, string, string) bool                { return f.same }
func (f fakeRepo) PushGitVersion(context.Context) error                         { return f.gitVersion }

// A push reads git only through the engine's Repository, so its
// preconditions are decided without git: a checkout of another repository
// and a git too old to push are refused before anything is sent.
func TestPushPreconditionsWithoutGit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stateDir := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id := engine.NewRunID(time.Now())
	wt := &runmodel.Worktree{Root: t.TempDir(), Branch: "gogol/" + id, BaseCommit: "0123456789abcdef0123456789abcdef01234567"}
	if err := db.CreateRun(ctx, runmodel.NewRun{ID: id, Name: "wf", WorkDir: wt.Root, Worktree: wt, RunCommits: true,
		Snapshot: []byte(`{}`), SHA256: "x", TaskIDs: []string{"a"}, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		repo fakeRepo
		kind string
	}{
		{"other repository", fakeRepo{same: false}, push.KindRepository},
		{"git too old", fakeRepo{same: true, gitVersion: fmt.Errorf("%w: need 2.38", worktree.ErrGitTooOld)}, push.KindGitVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(db, nil, stateDir, nil)
			e.UseRepository(tc.repo)
			_, err := e.Push(ctx, push.Request{RunID: id, Remote: "origin", CheckoutDir: t.TempDir()})
			var r *push.Refusal
			if !errors.As(err, &r) || r.Kind != tc.kind {
				t.Fatalf("Push = %v, want a %s refusal", err, tc.kind)
			}
		})
	}
}
