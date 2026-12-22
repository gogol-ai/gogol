package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLaneNames(t *testing.T) {
	if got := LaneBranch("r1", "impl", 2); got != "gogol/lane/r1/impl/2" {
		t.Errorf("branch %s", got)
	}
	if got := LanePath("/s/worktrees", "r1", "impl", 2); got != "/s/worktrees/r1.lanes/impl.2" {
		t.Errorf("path %s", got)
	}
	for name, task := range map[string]string{"impl/2": "impl", "impl": "", "impl/0": "", "/1": "", "impl/x": ""} {
		if got := LaneTask(name); got != task {
			t.Errorf("LaneTask(%q) = %q", name, got)
		}
	}
	lm := LeftoverMessage{Run: "r1", Lane: "impl/1", TreeSHA256: "ab"}.String()
	if lm != "gogol: leftovers before lane impl/1\n\nGogol-Run: r1\nGogol-Kind: leftover\nGogol-Lane: impl/1\nGogol-Tree-SHA256: ab\n" {
		t.Errorf("leftover message:\n%s", lm)
	}
	if !IsLeftoverFor(parseTrailers("commit\n\n"+lm), "r1", "impl/1") || IsLeftoverFor(parseTrailers("commit\n\n"+lm), "r1", "impl/2") {
		t.Error("IsLeftoverFor")
	}
	mm := LaneMergeMessage{Run: "r1", Lane: "impl/1", TreeSHA256: "cd"}.String()
	if mm != "gogol: merge lane impl/1 (run r1)\n\nGogol-Run: r1\nGogol-Kind: lane-merge\nGogol-Lane: impl/1\nGogol-Tree-SHA256: cd\n" {
		t.Errorf("merge message:\n%s", mm)
	}
	// A run commit in a lane names it; one without a lane is unchanged.
	m := msg("impl", 1)
	before := m.String()
	m.Lane = "impl/1"
	if got := m.String(); got != before+"Gogol-Lane: impl/1\n" {
		t.Errorf("run commit in a lane:\n%s", got)
	}
}

// laneRepo is commitRepo plus a lanes directory for the run.
func laneRepo(t *testing.T) (top, root, branch, lanes string) {
	t.Helper()
	top, root, branch = commitRepo(t)
	lanes = t.TempDir()
	if r, err := filepath.EvalSymlinks(lanes); err == nil {
		lanes = r
	}
	return
}

// A leftover commit takes what the run's tree left, and the tree is then
// clean; with nothing left no commit is made.
func TestCommitLeftover(t *testing.T) {
	ctx := context.Background()
	_, root, branch, _ := laneRepo(t)
	tip := git(t, root, "rev-parse", "HEAD")
	m := LeftoverMessage{Run: "r1", Lane: "impl/1", TreeSHA256: "ab"}
	if sha, made, err := CommitLeftover(ctx, root, branch, m, at); err != nil || made || sha != tip {
		t.Fatalf("nothing left: %s %v %v", sha, made, err)
	}
	write(t, root, "src/new.txt", "new\n")
	write(t, root, "a.txt", "changed\n")
	sha, made, err := CommitLeftover(ctx, root, branch, m, at)
	if err != nil || !made {
		t.Fatalf("leftover: %v %v", made, err)
	}
	tr, _ := HeadTrailers(ctx, root, sha)
	if !IsLeftoverFor(tr, "r1", "impl/1") {
		t.Errorf("trailers %v", tr)
	}
	if ps, _ := Parents(ctx, root, sha); !reflect.DeepEqual(ps, []string{tip}) {
		t.Errorf("parents %v", ps)
	}
	if s, _ := ObserveRun(ctx, root, branch); !s.At(branch, sha) {
		t.Errorf("not clean at the leftover commit: %+v", s)
	}
}

// Every partial state of a reservation is told apart: nothing, a branch
// without its worktree, both.
func TestInspectLane(t *testing.T) {
	ctx := context.Background()
	_, root, _, lanes := laneRepo(t)
	base := git(t, root, "rev-parse", "HEAD")
	path, lb := LanePath(lanes, "r1", "impl", 1), LaneBranch("r1", "impl", 1)
	g, err := InspectLane(ctx, root, path, lb)
	if err != nil || g != (LaneGit{}) {
		t.Fatalf("nothing: %+v %v", g, err)
	}
	git(t, root, "branch", lb, base)
	if g, _ := InspectLane(ctx, root, path, lb); g.BranchTip != base || g.Worktree {
		t.Fatalf("branch only: %+v", g)
	}
	if err := AddLaneWorktree(ctx, root, path, lb); err != nil {
		t.Fatal(err)
	}
	g, _ = InspectLane(ctx, root, path, lb)
	if g.BranchTip != base || !g.Worktree || g.WorktreeBranch != lb || g.WorktreeHead != base {
		t.Fatalf("both: %+v", g)
	}
	// A fresh lane is refused on an existing branch.
	if err := CreateLane(ctx, root, path+"x", lb, base); !errors.Is(err, ErrBranchExists) {
		t.Errorf("create on an existing branch: %v", err)
	}
	other, ob := LanePath(lanes, "r1", "other", 1), LaneBranch("r1", "other", 1)
	if err := CreateLane(ctx, root, other, ob, base); err != nil {
		t.Fatal(err)
	}
	if g, _ := InspectLane(ctx, root, other, ob); !g.Worktree || g.WorktreeBranch != ob {
		t.Errorf("created: %+v", g)
	}
}

