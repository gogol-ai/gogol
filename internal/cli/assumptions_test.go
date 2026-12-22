//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Assumption approval from the command line.

// assumedReply is a reply body for the fake agent: a pass that reports the
// given decisions (JSON string bodies).
func assumedReply(decisions ...string) string {
	var list []string
	for _, d := range decisions {
		list = append(list, `{\"decision\":\"`+d+`\",\"reason\":\"the spec is silent\",\"impact\":\"API\"}`)
	}
	return `done\n{\"verdict\":\"pass\",\"assumptions\":[` + strings.Join(list, ",") + `]}`
}

const assumedWF = `
version: v1
name: assumed
execution: {assumption_approval: task}
tasks:
  - id: api
    executor: agent
    runner: fake
    prompt: prompts/do.md
  - id: judge
    executor: agent
    runner: fake
    prompt: prompts/do.md
    review:
      runner: rev
      prompt: prompts/review.md
      model: m2
      permission_mode: look
`

// assumedProject is anchorProject with a workflow under assumption
// approval: api reports two assumptions, judge's review asks for a person.
func assumedProject(t *testing.T, wfText string) (dir, wf, state string) {
	t.Helper()
	dir, _, state = anchorProject(t)
	wf = writeWF(t, dir, wfText)
	setenv(t, "REVIEW_REPLY", `{\"verdict\":\"human\",\"reason\":\"unsure\",\"assumptions\":[]}`)
	setReply(t, dir, "api", assumedReply("Store timestamps in UTC", `Use \\u001b[31mred\\nfor errors`))
	setReply(t, dir, "judge", assumedReply())
	return dir, wf, state
}

func setReply(t *testing.T, dir, task, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "reply."+task), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func decisionsFile(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name) // outside the tree
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAssumptionDecisionsEndToEnd(t *testing.T) {
	t.Parallel()
	dir, wf, state := assumedProject(t, assumedWF)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	for _, want := range []string{
		"  api: waits for a decision on 2 assumptions\n    a1.1 worker: Store timestamps in UTC\n    a1.2 worker: Use \\x1b[31mred\\nfor errors\n",
		"  judge: review: unsure\n",
		"gogol resume " + id + " --assumption-decisions FILE        # accept or reject each assumption (api); the file is described in docs/recovery.md\n",
		"gogol resume " + id + " --reject <task> [--reason TEXT]",
		"gogol resume " + id + " --retry <task> [--reason TEXT]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("closing message lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "--approve") || strings.Contains(out, "\x1b") {
		t.Errorf("closing message offers an approval or prints a control character:\n%q", out)
	}
	status, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(status, "--assumption-decisions FILE") || strings.Contains(status, "--approve") {
		t.Errorf("status:\n%s", status)
	}

	good := decisionsFile(t, dir, "api.yaml", `task: api
attempt: 1
decisions:
  - id: a1.1
    decision: accept
  - id: a1.2
    decision: reject
    answer: Use the theme's error colour
`)
	refused := func(want string, args ...string) {
		t.Helper()
		before, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
		out, errOut, code := gogol(t, dir, append([]string{"resume", id, "--state-dir", state}, args...)...)
		if code != 2 || !strings.Contains(errOut, want) {
			t.Errorf("resume %v: exit %d, want 2 with %q\n%s\n%s", args, code, want, out, errOut)
		}
		if after, _, _ := gogol(t, dir, "status", id, "--state-dir", state); after != before {
			t.Errorf("resume %v changed the run:\n%s\n---\n%s", args, before, after)
		}
	}
	refused("--approve api: the task is under assumption approval and cannot be approved", "--approve", "api")
	refused("--approve judge: the task is under assumption approval and cannot be approved", "--approve", "judge")
	missing := filepath.Join(t.TempDir(), "nosuch.yaml")
	refused("--assumption-decisions: open "+missing, "--assumption-decisions", missing)
	refused("task api given more than one decision (--retry and --assumption-decisions "+good+")", "--assumption-decisions", good, "--retry", "api")
	refused("task api given to --assumption-decisions twice (one file per task)", "--assumption-decisions", good, "--assumption-decisions", good)
	refused("field reason not found", "--assumption-decisions",
		decisionsFile(t, dir, "bad.yaml", "task: api\nattempt: 1\nreason: x\ndecisions:\n  - {id: a1.1, decision: accept}\n"))
	refused("a1.2", "--assumption-decisions",
		decisionsFile(t, dir, "part.yaml", "task: api\nattempt: 1\ndecisions:\n  - {id: a1.1, decision: accept}\n"))

	// The run keeps the setting it started with: an edited file changes
	// nothing.
	writeWF(t, dir, strings.Replace(assumedWF, "assumption_approval: task", "assumption_approval: off", 1))
	refused("cannot be approved", "--approve", "api")

	// A tree that changed since the evidence was given refuses the
	// decisions with both hashes and at most 10 paths.
	for i := 0; i < 12; i++ {
		os.WriteFile(filepath.Join(dir, "src", "new"+string(rune('a'+i))+".go"), []byte("package src\n"), 0o644)
	}
	refused("refused: the tree changed since its evidence was given", "--assumption-decisions", good)
	_, errOut, _ = gogol(t, dir, "resume", id, "--state-dir", state, "--assumption-decisions", good)
	for _, want := range []string{"anchor: tree ", "now:    tree ", "changed paths (12): ", "src/newa.go", "src/newj.go", "and 2 more", "--retry api"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("refusal lacks %q:\n%s", want, errOut)
		}
	}
	if strings.Contains(errOut, "src/newk.go") {
		t.Errorf("refusal lists more than 10 paths:\n%s", errOut)
	}
	for i := 0; i < 12; i++ {
		os.Remove(filepath.Join(dir, "src", "new"+string(rune('a'+i))+".go"))
	}

	// One rejection grants one attempt, which is told the decisions; the
	// rejection of judge given with the file is applied too.
	setReply(t, dir, "api", assumedReply())
	out, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state, "--assumption-decisions", good, "--reject", "judge", "--reason", "not now")
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if line := statusLine(t, dir, state, id, "api"); !strings.Contains(line, "succeeded") || !strings.Contains(line, "assumptions: 1 accepted, 1 rejected") ||
		strings.Contains(line, "approved by operator") {
		t.Errorf("status of api: %s", line)
	}
	if line := statusLine(t, dir, state, id, "judge"); !strings.Contains(line, "failed") {
		t.Errorf("status of judge: %s", line)
	}
	sent, _ := os.ReadFile(filepath.Join(dir, "received.2"))
	block := "--- gogol: operator decisions for this task ---\nThe operator of this run decided the assumptions earlier attempts of this task reported.\n" +
		"accepted a1.1: Store timestamps in UTC\nrejected a1.2: Use \x1b[31mred for errors\n  answer: Use the theme's error colour\n--- end of operator decisions ---\n"
	if !strings.Contains(string(sent), "\n\n"+block+"\n\n--- gogol: earlier attempts of this task ---\n") {
		t.Errorf("attempt 2 was sent:\n%q", sent)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "api", "--attempt", "1", "--state-dir", state)
	for _, want := range []string{
		"# assumption a1.1 (worker, accepted): Store timestamps in UTC\n#   reason: the spec is silent\n#   impact: API\n",
		"# assumption a1.2 (worker, rejected): Use \\x1b[31mred\\nfor errors\n#   reason: the spec is silent\n#   impact: API\n#   answer: Use the theme's error colour\n",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
	logs, _, _ = gogol(t, dir, "logs", id, "api", "--state-dir", state)
	if !strings.Contains(logs, "==> operator decisions (as sent in the prompt) <==\n--- gogol: operator decisions for this task ---\n") ||
		strings.Contains(logs, "\x1b") {
		t.Errorf("logs of attempt 2:\n%q", logs)
	}
}

