//go:build unix

package land_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// A landing alone, against ports in memory: what it asks, refuses and
// records. Landings of whole runs in real repositories are tests of the
// engine.

const runID = "20260101-000000-abcdef"

// judged is the tree the run's evidence judged.
var judged = &snapshot.Snapshot{Files: map[string]snapshot.Entry{"a": {Hash: "judged"}}}

// fakeRepo is a repository with the run's branch at "tip", made from
// "base", and the operator's checkout on main at head. It embeds the port,
// so a call the test does not expect panics.
type fakeRepo struct {
	land.Repo
	head  string
	moved []string // from, to, action of each fast-forward
	onFF  func() error
}

func (r *fakeRepo) Checkout(context.Context, string) (*gitmodel.CheckoutInfo, error) {
	return &gitmodel.CheckoutInfo{Top: "/repo", CommonDir: "/repo/.git", Branch: "main", Head: r.head}, nil
}
func (r *fakeRepo) SameRepository(context.Context, string, string) (bool, error) { return true, nil }
func (r *fakeRepo) GitVersionAtLeast(context.Context, int, int) error            { return nil }
func (r *fakeRepo) Head(context.Context, string, string) (string, error)         { return "tip", nil }
func (r *fakeRepo) Dirty(context.Context, string) ([]string, error)              { return nil, nil }
func (r *fakeRepo) Verify(context.Context, string, string) error                 { return nil }

// The history is base <- tip, and other beside them.
func (r *fakeRepo) IsAncestor(_ context.Context, _, sha, ref string) (bool, error) {
	return sha == ref || sha == "base", nil
}
func (r *fakeRepo) FindCandidate(context.Context, string, string, string, string) (string, string, bool, error) {
	return "", "", false, nil
}
func (r *fakeRepo) Scan(context.Context, string, string) (*snapshot.Snapshot, error) {
	return judged, nil
}
func (r *fakeRepo) HeadTrailers(context.Context, string, string) (map[string]string, error) {
	return nil, nil
}
func (r *fakeRepo) CountCommits(context.Context, string, string, string) (int, error) { return 1, nil }
func (r *fakeRepo) RevParse(_ context.Context, _, rev string) (string, error) {
	return "of " + rev, nil
}
func (r *fakeRepo) ChangedPaths(context.Context, string, string, string) ([]string, error) {
	return []string{"a"}, nil
}
func (r *fakeRepo) FastForward(_ context.Context, _, _, from, to, action string) error {
	if r.onFF != nil {
		if err := r.onFF(); err != nil {
			return err
		}
	}
	r.moved = append(r.moved, from, to, action)
	r.head = to
	return nil
}

// fakeRecords are the records of a succeeded run of one task.
type fakeRecords struct {
	run       runmodel.RunRecord
	landed    string // payload of an earlier run.landed, "" for none
	appended  []map[string]any
	at        time.Time
	appendErr error
}

func (f *fakeRecords) GetRun(context.Context, string) (runmodel.RunRecord, error) { return f.run, nil }
func (f *fakeRecords) Events(context.Context, string) ([]runmodel.EventRecord, error) {
	return []runmodel.EventRecord{{TaskID: "t", Type: "task.succeeded", Payload: `{"attempt":1}`}}, nil
}
func (f *fakeRecords) Attempts(context.Context, string, string) ([]runmodel.AttemptRecord, error) {
	return []runmodel.AttemptRecord{{N: 1, TreeSHA256: judged.Hash()}}, nil
}
func (f *fakeRecords) ChainEntries(context.Context, string) ([]journal.Entry, error) {
	return nil, nil
}
func (f *fakeRecords) LastEvent(_ context.Context, _, typ string) (runmodel.EventRecord, bool, error) {
	if typ != runmodel.EventLanded || f.landed == "" {
		return runmodel.EventRecord{}, false, nil
	}
	return runmodel.EventRecord{Type: typ, Payload: f.landed}, true, nil
}
func (f *fakeRecords) AppendRunEvent(_ context.Context, _, typ string, detail map[string]any, at time.Time) error {
	if typ != runmodel.EventLanded {
		return errors.New("unexpected event " + typ)
	}
	if f.appendErr != nil {
		return f.appendErr
	}
	f.appended, f.at = append(f.appended, detail), at
	return nil
}

