//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// reviewer is a shell producer, an agent reviewer with an inline result
// schema that loops on its result alone, and a shell consumer of it.
const reviewer = `
version: v1
name: reviewer
tasks:
  - id: design
    executor: shell
    command: |
      echo '{"result":{"risk":"low"}}'
    outputs:
      result: {schema: schemas/design.json}
  - id: review
    executor: agent
    runner: fake
    prompt: prompts/do.md
    followup_prompt: prompts/fix.md
    max_iterations: ITER
    depends_on: [design]
    inputs: {design: design.result}
    outputs:
      result:
        schema:
          type: object
          required: [approved, issues]
          properties:
            approved: {type: boolean}
            issues:
              type: array
              items: {type: object, required: [file]}
  - id: use
    executor: shell
    depends_on: [review]
    inputs: {review: review.result}
    command: 'cat "$GOGOL_INPUT_REVIEW" > got.json'
`

const badReview = `{"verdict":"pass","result":{"approved":"yes","issues":[{"line":3}]}}`

// End to end: iteration 1 fails with schema_unmet, iteration 2 continues
// its session with the violations, succeeds, and the consumer gets the
// result; status and logs show what happened.
func TestReviewerLoopsOnResult(t *testing.T) {
	t.Parallel()
	dir, state := outputsProject(t, true)
	wf := writeWF(t, dir, strings.Replace(reviewer, "ITER", "3", 1))
	reply(t, dir, "reply.review.1", badReview)
	reply(t, dir, "reply.review.2", `{"verdict":"pass","result":{"approved":true,"issues":[{"file":"a.go"}]}}`)
	if out, errOut, code := gogol(t, dir, "validate", wf); code != 0 || strings.Contains(out+errOut, "protected_files") {
		t.Fatalf("validate: %d\n%s%s", code, out, errOut)
	}
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if got := strings.TrimSpace(readFile(t, dir, "got.json")); got != `{"approved":true,"issues":[{"file":"a.go"}]}` {
		t.Errorf("consumer received %q", got)
	}
	if args := readFile(t, dir, "args.2"); !strings.Contains(args, "--resume sess-1") {
		t.Errorf("iteration 2 did not continue the session: %q", args)
	}
	prompt, err := os.ReadFile(filepath.Join(state, "runs", id, "artifacts", "review", "2", "prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"The result was not accepted; fix it.", "result: mismatch: the result does not match its schema (2 violations)\n",
		"  $.approved: expected boolean, got string\n", "  $.issues[0].file: required property is missing\n", "checks: not run (the result check failed)\n"} {
		if !strings.Contains(string(prompt), want) {
			t.Errorf("prompt.md of iteration 2 lacks %q:\n%s", want, prompt)
		}
	}
	if l := statusLine(t, dir, state, id, "review"); !strings.Contains(l, "succeeded") || !strings.Contains(l, "iteration 2/3") {
		t.Errorf("status: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "review", "--attempt", "1", "--state-dir", state)
	for _, want := range []string{"failed: schema_unmet: ", "# result check: mismatch: the result does not match its schema (2 violations)\n",
		"# result violation: $.approved: expected boolean, got string\n", "# result violation: $.issues[0].file: required property is missing\n"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
}

// A loop whose result never matches fails, and status says why.
func TestReviewerLoopExhaustedOnResult(t *testing.T) {
	t.Parallel()
	dir, state := outputsProject(t, true)
	wf := writeWF(t, dir, strings.Replace(reviewer, "ITER", "2", 1))
	reply(t, dir, "reply.review.1", badReview)
	reply(t, dir, "reply.review.2", badReview)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code == 0 {
		t.Fatalf("run succeeded:\n%s", out)
	}
	id := runID(t, out)
	l := statusLine(t, dir, state, id, "review")
	for _, want := range []string{"failed", "failed after 2 of 2 iterations, continued, result did not match its schema", "schema_unmet: result: does not match its schema"} {
		if !strings.Contains(l, want) {
			t.Errorf("status lacks %q: %s", want, l)
		}
	}
	if l := statusLine(t, dir, state, id, "use"); !strings.Contains(l, "blocked") {
		t.Errorf("consumer: %s", l)
	}
}

// A runner's class table may not name a class gogol sets itself.
func TestRunnerCannotNameSchemaUnmet(t *testing.T) {
	t.Parallel()
	dir, _ := outputsProject(t, false)
	agent := filepath.Join(dir, "fake-agent")
	os.WriteFile(filepath.Join(dir, "runners", "fake.yaml"), []byte(`name: fake
prompt_via: stdin
custom_program: true
command: [`+agent+`]
output:
  format: json
  text: result
  classes: [{path: subtype, equals: bad_schema, class: schema_unmet}]
`), 0o644)
	wf := writeWF(t, dir, strings.Replace(reviewer, "ITER", "3", 1))
	out, errOut, code := gogol(t, dir, "validate", wf)
	if code == 0 || !strings.Contains(out+errOut, `class "schema_unmet" is set only by gogol`) {
		t.Fatalf("validate: %d\n%s%s", code, out, errOut)
	}
}
