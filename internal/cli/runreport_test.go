//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var reportHead = regexp.MustCompile("(?m)^`([0-9a-f]{64})`$")

// A worktree run whose guarded task made a run commit: the report names the
// base and final commits, the task and its checks, says the run is not
// verified and no decision was made, and gives a head gogol journal accepts.
// It is the same twice, and a later verification shows in it.
func TestReportWorktreeRun(t *testing.T) {
	t.Parallel()
	dir, _, state := landProject(t, true)
	wf := writeWF(t, dir, `version: v1
name: land
tasks:
  - id: build
    executor: shell
    command: "printf 'built\n' > build.txt"
    writes: ["build.txt"]
    checks:
      - {name: exists, command: "test -f build.txt"}
      - {name: content, command: "grep -q built build.txt"}
`)
	base := git(t, dir, "rev-parse", "main")
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	tip := git(t, dir, "rev-parse", "gogol/"+id)

	rep, errOut, code := gogol(t, dir, "report", id, "--state-dir", state)
	if code != 0 || errOut != "" {
		t.Fatalf("report: %d %s\n%s", code, errOut, rep)
	}
	for _, want := range []string{
		"# gogol run `" + id + "`\n",
		"- **Workflow:** `land`, snapshot sha256 `",
		"- **Status:** succeeded\n",
		"- **Base commit:** `" + base + "`\n",
		"- **Final commit:** `" + tip + "` (run commit of task `build`, attempt 1)\n",
		"- **Branch:** `gogol/" + id + "`\n",
		"| `build` | shell | succeeded | 1/1 | attempt 1 | 2/2 passed | — | — | — |\n",
		"| `build` | 1 | exists | passed | 0 |\n",
		"| `build` | 1 | content | passed | 0 |\n",
		"Not verified: no `gogol verify`",
		"## Operator decisions\n\nNone recorded.\n",
		"No agent task: nothing was spent on agents.\n",
		"chain verified when this report was made",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	if regexp.MustCompile(`\d\d:\d\d:\d\d(?: UTC)?`).FindAllString(rep, -1) == nil || strings.Contains(rep, dir) {
		t.Errorf("times not in UTC or an absolute path shown:\n%s", rep)
	}
	m := reportHead.FindStringSubmatch(rep)
	if m == nil || !strings.Contains(rep, "gogol journal "+id+" --expect-head "+m[1]+"\n") {
		t.Fatalf("no head or journal command:\n%s", rep)
	}
	if out, errOut, code := gogol(t, dir, "journal", id, "--expect-head", m[1], "--state-dir", state); code != 0 {
		t.Errorf("journal with the report's head: %d %s %s", code, out, errOut)
	}
	if again, _, _ := gogol(t, dir, "report", id, "--state-dir", state); again != rep {
		t.Errorf("second report differs:\n%s\n---\n%s", rep, again)
	}

	if out, errOut, code := gogol(t, dir, "verify", id, "--workflow", wf, "--state-dir", state, "--no-sandbox"); code != 0 {
		t.Fatalf("verify: %d\n%s\n%s", code, out, errOut)
	}
	rep, _, _ = gogol(t, dir, "report", id, "--state-dir", state)
	if !strings.Contains(rep, "Latest verification: **verified** at `"+tip+"` (branch tip): ") || strings.Contains(rep, "Not verified") {
		t.Errorf("verification not shown:\n%s", rep)
	}
}

// A landing with --accept-changes is an operator decision; its reason is
// shown on one line with its Markdown escaped, and the landing is shown.
func TestReportLandingDecision(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, false)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	os.WriteFile(filepath.Join(worktreeOf(state, id), "notes.txt"), []byte("edited by hand\n"), 0o644)
	reason := "fixed a *typo* | see @someone\n<img src=x> [link](http://example.com)"
	if out, errOut, code := gogol(t, dir, "land", id, "--accept-changes", "--reason", reason, "--state-dir", state); code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	tip := git(t, dir, "rev-parse", "main")
	run := git(t, dir, "rev-parse", "gogol/"+id+"~1")
	rep, _, code := gogol(t, dir, "report", id, "--state-dir", state)
	if code != 0 {
		t.Fatalf("report: %d\n%s", code, rep)
	}
	for _, want := range []string{
		"- **Landed:** into main at `" + tip + "` (fast-forward, land commit `" + tip + "`), ",
		"(task `notes`, attempt 1); last run commit `" + run + "` (task `build`, attempt 1)\n",
		"| — | landed with --accept-changes | fixed a \\*typo\\* \\| see \\@someone \\<img src\\=x\\> \\[link\\]\\(http\\:\\/\\/example\\.com\\) |\n",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
}

// An approval with a reason, the verdict it overrode and the agent's cost
// are shown; the agent's verdict reason is not.
func TestReportAgentApprovalAndCost(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: ap
tasks:
  - {id: a, executor: agent, runner: fake, prompt: prompts/do.md}
  - {id: b, executor: shell, depends_on: [a], command: "true"}
`)
	setenv(t, "FAKE_REPLY", `AGENT-REPLY\n{\"verdict\":\"human\",\"reason\":\"AGENT-WROTE-THIS\"}`)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if out, errOut, code := gogol(t, dir, "resume", id, "--approve", "a", "--reason", "looks fine", "--state-dir", state); code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	rep, _, code := gogol(t, dir, "report", id, "--state-dir", state)
	if code != 0 {
		t.Fatalf("report: %d\n%s", code, rep)
	}
	for _, want := range []string{
		"- **Base commit:** none (the run did not use a worktree)\n",
		"| `a` | agent | succeeded | 1/1 | attempt 1 | — | human | — | $0.50 |\n",
		"| `b` | shell | succeeded | 1/1 | attempt 1 | — | — | — | — |\n",
		" | `a` | approved over verdict human | looks fine |\n",
		"- **Total:** $0.50\n",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	if strings.Contains(rep, "AGENT-WROTE-THIS") || strings.Contains(rep, "AGENT-REPLY") {
		t.Errorf("agent text in the report:\n%s", rep)
	}
}

// A broken journal is said first, no head is given, and the exit code is 1.
func TestReportBrokenJournal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: f\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	db := stateDB(t, state)
	exec1(t, db, `UPDATE execution_events SET payload = '{"forged":true}' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, id)
	rep, errOut, code := gogol(t, dir, "report", id, "--state-dir", state)
	if code != 1 || !strings.Contains(errOut, "journal of run "+id+" is broken") {
		t.Fatalf("report: %d %s\n%s", code, errOut, rep)
	}
	if !strings.HasPrefix(rep, "# gogol run `"+id+"`\n\n> **Warning:** the journal of this run is broken at ") ||
		!strings.Contains(rep, "**Broken** at ") || strings.Contains(rep, "--expect-head") || reportHead.MatchString(rep) {
		t.Errorf("broken journal:\n%s", rep)
	}
}

func TestReportUsage(t *testing.T) {
	if out, _, _ := inproc(t, "--help"); !strings.Contains(out, "gogol report <run-id>") || !strings.Contains(out, "For report: 0 printed") {
		t.Errorf("--help lacks report:\n%s", out)
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: f\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	for _, c := range []struct {
		args []string
		msg  string
	}{
		{[]string{"report", "--state-dir", state}, "usage: gogol report"},
		{[]string{"report", id, "--format", "json", "--state-dir", state}, `unknown format "json"`},
		{[]string{"report", "20990101-000000-aaaaaa", "--state-dir", state}, "is not recorded"},
		{[]string{"report", id, "--state-dir", filepath.Join(dir, "none")}, "no gogol runs recorded"},
	} {
		out, errOut, code := gogol(t, dir, c.args...)
		if code != 2 || out != "" || !strings.Contains(errOut, c.msg) {
			t.Errorf("%v: %d %q %q", c.args, code, out, errOut)
		}
	}
	if out, _, code := gogol(t, dir, "report", id, "--format", "markdown", "--state-dir", state); code != 0 || !strings.HasPrefix(out, "# gogol run") {
		t.Errorf("--format markdown: %d %s", code, out)
	}
}

// The status is the stored one, not what a lock says about a live
// orchestrator, and attempts an operator's --retry granted beyond
// max_attempts are shown as such, as status shows them.
func TestReportStoredStatusAndRetryLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: f\ntasks:\n  - {id: a, executor: shell, command: \"false\", max_attempts: 1}\n")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	gogol(t, dir, "resume", id, "--retry", "a", "--state-dir", state)
	rep, _, code := gogol(t, dir, "report", id, "--state-dir", state)
	if code != 0 || !strings.Contains(rep, "| `a` | shell | failed | 2 (max 1) | attempt 2 | — |") {
		t.Errorf("attempts after --retry: %d\n%s", code, rep)
	}
	if !strings.Contains(rep, "| `a` | retried (one more attempt) | — |") {
		t.Errorf("retry decision:\n%s", rep)
	}
	exec1(t, stateDB(t, state), `UPDATE workflow_runs SET status = 'running' WHERE id = ?`, id)
	rep, _, _ = gogol(t, dir, "report", id, "--state-dir", state)
	if !strings.Contains(rep, "- **Status:** running\n") {
		t.Errorf("stored status not shown as stored:\n%s", rep)
	}
}