type fixedClock struct{}

func (fixedClock) Now() time.Time { return time.Unix(1000, 0) }

// world is a landing's collaborators, and what it told its caller.
type world struct {
	repo   *fakeRepo
	recs   *fakeRecords
	state  string
	stages []string
	owned  []string // each ownership call, and whether the run's lock was held
}

func newWorld(t *testing.T) *world {
	return &world{state: t.TempDir(), repo: &fakeRepo{head: "base"},
		recs: &fakeRecords{run: runmodel.RunRecord{ID: runID, Status: runmodel.RunSucceeded, WorkDir: "/wt",
			Worktree: &runmodel.Worktree{Root: "/wt", Branch: "gogol/" + runID, BaseCommit: "base"}}}}
}

func (w *world) land(t *testing.T, req land.Request) (land.Result, error) {
	t.Helper()
	req.RunID, req.CheckoutDir = runID, "/repo"
	return land.Run(t.Context(), land.Config{
		Store: w.recs, Repo: w.repo, StateDir: w.state, Clock: fixedClock{},
		Tree: runtree.Tree{Repo: w.repo, StateDir: w.state, Clock: fixedClock{},
			JudgedChanges: func(string, string, int, *snapshot.Snapshot) []string { return nil }},
		Ownership: func(_ context.Context, id string, end bool) {
			call := "take"
			if end {
				call = "end"
			}
			if rundir.IsOwned(w.state, id) {
				call += " locked"
			}
			w.owned = append(w.owned, call)
		},
		At: func(s string) { w.stages = append(w.stages, s) },
	}, req)
}

// refused fails unless err is a refusal of kind and nothing was moved or
// recorded.
func (w *world) refused(t *testing.T, err error, kind string) {
	t.Helper()
	var r *land.Refusal
	if !errors.As(err, &r) || r.Kind != kind || !errors.Is(err, land.ErrRefused) {
		t.Errorf("err = %v, want a refusal %s", err, kind)
	}
	if len(w.repo.moved) != 0 || len(w.recs.appended) != 0 {
		t.Errorf("refused, but moved %v and recorded %v", w.repo.moved, w.recs.appended)
	}
}