// laneWork makes a lane from the run's tip, lets change write in it and
// commits that as the lane's run commit; it returns the lane's base and
// tip.
func laneWork(t *testing.T, root, lanes, task string, change func(dir string)) (base, tip string) {
	t.Helper()
	ctx := context.Background()
	base = git(t, root, "rev-parse", "HEAD")
	path, lb := LanePath(lanes, "r1", task, 1), LaneBranch("r1", task, 1)
	if err := CreateLane(ctx, root, path, lb, base); err != nil {
		t.Fatal(err)
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		path = r
	}
	change(path)
	m := msg(task, 1)
	m.Lane = LaneName(task, 1)
	sha, made, err := Commit(ctx, path, lb, m, at)
	if err != nil || !made {
		t.Fatalf("lane commit: %v %v", made, err)
	}
	return base, sha
}

// Two lanes from one tip: the first is the fast case, the second a merge
// commit with both parents; a third that touches a path the first changed
// conflicts, attributed to the first lane's task.
func TestLaneCandidates(t *testing.T) {
	ctx := context.Background()
	_, root, branch, lanes := laneRepo(t)
	baseA, tipA := laneWork(t, root, lanes, "a", func(d string) { write(t, d, "src/a.txt", "a\n") })
	_, tipB := laneWork(t, root, lanes, "b", func(d string) { write(t, d, "src/b2.txt", "b\n") })
	_, tipC := laneWork(t, root, lanes, "c", func(d string) { write(t, d, "src/a.txt", "c\n") })

	ca, err := MakeLaneCandidate(ctx, root, baseA, baseA, tipA, LaneMergeMessage{Run: "r1", Lane: "a/1"}, at)
	if err != nil || !ca.Fast || ca.Commit != tipA {
		t.Fatalf("fast case: %+v %v", ca, err)
	}
	refs := git(t, root, "for-each-ref")
	if err := MoveRun(ctx, root, branch, baseA, ca.Commit, ""); err != nil {
		t.Fatal(err)
	}
	if git(t, root, "for-each-ref") == refs {
		t.Error("the move left the refs as they were")
	}

	cb, err := MakeLaneCandidate(ctx, root, tipA, baseA, tipB, LaneMergeMessage{Run: "r1", Lane: "b/1", TreeSHA256: "x"}, at)
	if err != nil || cb.Fast || cb.Commit == "" || cb.Conflicts != nil {
		t.Fatalf("merge: %+v %v", cb, err)
	}
	if ps, _ := Parents(ctx, root, cb.Commit); !reflect.DeepEqual(ps, []string{tipA, tipB}) {
		t.Errorf("parents %v", ps)
	}
	tr, _ := HeadTrailers(ctx, root, cb.Commit)
	if tr[TrailerKind] != KindLaneMerge || tr[TrailerLane] != "b/1" {
		t.Errorf("trailers %v", tr)
	}
	if err := MoveRun(ctx, root, branch, tipA, cb.Commit, ""); err != nil {
		t.Fatal(err)
	}
	if git(t, root, "cat-file", "blob", "HEAD:src/b2.txt") != "b" {
		t.Error("b's file is not on the run's branch")
	}

	cc, err := MakeLaneCandidate(ctx, root, cb.Commit, baseA, tipC, LaneMergeMessage{Run: "r1", Lane: "c/1"}, at)
	if err != nil || cc.Commit != "" || !reflect.DeepEqual(cc.Conflicts, []string{"src/a.txt"}) {
		t.Fatalf("conflict: %+v %v", cc, err)
	}
	who, err := AttributeConflicts(ctx, root, baseA, cb.Commit, "r1", cc.Conflicts)
	if err != nil || !reflect.DeepEqual(who, map[string][]string{"src/a.txt": {"a"}}) {
		t.Errorf("attribution: %v %v", who, err)
	}
	if s, _ := ObserveRun(ctx, root, branch); !s.At(branch, cb.Commit) {
		t.Errorf("a conflict changed the run's worktree: %+v", s)
	}
}

