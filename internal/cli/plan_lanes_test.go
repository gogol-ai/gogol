//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const lanesTasks = `# Tasks

## 1. First

Depends on: none

- [ ] 1.1 write the first thing

## 2. Second

Depends on: none

- [ ] 2.1 write the second thing
`

// lanesAgent is the stand-in agent of the lane plan tests. A group writes
// src/g<n>.txt, with the files it found in src, and ticks its own box.
// LANE_SHARED makes every group write shared.txt too, so that two lanes
// conflict; LANE_GREEDY makes group 1 tick group 2's box as well.
const lanesAgent = `#!/bin/sh
cat >/dev/null
n=${GOGOL_TASK_ID#group-}
mkdir -p src
seen=$(ls src | tr '\n' ' ')
printf '%s' "$seen" > src/g$n.txt
[ -n "$LANE_SHARED" ] && echo "$GOGOL_TASK_ID" > shared.txt
pat="$n"
[ -n "$LANE_GREEDY" ] && [ "$n" = 1 ] && pat="[12]"
sed "s/^- \[ \] \($pat\)\./- [x] \1./" c/tasks.md > c/tasks.md.new && mv c/tasks.md.new c/tasks.md
printf '{"type":"result","is_error":false,"result":"done\\n{\\"verdict\\":\\"pass\\",\\"reason\\":\\"ok\\"}","session_id":"s"}\n'
`

const lanesPlanProfile = `version: v1
lanes: true
execution:
  worktree: true
  max_parallel: 2
task:
  runner: plan-agent
  timeout: 1m
group_writes:
  1: ["src/g1.txt", "shared.txt"]
  2: ["src/g2.txt", "shared.txt"]
  3: ["src/g3.txt"]
`

// lanesProject is a committed repository with change c (tasks), a plan
// of it with lanes in o, and the stand-in agent on PATH.
func lanesProject(t *testing.T, tasks string) (dir, state string) {
	t.Helper()
	noIdentityGit(t)
	dir = planDir(t)
	writeFile(t, filepath.Join(dir, "c", "tasks.md"), tasks, 0o644)
	profile := lanesPlanProfile
	if !strings.Contains(tasks, "## 3.") {
		profile = strings.TrimSuffix(profile, "  3: [\"src/g3.txt\"]\n")
	}
	writeFile(t, filepath.Join(dir, "p.yaml"), profile, 0o644)
	writeFile(t, filepath.Join(dir, ".gitignore"), "bin/\nxdg/\n", 0o644)
	out, errOut, code := gogol(t, dir, "plan", "openspec", "c", "--out", "o", "--profile", "p.yaml")
	if code != 0 {
		t.Fatalf("plan: %d\n%s", code, errOut)
	}
	if !strings.Contains(out, "Groups that do not depend on each other run in their own worktrees, up to\nmax_parallel at a time, and are merged into the run's branch as each ends.\n") || strings.Contains(out, "one at a time") {
		t.Fatalf("plan output:\n%s", out)
	}
	writeFile(t, filepath.Join(dir, "o", "runners", "plan-agent.yaml"), planRunner, 0o644)
	writeFile(t, filepath.Join(dir, "bin", "gogol-plan-agent"), lanesAgent, 0o755)
	setenv(t, "PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+getenv(t, "PATH"))
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", "-A")
	gitAs(t, dir, "commit", "-q", "-m", "init")
	return dir, t.TempDir()
}

func taskStates(out string) map[string]string {
	state := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && strings.HasPrefix(f[0], "group-") {
			state[f[0]] = f[1]
		}
	}
	return state
}

// Groups as lanes. Two independent lanes tick their own
// groups and merge, and the group after both starts from both merges: the
// run's tasks.md has every box ticked, and gogol edited none of them.
func TestPlanLanesMergeAndTick(t *testing.T) {
	t.Parallel()
	dir, state := lanesProject(t, lanesTasks+"\n## 3. Both\n\nDepends on: 1, 2\n\n- [ ] 3.1 put them together\n")
	out, errOut, code := gogol(t, dir, "run", "o/workflow.yaml", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	tree := worktreeOf(state, runID(t, out))
	tasks := fileText(t, filepath.Join(tree, "c", "tasks.md"))
	for _, want := range []string{"- [x] 1.1", "- [x] 2.1", "- [x] 3.1"} {
		if !strings.Contains(tasks, want) {
			t.Errorf("tasks.md lacks %q:\n%s", want, tasks)
		}
	}
	if seen := fileText(t, filepath.Join(tree, "src", "g3.txt")); seen != "g1.txt g2.txt " {
		t.Errorf("group 3 saw %q in src", seen)
	}
	if v, errOut, code := gogol(t, dir, "verify", runID(t, out), "--state-dir", state); code != 0 {
		t.Errorf("verify: %d\n%s\n%s", code, v, errOut)
	}
}

// One group conflicts. Its group stays unticked in the
// run's tasks.md, and planning the run's worktree again plans it alone.
func TestPlanLanesConflictLeavesTheGroupOpen(t *testing.T) {
	t.Parallel()
	dir, state := lanesProject(t, lanesTasks)
	setenv(t, "LANE_SHARED", "1")
	out, errOut, code := gogol(t, dir, "run", "o/workflow.yaml", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "merge_conflict") {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	tree := worktreeOf(state, runID(t, out))
	tasks := fileText(t, filepath.Join(tree, "c", "tasks.md"))
	st := taskStates(out)
	merged, open := "1", "2"
	if st["group-1"] != "succeeded" {
		merged, open = "2", "1"
	}
	if st["group-"+merged] != "succeeded" || st["group-"+open] != "failed" {
		t.Fatalf("states %v\n%s", st, out)
	}
	if !strings.Contains(tasks, "- [x] "+merged+".1") || !strings.Contains(tasks, "- [ ] "+open+".1") {
		t.Errorf("tasks.md:\n%s", tasks)
	}
	again, errOut, code := gogol(t, tree, "plan", "openspec", "c", "--out", "o2", "--profile", filepath.Join(dir, "p.yaml"))
	if code != 0 || !strings.Contains(again, "(1 task: group-"+open+")") || !strings.Contains(again, "Left out as finished: group "+merged) {
		t.Errorf("plan again: %d\n%s\n%s", code, again, errOut)
	}
}

// A lane changes only its own boxes. Group 1 ticks
// group 2's box too: tasks-scope fails in its lane and nothing of it is
// merged, while group 2 is.
func TestPlanLanesScope(t *testing.T) {
	t.Parallel()
	dir, state := lanesProject(t, lanesTasks)
	setenv(t, "LANE_GREEDY", "1")
	out, errOut, code := gogol(t, dir, "run", "o/workflow.yaml", "--state-dir", state)
	if code != 1 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	if st := taskStates(out); st["group-1"] != "failed" || st["group-2"] != "succeeded" {
		t.Fatalf("states %v\n%s", st, out)
	}
	id := runID(t, out)
	if !strings.Contains(out, "tasks-scope") {
		t.Errorf("the failing check is not named:\n%s", out)
	}
	tree := worktreeOf(state, id)
	if exists(filepath.Join(tree, "src", "g1.txt")) {
		t.Errorf("group 1's work was merged")
	}
	tasks := fileText(t, filepath.Join(tree, "c", "tasks.md"))
	if !strings.Contains(tasks, "- [ ] 1.1") || !strings.Contains(tasks, "- [x] 2.1") {
		t.Errorf("tasks.md:\n%s", tasks)
	}
}
