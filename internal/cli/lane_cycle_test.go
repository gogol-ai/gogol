//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// laneProject is anchorProject with one lane task, impl, that overwrites
// a.go, and a shell task after it that needs the merged a.go. The lane's
// check, when run on the merge's candidate, locks the run worktree's index
// if LOCK_ON_CANDIDATE is set, so that the fast-forward fails.
func laneProject(t *testing.T) (dir, wf, state string) {
	t.Helper()
	dir, _, state = anchorProject(t)
	wf = writeWF(t, dir, `
version: v1
name: lanes
execution: {worktree: true, max_parallel: 2}
tasks:
  - id: impl
    executor: agent
    runner: fake
    prompt: prompts/do.md
    writes: [a.go]
    isolation: worktree
    checks:
      - name: lock
        command: 'case $PWD in *candidate*) [ -n "$LOCK_ON_CANDIDATE" ] && touch "$(git rev-parse --git-common-dir)/worktrees/$GOGOL_RUN_ID/index.lock";; esac; true'
  - id: after
    executor: shell
    command: 'grep -q cheated a.go'
    depends_on: [impl]
`)
	return dir, wf, state
}

// The whole cycle of a failed move: the fast-forward fails, the run waits
// with the intent open, a resume with the worktree half-moved is refused
// and prints the commands that restore it, those commands work, and a
// plain resume completes the merge and runs the dependent.
func TestLaneFailedMoveCycle(t *testing.T) {
	t.Parallel()
	dir, wf, state := laneProject(t)
	setenv(t, "LOCK_ON_CANDIDATE", "1")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	id := runID(t, out)
	if code == 0 || strings.Contains(out, "succeeded\n") && !strings.Contains(out, "running") {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	wt := worktreeOf(state, id)
	lock := filepath.Join(git(t, wt, "rev-parse", "--absolute-git-dir"), "index.lock")
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("the check did not lock the index: %v\n%s\n%s", err, out, errOut)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	unsetenv(t, "LOCK_ON_CANDIDATE")
	// What a fast-forward cut short could leave.
	if err := os.WriteFile(filepath.Join(wt, "a.go"), []byte("cheated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "a.go") || !strings.Contains(errOut, "reset --hard") {
		t.Fatalf("resume of a half-moved worktree: %d\n%s", code, errOut)
	}
	for _, line := range strings.Split(errOut, "\n") {
		c := strings.TrimSpace(line)
		if strings.HasPrefix(c, "git ") {
			if b, err := command(t, "/bin/sh", "-c", c).CombinedOutput(); err != nil {
				t.Fatalf("%s: %v\n%s", c, err, b)
			}
		}
	}
	if b := git(t, wt, "symbolic-ref", "--short", "HEAD"); b != "gogol/"+id {
		t.Errorf("HEAD is %q", b)
	}
	out, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state)
	if code != 0 {
		t.Fatalf("plain resume: %d\n%s\n%s", code, out, errOut)
	}
	if got := git(t, wt, "show", "HEAD:a.go"); got != "cheated" {
		t.Errorf("a.go on the run's branch: %q", got)
	}
}

// --approve of a lane task waiting for a person is refused, naming --retry
// and --reject; --reject is accepted.
func TestLaneApproveRefusedCLI(t *testing.T) {
	t.Parallel()
	dir, wf, state := laneProject(t)
	// The lane has no reply.<task> file (it is ignored, not committed).
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "needs_human") {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	_, errOut, code = gogol(t, dir, "resume", id, "--approve", "impl", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "--retry impl") || !strings.Contains(errOut, "--reject impl") {
		t.Fatalf("approve: %d\n%s", code, errOut)
	}
	out, errOut, code = gogol(t, dir, "resume", id, "--reject", "impl", "--state-dir", state)
	if code == 2 {
		t.Fatalf("reject refused: %d\n%s\n%s", code, out, errOut)
	}
}

// No replay with lanes. A run with a lane is not exported, and
// a cassette replayed with a workflow that adds a lane is refused, before
// anything is written or a run is created.
func TestLaneReplayRefused(t *testing.T) {
	t.Parallel()
	dir, wf, state := laneProject(t)
	out, errOut, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := runID(t, out)
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(st, "running") {
		t.Fatalf("the run did not finish:\n%s\n%s", st, errOut)
	}
	cas := filepath.Join(t.TempDir(), "cas")
	_, errOut, code := gogol(t, dir, "cassette", "export", id, cas, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "runs with lanes cannot be exported") {
		t.Errorf("export: %d %q", code, errOut)
	}
	if _, err := os.Stat(cas); !os.IsNotExist(err) {
		t.Errorf("export wrote %s: %v", cas, err)
	}

	rdir, rstate, _ := replayProject(t)
	_, recorded := recordAndExport(t, rdir, rstate, "examples/replay.yaml", 0)
	runs := func() int { e, _ := os.ReadDir(filepath.Join(rstate, "runs")); return len(e) }
	before := runs()
	y := fileText(t, filepath.Join(rdir, "examples", "replay.yaml"))
	edited := strings.Replace(y, `    writes: ["replay-demo/**"]
`, `    writes: ["replay-demo/**"]
    isolation: worktree
`, 1)
	if edited == y {
		t.Fatal("the workflow was not edited")
	}
	if err := os.WriteFile(filepath.Join(rdir, "examples", "lanes.yaml"), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errOut, code = gogol(t, rdir, "run", "--replay", recorded, "examples/lanes.yaml", "--state-dir", rstate)
	if code != 2 || !strings.Contains(errOut, "lanes are not replayed") || !strings.Contains(errOut, "no run was created") {
		t.Errorf("replay: %d %q", code, errOut)
	}
	if n := runs(); n != before {
		t.Errorf("a refused replay created a run (%d runs, %d before)", n, before)
	}
}

// conflictRun runs two lanes that write the same file: the first merges,
// the second conflicts and halts the run.
func conflictRun(t *testing.T) (dir, state, id, out string) {
	t.Helper()
	dir, _, state = anchorProject(t)
	setenv(t, "FAKE_EDIT", "")
	setenv(t, "FAKE_EDIT_TASK", "a.go")
	wf := writeWF(t, dir, `
version: v1
name: lanes
execution: {worktree: true, max_parallel: 1}
tasks:
  - id: group-1
    executor: agent
    runner: fake
    prompt: prompts/do.md
    writes: [a.go]
    isolation: worktree
  - id: group-2
    executor: agent
    runner: fake
    prompt: prompts/do.md
    writes: [a.go]
    isolation: worktree
`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	return dir, state, runID(t, out), out
}

// Status of a conflict. Two lanes write the same file: the
// first merges, the second conflicts and halts the run; status shows each
// lane, the merge, the conflict with the merged task, the halt and how to
// retry.
func TestLaneStatus(t *testing.T) {
	t.Parallel()
	dir, state, id, out := conflictRun(t)
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	lines := map[string]string{}
	for _, l := range strings.Split(st, "\n") {
		for _, task := range []string{"group-1", "group-2"} {
			if strings.HasPrefix(l, task+" ") {
				lines[task] = l
			}
		}
	}
	lanes := filepath.Join(state, "worktrees", id+".lanes")
	for _, want := range []string{"succeeded", "lane: " + filepath.Join(lanes, "group-1.1") + " (gogol/lane/" + id + "/group-1/1 from ", "merged at "} {
		if !strings.Contains(lines["group-1"], want) {
			t.Errorf("group-1 lacks %q:\n%s", want, st)
		}
	}
	for _, want := range []string{"failed", "merge_conflict", "lane: " + filepath.Join(lanes, "group-2.1") + " (gogol/lane/" + id + "/group-2/1 from ",
		"conflict in 1 path with group-1", "gogol resume " + id + " --retry group-2"} {
		if !strings.Contains(lines["group-2"], want) {
			t.Errorf("group-2 lacks %q:\n%s", want, st)
		}
	}
	if !strings.Contains(st, "Halted:   merge_conflict (task group-2)") || !strings.Contains(st, "--retry group-2 clears it") {
		t.Errorf("no halt line:\n%s", st)
	}
	// The run's own output ends with the same status.
	if !strings.Contains(out, "conflict in 1 path with group-1") {
		t.Errorf("run output:\n%s", out)
	}
}

// Gogol worktree remove removes the run's lanes: a lane with
// uncommitted changes refuses it without --force and nothing is removed;
// with --force the merged lane's branch is deleted and the conflicted
// lane's branch is kept and printed.
func TestLaneWorktreeRemove(t *testing.T) {
	t.Parallel()
	dir, state, id, _ := conflictRun(t)
	lanes := filepath.Join(state, "worktrees", id+".lanes")
	l1, l2 := filepath.Join(lanes, "group-1.1"), filepath.Join(lanes, "group-2.1")
	b1, b2 := "gogol/lane/"+id+"/group-1/1", "gogol/lane/"+id+"/group-2/1"
	if err := os.WriteFile(filepath.Join(l2, "stray.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errOut, code := gogol(t, dir, "worktree", "remove", id, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "lane "+l2+" has uncommitted changes (stray.txt)") || !strings.Contains(errOut, "nothing was removed") {
		t.Fatalf("remove with a dirty lane: %d\n%s", code, errOut)
	}
	for _, p := range []string{l1, l2, worktreeOf(state, id)} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
	out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--force", "--state-dir", state)
	if code != 0 {
		t.Fatalf("remove --force: %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{"Removed lane worktree " + l1, "Removed lane worktree " + l2, "Deleted lane branch " + b1,
		"Kept lane branch " + b2, "the run's branch does not contain it", "git branch -D " + b2, "Removed worktree "} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if git(t, dir, "branch", "--list", b1) != "" || git(t, dir, "branch", "--list", b2) == "" {
		t.Errorf("branches: %q", git(t, dir, "branch", "--list", "gogol/lane/*"))
	}
	if _, err := os.Stat(lanes); !os.IsNotExist(err) {
		t.Errorf("%s left: %v", lanes, err)
	}
	if wl := git(t, dir, "worktree", "list"); strings.Contains(wl, ".lanes") {
		t.Errorf("lane worktrees still listed:\n%s", wl)
	}
}

// A lane switched to a detached HEAD with a commit of its own is not
// removed, even with --force: the commit would have no reference left.
func TestLaneWorktreeRemoveOffBranch(t *testing.T) {
	t.Parallel()
	dir, state, id, _ := conflictRun(t)
	l2 := filepath.Join(state, "worktrees", id+".lanes", "group-2.1")
	git(t, l2, "switch", "-q", "--detach")
	if err := os.WriteFile(filepath.Join(l2, "mine.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, l2, "add", "mine.txt")
	gitAs(t, l2, "commit", "-q", "-m", "mine")
	for _, args := range [][]string{{"worktree", "remove", id}, {"worktree", "remove", id, "--force"}} {
		_, errOut, code := gogol(t, dir, append(args, "--state-dir", state)...)
		if code != 2 || !strings.Contains(errOut, "lane "+l2+": its HEAD is detached") || !strings.Contains(errOut, "nothing was removed") {
			t.Fatalf("%v: %d\n%s", args, code, errOut)
		}
		for _, p := range []string{l2, filepath.Join(state, "worktrees", id+".lanes", "group-1.1"), worktreeOf(state, id)} {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("%v: %s was removed", args, p)
			}
		}
	}
}