// A move updates branch, index and files together. Moving the branch first
// and then merging reproduces the failure the single merge avoids: git
// finds itself already up to date and keeps the old files.
func TestMoveRunMovesFilesWithTheBranch(t *testing.T) {
	ctx := context.Background()
	_, root, branch, lanes := laneRepo(t)
	base, tip := laneWork(t, root, lanes, "a", func(d string) { write(t, d, "a.txt", "new\n") })

	// The wrong order, on a copy of the situation: the ref first.
	t.Setenv("LC_ALL", "C")
	git(t, root, "update-ref", "refs/heads/"+branch, tip, base)
	out := git(t, root, "merge", "--ff-only", tip)
	if !strings.Contains(out, "Already up to date") {
		t.Fatalf("merge after update-ref: %s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "a\n" {
		t.Fatalf("a.txt = %q: the hazard did not reproduce", b)
	}
	if s, _ := ObserveRun(ctx, root, branch); len(s.Changed) == 0 {
		t.Fatal("the stale files show no change")
	}
	git(t, root, "reset", "-q", "--hard", base)

	if err := MoveRun(ctx, root, branch, base, tip, "gogol lane r1 a/1"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "new\n" {
		t.Errorf("a.txt = %q", b)
	}
	if s, _ := ObserveRun(ctx, root, branch); !s.At(branch, tip) {
		t.Errorf("after the move: %+v", s)
	}
	if ok, _ := MovedBy(ctx, root, branch, tip, "gogol lane r1 a/1"); !ok {
		t.Error("the reflog does not name the move")
	}
}

// A dirty tree, an untracked file and a branch moved meanwhile are each
// refused with nothing moved.
func TestMoveRunRefused(t *testing.T) {
	ctx := context.Background()
	for name, spoil := range map[string]func(t *testing.T, root, branch, base string){
		"dirty":     func(t *testing.T, root, _, _ string) { write(t, root, "a.txt", "dirty\n") },
		"untracked": func(t *testing.T, root, _, _ string) { write(t, root, "stray.txt", "x\n") },
		"moved": func(t *testing.T, root, branch, _ string) {
			write(t, root, "other.txt", "o\n")
			runCommit(t, root, branch, "other")
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, root, branch, lanes := laneRepo(t)
			base, tip := laneWork(t, root, lanes, "a", func(d string) { write(t, d, "src/a.txt", "a\n") })
			spoil(t, root, branch, base)
			before, _ := ObserveRun(ctx, root, branch)
			err := MoveRun(ctx, root, branch, base, tip, "")
			if !errors.Is(err, ErrNotMovable) {
				t.Fatalf("err = %v", err)
			}
			if after, _ := ObserveRun(ctx, root, branch); !reflect.DeepEqual(after, before) {
				t.Errorf("moved: %+v -> %+v", before, after)
			}
			if _, err := os.Stat(filepath.Join(root, "src", "a.txt")); err == nil {
				t.Error("the lane's file was written")
			}
		})
	}
}

// A fast-forward that stopped after writing some files (simulated) is
// seen: the state names the branch, HEAD and the changed paths.
func TestInterruptedMoveObserved(t *testing.T) {
	ctx := context.Background()
	_, root, branch, lanes := laneRepo(t)
	base, tip := laneWork(t, root, lanes, "a", func(d string) {
		write(t, d, "src/a.txt", "a\n")
		write(t, d, "src/z.txt", "z\n")
	})
	write(t, root, "src/a.txt", "a\n") // written before the stop
	s, err := ObserveRun(ctx, root, branch)
	if err != nil {
		t.Fatal(err)
	}
	if s.At(branch, base) || s.At(branch, tip) || s.BranchTip != base || !reflect.DeepEqual(s.Changed, []string{"src/a.txt"}) {
		t.Errorf("state: %+v", s)
	}
	me := &MoveError{State: s}
	if !strings.Contains(me.Error(), "src/a.txt") {
		t.Errorf("error does not name the path: %v", me)
	}
}

// A file written between the fast-forward and the after-check fails the
// move with the state seen: the branch is at the candidate, the path is
// named, and the error is a MoveError, not ErrNotMovable.
func TestMoveRunAfterCheckFails(t *testing.T) {
	ctx := context.Background()
	_, root, branch, lanes := laneRepo(t)
	base, tip := laneWork(t, root, lanes, "a", func(d string) { write(t, d, "src/a.txt", "a\n") })
	afterFastForward = func() { write(t, root, "src/a.txt", "spoiled\n") }
	defer func() { afterFastForward = nil }()
	err := MoveRun(ctx, root, branch, base, tip, "")
	var me *MoveError
	if !errors.As(err, &me) || errors.Is(err, ErrNotMovable) {
		t.Fatalf("err = %v", err)
	}
	if me.State.BranchTip != tip || !reflect.DeepEqual(me.State.Changed, []string{"src/a.txt"}) || !strings.Contains(err.Error(), "src/a.txt") {
		t.Errorf("state %+v, err %v", me.State, err)
	}
}