func TestFastForward(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	res, err := w.land(t, land.Request{For: "group-1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"base", "tip", gitmodel.LandAction(runID, "group-1")}; !slices.Equal(w.repo.moved, want) {
		t.Errorf("moved %q, want %q", w.repo.moved, want)
	}
	if res.Commit != "tip" || res.HeadBefore != "base" || res.Branch != "main" || res.Mode != runmodel.LandModeFF || res.TreeSHA256 != judged.Hash() {
		t.Errorf("result = %+v", res)
	}
	if len(w.recs.appended) != 1 || w.recs.appended[0]["commit"] != "tip" || w.recs.appended[0]["git_tree"] != "of tip^{tree}" || !w.recs.at.Equal(time.Unix(1000, 0)) {
		t.Errorf("recorded %v at %s", w.recs.appended, w.recs.at)
	}
	if want := []string{"after-check", "before-commit", "before-fast-forward", "before-record", "after-record"}; !slices.Equal(w.stages, want) {
		t.Errorf("stages = %q, want %q", w.stages, want)
	}
	w.ownedUnderTheLock(t)
}

// ownedUnderTheLock fails unless the ownership was taken and ended while the
// run's lock was held, and the lock is free now.
func (w *world) ownedUnderTheLock(t *testing.T) {
	t.Helper()
	if want := []string{"take locked", "end locked"}; !slices.Equal(w.owned, want) {
		t.Errorf("ownership calls %q, want %q", w.owned, want)
	}
	if rundir.IsOwned(w.state, runID) {
		t.Error("the run's lock is still held")
	}
}

func TestAlreadyLanded(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.recs.landed = `{"branch":"main","commit":"base","head_before":"def"}`
	res, err := w.land(t, land.Request{})
	if err != nil || !res.AlreadyLanded || res.NoLongerIn || res.Branch != "main" || res.Commit != "base" || res.Mode != runmodel.LandModeFF {
		t.Errorf("result %+v, %v", res, err)
	}
	if len(w.repo.moved) != 0 || len(w.recs.appended) != 0 {
		t.Errorf("moved %v and recorded %v", w.repo.moved, w.recs.appended)
	}
	_, err = w.land(t, land.Request{IntoBranch: "release"})
	w.refused(t, err, land.KindInto)
}

// A check stops before anything is moved or recorded.
func TestCheck(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	res, err := w.land(t, land.Request{Check: true})
	if err != nil || !res.Checked || res.Tip != "tip" || len(w.repo.moved) != 0 || len(w.recs.appended) != 0 {
		t.Errorf("result %+v, %v; moved %v, recorded %v", res, err, w.repo.moved, w.recs.appended)
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kind string
		req  land.Request
		set  func(w *world)
	}{
		{land.KindRunStatus, land.Request{}, func(w *world) { w.recs.run.Status = runmodel.RunFailed }},
		{land.KindNoWorktree, land.Request{}, func(w *world) { w.recs.run.Worktree = nil }},
		{land.KindReplayed, land.Request{}, func(w *world) { w.recs.run.Replay = &runmodel.ReplayMarker{Cassette: "c"} }},
		{land.KindBaseMoved, land.Request{}, func(w *world) { w.repo.head = "other" }},
		{land.KindInto, land.Request{IntoBranch: "release"}, func(*world) {}},
		{land.KindJournalHead, land.Request{ExpectHead: strings.Repeat("0", 64)}, func(*world) {}},
	} {
		w := newWorld(t)
		c.set(w)
		_, err := w.land(t, c.req)
		w.refused(t, err, c.kind)
		w.ownedUnderTheLock(t)
	}
}

// What needs neither git nor a gate is refused first, in every mode.
func TestRefusedBeforeTheGate(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{runmodel.LandModeFF, runmodel.LandModeSquash, runmodel.LandModeMerge} {
		for _, c := range []struct {
			kind string
			req  land.Request
			set  func(w *world)
		}{
			{land.KindReplayed, land.Request{}, func(w *world) { w.recs.run.Replay = &runmodel.ReplayMarker{Cassette: "c"} }},
			{land.KindNoWorktree, land.Request{}, func(w *world) { w.recs.run.Worktree = nil }},
			{land.KindJournalHead, land.Request{ExpectHead: strings.Repeat("0", 64)}, func(*world) {}},
		} {
			w := newWorld(t)
			c.set(w)
			c.req.Mode = mode
			_, err := w.land(t, c.req)
			w.refused(t, err, c.kind)
		}
	}
}

// A run another process holds is refused before its records are read.
func TestRefusesAnOwnedRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	release, err := rundir.Lock(w.state, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = w.land(t, land.Request{})
	w.refused(t, err, land.KindRunOwned)
	if len(w.owned) != 0 {
		t.Errorf("ownership of a run it does not hold: %v", w.owned)
	}
}

// Once the branch has moved, a failure is no refusal: it says what is done.
func TestLandedButNotRecorded(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.recs.appendErr = errors.New("disk full")
	_, err := w.land(t, land.Request{})
	if err == nil || errors.Is(err, land.ErrRefused) || !strings.Contains(err.Error(), "was landed into main at tip but not recorded (disk full)") {
		t.Errorf("err = %v", err)
	}
	if len(w.repo.moved) == 0 {
		t.Error("the branch did not move")
	}
}

// A squash or merge needs a gate; flags of one mode are errors in another.
func TestModes(t *testing.T) {
	t.Parallel()
	for want, req := range map[string]land.Request{
		"no gate is configured":                                 {Mode: runmodel.LandModeSquash},
		"unknown landing mode":                                  {Mode: "rebase"},
		"--accept-changes cannot be combined with --squash":     {Mode: runmodel.LandModeMerge, AcceptChanges: true},
		"--accept-unverified, --workflow and --no-sandbox need": {NoSandbox: true},
	} {
		w := newWorld(t)
		if _, err := w.land(t, req); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: err = %v, want %q", req, err, want)
		}
		if len(w.repo.moved) != 0 {
			t.Errorf("%+v: moved %v", req, w.repo.moved)
		}
	}
}
