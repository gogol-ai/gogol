//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const e2eTasks = `# Tasks

## 1. Parser

Depends on: none

- [ ] 1.1 Parse the input

## 2. Format

Depends on: none

- [ ] 2.1 Format the output

## 3. Command

Depends on: 1, 2

- [ ] 3.1 Put them together
`

const e2eProfile = `version: v1
lanes: true
execution:
  worktree: true
  max_parallel: 2
task:
  runner: fake-agent
  timeout: 2m
group_writes:
  1: ["lanes-demo/group-1.txt"]
  2: ["lanes-demo/group-2.txt"]
  3: ["lanes-demo/group-3.txt"]
final:
  - id: suite
    command: test -f lanes-demo/group-1.txt && test -f lanes-demo/group-2.txt && test -f lanes-demo/group-3.txt
`

// e2eProject is a committed repository with an OpenSpec change of two
// independent groups and one that depends on both, planned with lanes, and
// the stand-in agent of examples/runners on PATH.
func e2eProject(t *testing.T, profile string) (dir, state string) {
	t.Helper()
	return e2eProjectWith(t, e2eTasks, profile)
}

// e2eProjectWith is e2eProject with another tasks.md.
func e2eProjectWith(t *testing.T, tasksMD, profile string) (dir, state string) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	isolateGit(t)
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	for _, p := range []string{"examples/runners/fake-agent.yaml", "examples/runners/gogol-fake-agent"} {
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, "gogol-fake-agent") {
			mode = 0o755
		}
		writeFile(t, filepath.Join(dir, p), fileText(t, filepath.Join(root, p)), mode)
	}
	change := filepath.Join(dir, "openspec", "changes", "demo")
	writeFile(t, filepath.Join(change, "tasks.md"), tasksMD, 0o644)
	writeFile(t, filepath.Join(change, "proposal.md"), "# Proposal\n", 0o644)
	writeFile(t, filepath.Join(dir, ".gogol", "plan.yaml"), profile, 0o644)
	if out, errOut, code := gogol(t, dir, "plan", "openspec", "openspec/changes/demo", "--out", "plans/demo"); code != 0 {
		t.Fatalf("plan: %d\n%s\n%s", code, out, errOut)
	}
	writeFile(t, filepath.Join(dir, "plans", "demo", "runners", "fake-agent.yaml"), fileText(t, filepath.Join(root, "examples", "runners", "fake-agent.yaml")), 0o644)
	if out, errOut, code := gogol(t, dir, "validate", "plans/demo/workflow.yaml"); code != 0 {
		t.Fatalf("validate: %d\n%s\n%s", code, out, errOut)
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", "-A")
	gitAs(t, dir, "commit", "-q", "-m", "init")
	setenv(t, "PATH", filepath.Join(dir, "examples", "runners")+string(os.PathListSeparator)+getenv(t, "PATH"))
	meet := t.TempDir()
	setenv(t, "FAKE_MEET_DIR", meet)
	setenv(t, "FAKE_MEET", "group-1 group-2")
	state = t.TempDir()
	if real, err := filepath.EvalSymlinks(state); err == nil {
		state = real
	}
	return dir, state
}

// Groups 1 and 2 run at the same time, each in its
// lane; group 3 starts after both merges and its lane holds both groups'
// files; the final task runs on the merged tree; gogol verify verifies the
// run and gogol land lands it.
func TestLanesEndToEnd(t *testing.T) {
	t.Parallel()
	dir, state := e2eProject(t, e2eProfile)
	out, errOut, code := gogol(t, dir, "run", "plans/demo/workflow.yaml", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	meet := getenv(t, "FAKE_MEET_DIR")
	for _, g := range []string{"group-1", "group-2"} {
		if !exists(filepath.Join(meet, g+".met")) {
			t.Errorf("%s did not run at the same time as the other group", g)
		}
	}
	tree := worktreeOf(state, id)
	if seen := strings.TrimSpace(fileText(t, filepath.Join(tree, "lanes-demo", "group-3.txt"))); seen != "group-1.txt group-2.txt" {
		t.Errorf("group 3's lane held %q", seen)
	}
	tasks := fileText(t, filepath.Join(tree, "openspec", "changes", "demo", "tasks.md"))
	for _, want := range []string{"- [x] 1.1", "- [x] 2.1", "- [x] 3.1"} {
		if !strings.Contains(tasks, want) {
			t.Errorf("tasks.md lacks %q:\n%s", want, tasks)
		}
	}
	st := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			st[f[0]] = f[1]
		}
	}
	if st["suite"] != "succeeded" {
		t.Errorf("the final task: %q\n%s", st["suite"], out)
	}
	if v, errOut, code := gogol(t, dir, "verify", id, "--state-dir", state); code != 0 || !strings.Contains(v, "verified") {
		t.Fatalf("verify: %d\n%s\n%s", code, v, errOut)
	}
	// gogol push publishes the run's branch, merges included.
	bare := filepath.Join(t.TempDir(), "remote.git")
	git(t, dir, "init", "-q", "--bare", bare)
	git(t, dir, "remote", "add", "origin", bare)
	if p, errOut, code := gogol(t, dir, "push", id, "--remote", "origin", "--state-dir", state); code != 0 {
		t.Fatalf("push: %d\n%s\n%s", code, p, errOut)
	}
	if got, want := git(t, bare, "rev-parse", "gogol/"+id+"^{tree}"), git(t, tree, "rev-parse", "HEAD^{tree}"); got != want {
		t.Errorf("pushed tree %s, run's tree %s", got, want)
	}
	if l, errOut, code := gogol(t, dir, "land", id, "--state-dir", state); code != 0 || !strings.Contains(l, "Landed run "+id+" into main") {
		t.Fatalf("land: %d\n%s\n%s", code, l, errOut)
	}
	for _, f := range []string{"group-1.txt", "group-2.txt", "group-3.txt"} {
		if !exists(filepath.Join(dir, "lanes-demo", f)) {
			t.Errorf("main lacks lanes-demo/%s after land", f)
		}
	}
	if got := fileText(t, filepath.Join(dir, "openspec", "changes", "demo", "tasks.md")); got != tasks {
		t.Errorf("main's tasks.md:\n%s", got)
	}
}

// e2eInferredTasks has no Depends on: line. With the areas of e2eProfile,
// groups 1 and 2 cannot meet, and group 3 names the files of both.
const e2eInferredTasks = `# Tasks

