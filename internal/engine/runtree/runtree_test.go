package runtree_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// tree is a snapshot of one file whose content hashes to content.
func tree(content string) *snapshot.Snapshot {
	return &snapshot.Snapshot{Files: map[string]snapshot.Entry{"a": {Hash: content}}}
}

// fakeRepo is a worktree in memory: scans are given out in order, the last
// one again and again.
type fakeRepo struct {
	verifyErr error
	scans     []*snapshot.Snapshot
	dirty     []string
	trees     map[string]string // rev -> git tree
	commits   []gitmodel.CommitMessage
}

func (r *fakeRepo) ChangedPaths(context.Context, string, string, string) ([]string, error) {
	return []string{"a", "b"}, nil
}
func (r *fakeRepo) Commit(_ context.Context, _, _ string, msg gitmodel.CommitMessage, _ time.Time) (string, bool, error) {
	r.commits = append(r.commits, msg)
	return "landcommit", true, nil
}
func (r *fakeRepo) Dirty(context.Context, string) ([]string, error) { return r.dirty, nil }
func (r *fakeRepo) RevParse(_ context.Context, _, rev string) (string, error) {
	return r.trees[rev], nil
}
func (r *fakeRepo) Scan(context.Context, string, string) (*snapshot.Snapshot, error) {
	s := r.scans[0]
	if len(r.scans) > 1 {
		r.scans = r.scans[1:]
	}
	return s, nil
}
func (r *fakeRepo) Verify(context.Context, string, string) error { return r.verifyErr }

// fakeRecords is a run of one task whose only attempt succeeded on a tree;
// "" for a run without an anchor.
type fakeRecords string

func (f fakeRecords) Events(context.Context, string) ([]runmodel.EventRecord, error) {
	return []runmodel.EventRecord{{TaskID: "t", Type: "task.succeeded", Payload: `{"attempt":1}`}}, nil
}
func (f fakeRecords) Attempts(context.Context, string, string) ([]runmodel.AttemptRecord, error) {
	return []runmodel.AttemptRecord{{N: 1, TreeSHA256: string(f)}}, nil
}

type fixedClock struct{}

func (fixedClock) Now() time.Time { return time.Unix(0, 0) }

func aRun() runmodel.RunRecord {
	return runmodel.RunRecord{ID: "r1", Status: runmodel.RunSucceeded, WorkDir: "/wt/sub",
		Worktree: &runmodel.Worktree{Root: "/wt", Branch: "gogol/r1", BaseCommit: "0123456789"}}
}

func newTree(r *fakeRepo, changed ...string) runtree.Tree {
	return runtree.Tree{Repo: r, Clock: fixedClock{},
		JudgedChanges: func(string, string, int, *snapshot.Snapshot) []string { return changed }}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	run := aRun()
	if kind, _ := runtree.StatusRefusal(run, "landed"); kind != "" {
		t.Errorf("a succeeded run is refused: %s", kind)
	}
	if kind, _ := runtree.NoWorktreeRefusal(run, "land"); kind != "" {
		t.Errorf("a run in a worktree is refused: %s", kind)
	}
	if kind, _ := newTree(&fakeRepo{}).WorktreeRefusal(t.Context(), run); kind != "" {
		t.Errorf("an intact worktree is refused: %s", kind)
	}
	if kind, msg := newTree(&fakeRepo{verifyErr: errors.New("it is gone")}).WorktreeRefusal(t.Context(), run); kind != runtree.WorktreeInvalid ||
		!strings.Contains(msg, "it is gone") || !strings.Contains(msg, "(made from 0123456)") {
		t.Errorf("missing worktree: %s %q", kind, msg)
	}
	run.Status, run.Worktree = runmodel.RunRunning, nil
	if kind, msg := runtree.StatusRefusal(run, "pushed"); kind != runtree.RunStatus || !strings.Contains(msg, "can be pushed") || !strings.Contains(msg, "gogol resume r1") {
		t.Errorf("running: %s %q", kind, msg)
	}
	if kind, msg := runtree.NoWorktreeRefusal(run, "push"); kind != runtree.NoWorktree || !strings.Contains(msg, "no branch to push") {
		t.Errorf("no worktree: %s %q", kind, msg)
	}
}

