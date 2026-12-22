//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The whole behaviour of assumption approval, on the repository's example
// and on a generated plan.

// assumptionsExample is a committed repository holding
// examples/assumptions.yaml with its runner, the stand-in agent (on PATH
// until noAgent is called) and its prompt.
func assumptionsExample(t *testing.T) (dir, state string, noAgent func()) {
	t.Helper()
	isolateGit(t)
	setenv(t, "HOME", t.TempDir())
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	for _, p := range []string{"examples/assumptions.yaml", "examples/runners/fake-agent.yaml", "examples/runners/gogol-fake-agent",
		"examples/prompts/assumptions-report.md"} {
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, "gogol-fake-agent") {
			mode = 0o755
		}
		writeFile(t, filepath.Join(dir, p), fileText(t, filepath.Join(root, p)), mode)
	}
	writeFile(t, filepath.Join(dir, "README"), "demo\n", 0o644)
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	path := getenv(t, "PATH")
	setenv(t, "PATH", filepath.Join(dir, "examples", "runners")+string(os.PathListSeparator)+path)
	state = t.TempDir()
	if real, err := filepath.EvalSymlinks(state); err == nil {
		state = real
	}
	return dir, state, func() { setenv(t, "PATH", path) }
}

// The decisions file the example's comment shows.
const exampleDecisions = `task: report
attempt: 1
decisions:
  - id: a1.1
    decision: accept
  - id: a1.2
    decision: reject
    answer: An empty search answers 404
`

