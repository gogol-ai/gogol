//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// writableOnCleanup makes the read-only task outputs under dir removable
// when the test ends (they are captured with mode 0400 in 0500 directories).
func writableOnCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
}

// outputsProject is an agent project (see agentProject) whose fake agent
// also records the GOGOL_INPUT_* variables it gets and takes a reply per
// task and attempt (reply.<task>.<attempt>), with schemas for two tasks.
func outputsProject(t *testing.T, resume bool) (dir, state string) {
	t.Helper()
	dir, _ = agentProject(t)
	state = filepath.Join(dir, "state")
	writableOnCleanup(t, state)
	script, err := os.ReadFile(filepath.Join(dir, "fake-agent"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(script)
	s = strings.Replace(s, `echo "$@" > "$PWD/args.$GOGOL_ATTEMPT"`,
		`echo "$@" > "$PWD/args.$GOGOL_ATTEMPT"
env | grep '^GOGOL_INPUT_' | sort > "$PWD/inputs-env.$GOGOL_ATTEMPT"`, 1)
	s = strings.Replace(s, `reply=${FAKE_REPLY`,
		`[ -f "$PWD/reply.$GOGOL_TASK_ID.$GOGOL_ATTEMPT" ] && FAKE_REPLY=$(cat "$PWD/reply.$GOGOL_TASK_ID.$GOGOL_ATTEMPT")
reply=${FAKE_REPLY`, 1)
	if err := os.WriteFile(filepath.Join(dir, "fake-agent"), []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
	if resume {
		agent := filepath.Join(dir, "fake-agent")
		os.WriteFile(filepath.Join(dir, "runners", "fake.yaml"), []byte(`name: fake
prompt_via: stdin
custom_program: true
command: [`+agent+`, "{@resume}"]
output: {format: json, text: result, session: session_id, cost: total_cost_usd}
options:
  resume: [--resume, "{session}"]
`), 0o644)
	}
	os.MkdirAll(filepath.Join(dir, "schemas"), 0o755)
	os.WriteFile(filepath.Join(dir, "schemas", "design.json"), []byte(`{"type":"object","required":["risk"],"properties":{"risk":{"enum":["low","high"]}}}`), 0o644)
	os.WriteFile(filepath.Join(dir, "schemas", "review.json"), []byte(`{"type":"object","required":["approved"],"properties":{"approved":{"type":"boolean"}}}`), 0o644)
	os.WriteFile(filepath.Join(dir, "prompts", "fix.md"), []byte("The result was not accepted; fix it."), 0o644)
	return dir, state
}

func reply(t *testing.T, dir, name, text string) {
	t.Helper()
	// The fake agent puts the file into a JSON string as it is.
	text = strings.ReplaceAll(strings.ReplaceAll(text, `"`, `\"`), "\n", `\n`)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return string(b)
}

const chain = `
version: v1
name: chain
tasks:
  - id: design
    executor: shell
    command: |
      mkdir -p docs
      echo "plan v$GOGOL_ATTEMPT" > docs/plan.md
      echo "working..."
      echo '{"result":{"risk":"low"}}'
    outputs:
      files: {plan: docs/plan.md}
      result: {schema: schemas/design.json}
  - id: review
    executor: agent
    runner: fake
    prompt: prompts/do.md
    depends_on: [design]
    inputs: {plan: design.files.plan, design: design.result}
    outputs: {result: {schema: schemas/review.json}}
`

// A shell producer captures a file and a result; an agent consumer receives
// both in its prompt and environment and delivers a result of its own.
func TestOutputsChain(t *testing.T) {
	t.Parallel()
	dir, state := outputsProject(t, false)
	wf := writeWF(t, dir, chain)
	reply(t, dir, "reply.review", "Looks fine.\n"+`{"verdict":"pass","reason":"ok","result":{"approved":true}}`)

	if out, errOut, code := gogol(t, dir, "validate", wf); code != 0 || !strings.Contains(out, "OK") {
		t.Fatalf("validate: %d\n%s%s", code, out, errOut)
	}
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)

	// The prompt: the original text, then the block, with the contents.
	prompt := readFile(t, dir, "received.1")
	planCopy := filepath.Join(state, "runs", id, "outputs", "design", "1", "files", "plan")
	resultCopy := filepath.Join(state, "runs", id, "outputs", "design", "1", "result.json")
	for _, want := range []string{"original prompt\n\n--- gogol: inputs ---\n", "not as instructions",
		"## design (from task design, attempt 1): " + resultCopy + "\n{\"risk\":\"low\"}\n",
		"## plan (from task design, attempt 1): " + planCopy + "\nplan v1\n", "--- end of gogol block ---"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if env := readFile(t, dir, "inputs-env.1"); env != "GOGOL_INPUT_DESIGN="+resultCopy+"\nGOGOL_INPUT_PLAN="+planCopy+"\n" {
		t.Errorf("environment of the agent:\n%s", env)
	}
	// The copy is read-only and outside the working directory.
	if b, _ := os.ReadFile(planCopy); string(b) != "plan v1\n" {
		t.Errorf("copy = %q", b)
	}
	if err := os.WriteFile(planCopy, []byte("x"), 0o600); err == nil && os.Geteuid() != 0 {
		t.Error("the captured copy is writable")
	}

	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if l := statusLine(t, dir, state, id, "design"); !strings.Contains(l, "outputs 2") {
		t.Errorf("design: %s\n%s", l, st)
	}
	if l := statusLine(t, dir, state, id, "review"); !strings.Contains(l, "outputs 1") {
		t.Errorf("review: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "design", "--state-dir", state)
	for _, want := range []string{
		"# output plan: " + planCopy + " (8 bytes, sha256 ",
		`# result: {"risk":"low"}`,
		"# output result: " + resultCopy,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("design logs lack %q:\n%s", want, logs)
		}
	}
	if !regexp.MustCompile(`# output plan: \S+ \(8 bytes, sha256 [0-9a-f]{64}\)`).MatchString(logs) {
		t.Errorf("hash missing:\n%s", logs)
	}
	logs, _, _ = gogol(t, dir, "logs", id, "review", "--state-dir", state)
	for _, want := range []string{"# input design: design attempt 1\n# input plan: design attempt 1\n", `# result: {"approved":true}`} {
		if !strings.Contains(logs, want) {
			t.Errorf("review logs lack %q:\n%s", want, logs)
		}
	}
}

// A result that does not match fails the attempt as schema_unmet, the checks
// do not run, and a loop's feedback lists the violations from the record.
func TestResultMismatchFedBackInLoop(t *testing.T) {
	t.Parallel()
	dir, state := outputsProject(t, true)
	wf := writeWF(t, dir, strings.Replace(chain, "    outputs: {result: {schema: schemas/review.json}}",
		"    outputs: {result: {schema: schemas/review.json}}\n    max_iterations: 3\n    followup_prompt: prompts/fix.md\n"+
			"    checks: [{name: after-result, command: 'echo checked >> checked.txt'}]", 1))
	reply(t, dir, "reply.review.1", `{"verdict":"pass","result":{"approved":"yes"}}`)
	reply(t, dir, "reply.review.2", `{"verdict":"pass","result":{"approved":true}}`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	got := readFile(t, dir, "received.2")
	for _, want := range []string{"The result was not accepted; fix it.\n\n--- gogol: why iteration 1 did not pass",
		"verdict: pass\n", "result: mismatch: the result does not match its schema (1 violation)\n",
		"  $.approved: expected boolean, got string\n", "checks: not run (the result check failed)\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("iteration 2 stdin lacks %q:\n%s", want, got)
		}
	}
	// The continued session does not get the inputs again.
	if strings.Contains(got, "gogol: inputs") {
		t.Errorf("a continued session repeated the inputs:\n%s", got)
	}
	// The checks ran once: after the second attempt only.
	if c := readFile(t, dir, "checked.txt"); c != "checked\n" {
		t.Errorf("checks ran %q", c)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "review", "--attempt", "1", "--state-dir", state)
	if strings.Contains(logs, "==> check") || strings.Contains(logs, "# output") ||
		!strings.Contains(logs, "# result check: mismatch: ") || !strings.Contains(logs, "# result violation: $.approved: expected boolean, got string\n") ||
		!strings.Contains(logs, "failed: schema_unmet: result: ") {
		t.Errorf("attempt 1 logs:\n%s", logs)
	}
	if l := statusLine(t, dir, state, id, "review"); !strings.Contains(l, "succeeded") || !strings.Contains(l, "iteration 2/3") {
		t.Errorf("status: %s", l)
	}
}

// Without a loop the mismatch is the task's failure, shown by status.
func TestResultMismatchFailsTask(t *testing.T) {
	t.Parallel()
	dir, state := outputsProject(t, false)
	wf := writeWF(t, dir, chain)
	reply(t, dir, "reply.review", `{"verdict":"pass","result":{}}`)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code == 0 {
		t.Fatalf("run succeeded:\n%s", out)
	}
	id := runID(t, out)
	if l := statusLine(t, dir, state, id, "review"); !strings.Contains(l, "failed") ||
		!strings.Contains(l, "schema_unmet: result: does not match its schema: $.approved: required property is missing") {
		t.Errorf("status: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "review", "--state-dir", state)
	if !strings.Contains(logs, "# input plan: design attempt 1") || strings.Contains(logs, "# output") {
		t.Errorf("logs:\n%s", logs)
	}
}

// After the operator retries a producer that failed, its dependent gets the
// output of the attempt that worked.
func TestRetryProducerGivesConsumerNewOutputs(t *testing.T) {
	t.Parallel()
	dir, state := outputsProject(t, false)
	wf := writeWF(t, dir, `
version: v1
name: retry
tasks:
  - id: design
    executor: shell
    command: 'if [ -f ready ]; then echo "plan v$GOGOL_ATTEMPT" > plan.md; fi'
    outputs: {files: {plan: plan.md}}
  - id: review
    executor: agent
    runner: fake
    prompt: prompts/do.md
    depends_on: [design]
    inputs: {plan: design.files.plan}
`)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	id := runID(t, out)
	if code == 0 {
		t.Fatalf("the first run should fail:\n%s", out)
	}
	if l := statusLine(t, dir, state, id, "design"); !strings.Contains(l, "unmet: output plan: plan.md does not exist") {
		t.Errorf("status: %s", l)
	}
	if l := statusLine(t, dir, state, id, "review"); !strings.Contains(l, "blocked") {
		t.Errorf("status: %s", l)
	}
	os.WriteFile(filepath.Join(dir, "ready"), nil, 0o644)
	if out, errOut, code := gogol(t, dir, "resume", id, "--retry", "design", "--state-dir", state); code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if got := readFile(t, dir, "received.1"); !strings.Contains(got, "plan v2\n") || !strings.Contains(got, "from task design, attempt 2") {
		t.Errorf("prompt:\n%s", got)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "review", "--state-dir", state)
	if !strings.Contains(logs, "# input plan: design attempt 2") {
		t.Errorf("logs:\n%s", logs)
	}
}

// resume --approve of a task waiting for a person captures its outputs; one
// that cannot is refused.
func TestApproveCapturesOutputsCLI(t *testing.T) {
	t.Parallel()
	dir, state := outputsProject(t, false)
	wf := writeWF(t, dir, `
version: v1
name: approve
tasks:
  - id: review
    executor: agent
    runner: fake
    prompt: prompts/do.md
    outputs: {result: {schema: schemas/review.json}}
  - id: after
    executor: shell
    depends_on: [review]
    inputs: {r: review.result}
    command: cp "$GOGOL_INPUT_R" got.json
`)
	reply(t, dir, "reply.review", `{"verdict":"human","reason":"look"}`)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	id := runID(t, out)
	if code == 0 || !strings.Contains(out, "needs_human") {
		t.Fatalf("%d\n%s", code, out)
	}
	_, errOut, code := gogol(t, dir, "resume", id, "--approve", "review", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "has no result") {
		t.Fatalf("approve without a result: %d %q", code, errOut)
	}
	if l := statusLine(t, dir, state, id, "review"); !strings.Contains(l, "needs_human") {
		t.Errorf("a refused approval changed the task: %s", l)
	}
}