func TestCompare(t *testing.T) {
	t.Parallel()
	judged, other := tree("one"), tree("two")
	for name, c := range map[string]struct {
		anchor        string
		now           *snapshot.Snapshot
		dirty, judged []string
		kind          string // "" for no change
		want          string
	}{
		"same tree":      {anchor: judged.Hash(), now: judged, dirty: []string{"sub/a"}},
		"no anchor":      {now: judged, kind: runtree.NoAnchor, want: "recorded no evidence anchor"},
		"outside":        {anchor: judged.Hash(), now: judged, dirty: []string{"sub/a", "x"}, kind: runtree.TreeChanged, want: "which no evidence judged: x\n"},
		"changed, saved": {anchor: judged.Hash(), now: other, judged: []string{"a"}, dirty: []string{"sub/a"}, kind: runtree.TreeChanged, want: "changed paths (1): a\n"},
		"changed, dirty": {anchor: judged.Hash(), now: other, dirty: []string{"sub/a", "x"}, kind: runtree.TreeChanged,
			want: "uncommitted in the worktree (2, the run's own leftovers included): sub/a, x\n  uncommitted outside the run's working directory: x\n"},
		"changed, committed": {anchor: judged.Hash(), now: other, kind: runtree.TreeChanged, want: "unknown (the judged tree was not saved)\n"},
	} {
		tr := newTree(&fakeRepo{scans: []*snapshot.Snapshot{c.now}}, c.judged...)
		cmp, err := tr.Compare(t.Context(), fakeRecords(c.anchor), aRun(), c.dirty)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cmp.Changed != (c.kind != "") {
			t.Errorf("%s: changed %t", name, cmp.Changed)
		}
		if !cmp.Changed {
			continue
		}
		if kind, msg := tr.ChangeRefusal(aRun(), cmp); kind != c.kind || !strings.HasSuffix(msg, "\n") || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %s %q, want %s with %q", name, kind, msg, c.kind, c.want)
		}
	}
}

// A tree that is given no reader of the judged trees says they were not
// saved.
func TestChangeRefusalWithoutJudgedChanges(t *testing.T) {
	t.Parallel()
	tr := runtree.Tree{Repo: &fakeRepo{scans: []*snapshot.Snapshot{tree("two")}}, Clock: fixedClock{}}
	cmp, err := tr.Compare(t.Context(), fakeRecords(tree("one").Hash()), aRun(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if kind, msg := tr.ChangeRefusal(aRun(), cmp); kind != runtree.TreeChanged || !strings.Contains(msg, "the judged tree was not saved") {
		t.Errorf("%s %q", kind, msg)
	}
}

func TestCommitLeftovers(t *testing.T) {
	t.Parallel()
	judged, other := tree("one"), tree("two")
	words := runtree.Words{Doing: "pushing", Undone: "sent", NotMoved: "nothing was sent", Again: "gogol push r1"}
	v := runtree.Verified{Tip: "tip", Source: "snap", Tree: judged.Hash(), AnchorTree: "anchor"}
	same := map[string]string{"landcommit^{tree}": "T", "snap^{tree}": "T"}
	for name, c := range map[string]struct {
		repo      fakeRepo
		committed bool
		want      string // the error, "" for none
	}{
		"committed":      {repo: fakeRepo{scans: []*snapshot.Snapshot{judged}, trees: same}, committed: true},
		"changed before": {repo: fakeRepo{scans: []*snapshot.Snapshot{other}, trees: same}, want: "nothing was committed or sent"},
		"changed after":  {repo: fakeRepo{scans: []*snapshot.Snapshot{judged, other}, trees: same}, committed: true, want: "stays on gogol/r1 and nothing was sent"},
		"left dirty":     {repo: fakeRepo{scans: []*snapshot.Snapshot{judged}, trees: same, dirty: []string{"late"}}, committed: true, want: "while pushing (late)"},
		"another tree": {repo: fakeRepo{scans: []*snapshot.Snapshot{judged}, trees: map[string]string{"landcommit^{tree}": "T", "snap^{tree}": "S"}},
			committed: true, want: "the land commit's tree T is not the verified snapshot's S"},
	} {
		repo := c.repo
		hooked := 0
		tr := newTree(&repo)
		tr.BeforeCommit = func() { hooked++ }
		lc, err := tr.CommitLeftovers(t.Context(), aRun(), words, "/wt", v)
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: error %v, want %q", name, err, c.want)
		}
		if got := lc.SHA != ""; got != c.committed || len(repo.commits) != hooked || (hooked == 1) != c.committed {
			t.Errorf("%s: commit %+v, %d made, hook called %d times", name, lc, len(repo.commits), hooked)
		}
		if c.committed && (!lc.Made || lc.Paths != 2 || repo.commits[0] != gitmodel.CommitMessage(gitmodel.LandMessage{Run: "r1", TreeSHA256: "anchor"})) {
			t.Errorf("%s: %+v %+v", name, lc, repo.commits)
		}
	}
}