// A task that succeeded by accepted assumptions reads as a pass.
func TestAssumptionsAcceptedStatus(t *testing.T) {
	t.Parallel()
	dir, wf, state := assumedProject(t, strings.Split(assumedWF, "  - id: judge")[0])
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if logs, _, _ := gogol(t, dir, "logs", id, "api", "--state-dir", state); !strings.Contains(logs, "attempt 1: waits for a decision on its assumptions; the program succeeded") ||
		!strings.Contains(logs, "# assumption a1.1 (worker, waits for a decision): Store timestamps in UTC\n") {
		t.Errorf("logs:\n%s", logs)
	}
	f := decisionsFile(t, dir, "api.yaml", "task: api\nattempt: 1\ndecisions:\n  - {id: a1.1, decision: accept}\n  - {id: a1.2, decision: accept}\n")
	out, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state, "--assumption-decisions", f, "--reason", "as intended")
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	line := statusLine(t, dir, state, id, "api")
	if !strings.Contains(line, "verdict pass, 2 assumptions accepted") || strings.Contains(line, "approved by operator") || strings.Contains(line, "assumptions:") {
		t.Errorf("status: %s", line)
	}
	if logs, _, _ := gogol(t, dir, "logs", id, "api", "--state-dir", state); !strings.Contains(logs, "attempt 1: succeeded") {
		t.Errorf("logs:\n%s", logs)
	}
	if _, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state, "--assumption-decisions", f); code == 0 {
		t.Errorf("decided twice:\n%s", errOut)
	}
}

// Assumption approval needs a git work tree, at run and at resume; a
// workflow without the setting runs anywhere.
func TestAssumptionApprovalNeedsGit(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	one := strings.Split(assumedWF, "  - id: judge")[0]
	wf := writeWF(t, dir, one)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, `task "api" is under assumption approval, which needs the working directory to be a git work tree`) {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if list, _, _ := gogol(t, dir, "list", "--state-dir", state); strings.Contains(list, "assumed") {
		t.Errorf("a run was created:\n%s", list)
	}
	wf = writeWF(t, dir, strings.Replace(one, "assumption_approval: task", "assumption_approval: off", 1))
	if out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state); code != 0 {
		t.Fatalf("without the setting: %d\n%s\n%s", code, out, errOut)
	}

	// A run that started in a work tree is not resumed outside one.
	dir, wf, state = assumedProject(t, one)
	out, _, _ = gogol(t, dir, "run", wf, "--state-dir", state)
	id := runID(t, out)
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	out, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state, "--retry", "api")
	if code != 2 || !strings.Contains(errOut, "is under assumption approval, which needs the working directory to be a git work tree") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if line := statusLine(t, dir, state, id, "api"); !strings.Contains(line, "needs_human") {
		t.Errorf("status: %s", line)
	}
}