## 1. Parser

- [ ] 1.1 Parse the input

## 2. Format

- [ ] 2.1 Format the output

## 3. Command

- [ ] 3.1 Put ` + "`lanes-demo/group-1.txt`" + ` and ` + "`lanes-demo/group-2.txt`" + ` together
`

// A plan without Depends on: lines whose
// areas do not meet runs groups 1 and 2 at the same time in lanes, and
// group 3, whose task names their files, after both merges.
func TestLanesEndToEndInferred(t *testing.T) {
	t.Parallel()
	dir, state := e2eProjectWith(t, e2eInferredTasks, strings.Replace(e2eProfile, "lanes: true\n", "lanes: true\ninfer_dependencies: true\n", 1))
	wf := fileText(t, filepath.Join(dir, "plans", "demo", "workflow.yaml"))
	for _, want := range []string{
		"- group-1 # inferred: group-1 writes lanes-demo/group-1.txt, group-3 names lanes-demo/group-1.txt\n",
		"- group-2 # inferred: group-2 writes lanes-demo/group-2.txt, group-3 names lanes-demo/group-2.txt\n",
	} {
		if !strings.Contains(wf, want) {
			t.Errorf("workflow lacks %q:\n%s", want, wf)
		}
	}
	if strings.Count(wf, "depends_on:") != 2 { // group-3 and suite
		t.Errorf("want depends_on on group-3 and suite only:\n%s", wf)
	}
	out, errOut, code := gogol(t, dir, "run", "plans/demo/workflow.yaml", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	meet := getenv(t, "FAKE_MEET_DIR")
	for _, g := range []string{"group-1", "group-2"} {
		if !exists(filepath.Join(meet, g+".met")) {
			t.Errorf("%s did not run at the same time as the other group", g)
		}
	}
	tree := worktreeOf(state, id)
	if seen := strings.TrimSpace(fileText(t, filepath.Join(tree, "lanes-demo", "group-3.txt"))); seen != "group-1.txt group-2.txt" {
		t.Errorf("group 3's lane held %q", seen)
	}
	if v, errOut, code := gogol(t, dir, "verify", id, "--state-dir", state); code != 0 || !strings.Contains(v, "verified") {
		t.Fatalf("verify: %d\n%s\n%s", code, v, errOut)
	}
}

// Group 2 fails its check. Group 1's merged work
// stays on the run's branch, group 3 is blocked.
func TestLanesEndToEndGroupFails(t *testing.T) {
	t.Parallel()
	dir, state := e2eProject(t, e2eProfile+"group_checks:\n  2:\n    - {name: fails, command: \"false\"}\n")
	out, errOut, code := gogol(t, dir, "run", "plans/demo/workflow.yaml", "--state-dir", state)
	if code != 1 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	st := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			st[f[0]] = f[1]
		}
	}
	for task, want := range map[string]string{"group-1": "succeeded", "group-2": "failed", "group-3": "blocked", "suite": "blocked"} {
		if st[task] != want {
			t.Errorf("%s is %q, want %q\n%s", task, st[task], want, out)
		}
	}
	branch := "gogol/" + id
	files := git(t, dir, "ls-tree", "-r", "--name-only", branch, "lanes-demo")
	if files != "lanes-demo/group-1.txt" {
		t.Errorf("lanes-demo on %s: %q", branch, files)
	}
	tasks := git(t, dir, "show", branch+":openspec/changes/demo/tasks.md")
	if !strings.Contains(tasks, "- [x] 1.1") || !strings.Contains(tasks, "- [ ] 2.1") || !strings.Contains(tasks, "- [ ] 3.1") {
		t.Errorf("tasks.md on %s:\n%s", branch, tasks)
	}
}