// Run, wait, one rejection, the granted attempt, success, verify, land.
func TestAssumptionsExample(t *testing.T) {
	t.Parallel()
	dir, state, _ := assumptionsExample(t)
	if !strings.Contains(fileText(t, filepath.Join(dir, "examples", "assumptions.yaml")), strings.ReplaceAll("\n"+strings.TrimSuffix(exampleDecisions, "\n"), "\n", "\n#   ")) {
		t.Error("the example's comment does not show the decisions file this test gives")
	}
	out, errOut, code := gogol(t, dir, "run", "examples/assumptions.yaml", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "Status:   needs_human") {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	for _, want := range []string{"report: waits for a decision on 2 assumptions\n    a1.1 worker: Times are in UTC\n    a1.2 worker: An empty search answers 200\n",
		"--assumption-decisions FILE"} {
		if !strings.Contains(out, want) {
			t.Errorf("closing message lacks %q:\n%s", want, out)
		}
	}
	if line := statusLine(t, dir, state, id, "show"); !strings.Contains(line, "pending") {
		t.Errorf("the dependent did not wait: %s", line)
	}
	branch := "gogol/" + id
	base := git(t, dir, "rev-parse", "HEAD")
	if git(t, dir, "rev-parse", "refs/heads/"+branch) != base {
		t.Error("the wait committed")
	}

	f := decisionsFile(t, dir, "decisions.yaml", exampleDecisions)
	out, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state, "--assumption-decisions", f, "--reason", "404 is what clients expect")
	if code != 0 || !strings.Contains(out, "Status:   succeeded") {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if line := statusLine(t, dir, state, id, "report"); !strings.Contains(line, "verdict pass") || !strings.Contains(line, "assumptions: 1 accepted, 1 rejected") {
		t.Errorf("status of report: %s", line)
	}
	wt := worktreeOf(state, id)
	if got := fileText(t, filepath.Join(wt, "assumptions-demo", "report.txt")); got != "times are in UTC\nan empty search answers 404\n" {
		t.Errorf("report = %q", got)
	}
	sent := fileText(t, filepath.Join(state, "runs", id, "artifacts", "report", "2", "prompt.md"))
	for _, want := range []string{"keep to them: an accepted assumption stands",
		"--- gogol: operator decisions for this task ---\n", "accepted a1.1: Times are in UTC\nrejected a1.2: An empty search answers 200\n  answer: An empty search answers 404\n--- end of operator decisions ---\n"} {
		if !strings.Contains(sent, want) {
			t.Errorf("attempt 2 was not sent %q:\n%s", want, sent)
		}
	}
	tip := git(t, dir, "rev-parse", "refs/heads/"+branch)
	if tip == base {
		t.Fatal("the success made no run commit")
	}

	out, errOut, code = gogol(t, dir, "verify", id, "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "verified") || !strings.Contains(out, "the deciding attempt reported none; stored assumptions match the journal") {
		t.Fatalf("verify: %d\n%s\n%s", code, out, errOut)
	}
	out, errOut, code = gogol(t, dir, "land", id, "--state-dir", state)
	if code != 0 || fileText(t, filepath.Join(dir, "assumptions-demo", "report.txt")) != "times are in UTC\nan empty search answers 404\n" {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
}

// Both accepted: nothing runs again, and the acceptance is what commits.
func TestAssumptionsExampleAccepted(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := assumptionsExample(t)
	out, _, _ := gogol(t, dir, "run", "examples/assumptions.yaml", "--state-dir", state)
	id := runID(t, out)
	noAgent() // an attempt would fail without its program
	f := decisionsFile(t, dir, "decisions.yaml", "task: report\nattempt: 1\ndecisions:\n  - {id: a1.1, decision: accept}\n  - {id: a1.2, decision: accept}\n")
	out, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state, "--assumption-decisions", f)
	if code != 0 || !strings.Contains(out, "Status:   succeeded") {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if line := statusLine(t, dir, state, id, "report"); !strings.Contains(line, "2 assumptions accepted") || !strings.Contains(line, "1/1") {
		t.Errorf("status of report: %s", line)
	}
	msg := git(t, dir, "log", "-1", "--format=%B", "refs/heads/gogol/"+id)
	if !strings.Contains(msg, "Gogol-Decision: accept-assumptions") {
		t.Errorf("commit message:\n%s", msg)
	}
	out, errOut, code = gogol(t, dir, "verify", id, "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "2 assumptions accepted") {
		t.Fatalf("verify: %d\n%s\n%s", code, out, errOut)
	}
}

// A cassette of a run that waits for its assumptions replays to the same
// wait, with no agent, and the replayed run takes no decisions.
func TestAssumptionsCassette(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := assumptionsExample(t)
	src, cas := recordAndExport(t, dir, state, "examples/assumptions.yaml", 1)
	noAgent()
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if !strings.Contains(out, "Status:   needs_human") ||
		!strings.Contains(out, "report: waits for a decision on 2 assumptions\n    a1.1 worker: Times are in UTC\n    a1.2 worker: An empty search answers 200\n") {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if id == src {
		t.Fatal("the replay is not a new run")
	}
	if strings.Contains(out, "--assumption-decisions") || !strings.Contains(out, "A replayed run is not resumed") {
		t.Errorf("the replay offers decisions:\n%s", out)
	}
	if a, b := trees(t, dir, state, src, "report"), trees(t, dir, state, id, "report"); a[0] != b[0] {
		t.Errorf("trees differ: %v, %v", a, b)
	}
	f := decisionsFile(t, dir, "decisions.yaml", exampleDecisions)
	out, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state, "--assumption-decisions", f)
	if code == 0 || !strings.Contains(errOut, "replay") {
		t.Fatalf("resume of the replay: %d\n%s\n%s", code, out, errOut)
	}
	if line := statusLine(t, dir, state, id, "report"); !strings.Contains(line, "needs_human") {
		t.Errorf("status: %s", line)
	}
	// The recorded run still takes them.
	setenv(t, "PATH", filepath.Join(dir, "examples", "runners")+string(os.PathListSeparator)+getenv(t, "PATH"))
	if out, errOut, code := gogol(t, dir, "resume", src, "--state-dir", state, "--assumption-decisions", f); code != 0 {
		t.Fatalf("resume of the recorded run: %d\n%s\n%s", code, out, errOut)
	}
}

// The stand-in agent of the plan under assumption approval: it saves what
// it was sent, ticks its group's boxes, and reports one assumption unless
// it was sent operator decisions.
const assumingPlanAgent = `#!/bin/sh
prompt=$(cat)
printf '%s' "$prompt" > "$PLAN_SENT/$GOGOL_TASK_ID.$GOGOL_ATTEMPT"
n=${GOGOL_TASK_ID#group-}
sed "s/^- \[ \] $n\./- [x] $n./" c/tasks.md > c/tasks.md.new && mv c/tasks.md.new c/tasks.md
a='[{\"decision\":\"Indent with tabs\",\"reason\":\"The tasks do not say\",\"impact\":\"every file\"}]'
case "$prompt" in *"--- gogol: operator decisions for this task ---"*) a='[]' ;; esac
printf '{"type":"result","is_error":false,"result":"done\\n{\\"verdict\\":\\"pass\\",\\"reason\\":\\"ok\\",\\"assumptions\\":%s}","session_id":"s-%s"}\n' "$a" "$GOGOL_TASK_ID"
`

// The same over a generated plan: the generated prompt asks for the
// assumptions, and the attempt a rejection grants is sent the generated
// instruction to keep to the operator's decisions and the decisions.
func TestAssumptionsPlan(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	dir := planDir(t)
	writeFile(t, filepath.Join(dir, "c", "tasks.md"), "# Tasks\n\n## 1. Only\n\n- [ ] 1.1 write the only thing\n", 0o644)
	writeFile(t, filepath.Join(dir, "p.yaml"), "version: v1\nexecution:\n  assumption_approval: task\ntask:\n  runner: plan-agent\n  timeout: 1m\n", 0o644)
	if _, errOut, code := gogol(t, dir, "plan", "openspec", "c", "--out", "o", "--profile", "p.yaml"); code != 0 {
		t.Fatalf("plan: %d\n%s", code, errOut)
	}
	writeFile(t, filepath.Join(dir, "o", "runners", "plan-agent.yaml"), planRunner, 0o644)
	bin, sent := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(bin, "gogol-plan-agent"), assumingPlanAgent, 0o755)
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
	setenv(t, "PLAN_SENT", sent)
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	state := t.TempDir()
	out, errOut, code := gogol(t, dir, "run", "o/workflow.yaml", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "group-1: waits for a decision on 1 assumption\n    a1.1 worker: Indent with tabs\n") {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	first := fileText(t, filepath.Join(sent, "group-1.1"))
	if !strings.Contains(first, "\n## Assumptions\n\nIn \"assumptions\" on that line, list every decision you took") || strings.Contains(first, "--- gogol: operator decisions") {
		t.Errorf("attempt 1 was sent:\n%s", first)
	}
	f := decisionsFile(t, dir, "d.yaml", "task: group-1\nattempt: 1\ndecisions:\n  - {id: a1.1, decision: reject, answer: Indent with two spaces}\n")
	out, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state, "--assumption-decisions", f)
	if code != 0 || !strings.Contains(out, "Status:   succeeded") {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	second := fileText(t, filepath.Join(sent, "group-1.2"))
	for _, want := range []string{
		"they are settled: an accepted\ndecision is a requirement, and where the operator rejected one, follow the\noperator's answer instead. Do not replace a settled decision silently",
		"--- gogol: operator decisions for this task ---\nThe operator of this run decided the assumptions earlier attempts of this task reported.\n" +
			"rejected a1.1: Indent with tabs\n  answer: Indent with two spaces\n--- end of operator decisions ---",
	} {
		if !strings.Contains(second, want) {
			t.Errorf("attempt 2 was not sent %q:\n%s", want, second)
		}
	}
	if strings.Index(second, "## Assumptions") > strings.Index(second, "--- gogol: operator decisions") {
		t.Error("the decisions come before the prompt")
	}
}
