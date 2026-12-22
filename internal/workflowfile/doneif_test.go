package workflowfile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

func TestDoneIfParsed(t *testing.T) {
	w, err := parseTasks(t, "  - id: publish\n    executor: shell\n    command: ./publish.sh\n    done_if:\n      command: test -f \"$GOGOL_ARTIFACT_DIR/published\"\n")
	if err != nil {
		t.Fatal(err)
	}
	d := w.Tasks[0].DoneIf
	if d == nil || d.Name != "" || d.Command != `test -f "$GOGOL_ARTIFACT_DIR/published"` || d.Timeout != workflow.DefaultCheckTimeout {
		t.Fatalf("done_if: %+v", d)
	}
	w, err = parseTasks(t, "  - {id: publish, executor: shell, command: ls, done_if: {command: 'test -f out', timeout: 30s}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if d := w.Tasks[0].DoneIf; d == nil || d.Timeout != 30*time.Second {
		t.Fatalf("timeout not kept: %+v", d)
	}
	w, err = parseTasks(t, "  - {id: a, executor: shell, command: ls}\n")
	if err != nil || w.Tasks[0].DoneIf != nil {
		t.Fatalf("task without done_if: %+v, %v", w.Tasks[0].DoneIf, err)
	}
}

func TestDoneIfMalformed(t *testing.T) {
	for name, c := range map[string]struct{ doneIf, want string }{
		"plain string":         {`"test -f out"`, "done_if is a mapping with command"},
		"list":                 {`[a, b]`, "done_if is a mapping with command"},
		"unknown key":          {`{command: ls, name: x}`, `done_if: unknown key "name"`},
		"empty command":        {`{command: ""}`, "done_if requires a non-empty command"},
		"blank command":        {`{command: "  "}`, "done_if requires a non-empty command"},
		"no command":           {`{timeout: 5s}`, "done_if requires a non-empty command"},
		"zero timeout":         {`{command: ls, timeout: 0s}`, "done_if: timeout must be positive"},
		"negative timeout":     {`{command: ls, timeout: -1s}`, "done_if: timeout must be positive"},
		"unparsable timeout":   {`{command: ls, timeout: soon}`, `done_if: invalid timeout "soon"`},
		"command not a string": {`{command: [ls]}`, "done_if: command must be a string"},
		"command twice":        {`{command: "test -f out", command: "true"}`, `done_if: key "command" is given more than once`},
		"timeout twice":        {`{command: ls, timeout: 30s, timeout: 5m}`, `done_if: key "timeout" is given more than once`},
	} {
		_, err := parseTasks(t, "  - {id: publish, executor: shell, command: ls, done_if: "+c.doneIf+"}\n")
		got := problemsOf(err)
		if !strings.Contains(got, c.want) || !strings.Contains(got, "publish") {
			t.Errorf("%s: problems %q, want the task and %q", name, got, c.want)
		}
	}
}

func TestDoneIfExcludes(t *testing.T) {
	const probe = "    done_if: {command: 'test -f out'}\n"
	shell := "  - id: publish\n    executor: shell\n    command: ls\n" + probe
	for field, c := range map[string]struct{ task, want string }{
		"checks":          {shell + "    checks: [{name: c, command: ls}]\n", "done_if and checks exclude each other"},
		"outputs":         {shell + "    outputs: {files: {f: out.txt}}\n", "done_if and outputs exclude each other"},
		"protected_files": {shell + "    protected_files: ['a/**']\n", "done_if and protected_files exclude each other"},
		"writes":          {shell + "    writes: ['a/**']\n", "done_if and writes exclude each other"},
		"rollback": {shell + "    rollback: task_start\n    max_iterations: 2\n    checks: [{name: c, command: ls}]\n",
			"done_if and rollback exclude each other"},
		"agent": {"  - id: publish\n    executor: agent\n    runner: claude\n    prompt: p.md\n" + probe, "done_if is for shell tasks"},
	} {
		_, err := parseTasks(t, c.task)
		got := problemsOf(err)
		if !strings.Contains(got, c.want) || !strings.Contains(got, "publish") {
			t.Errorf("%s: problems %q, want the task and %q", field, got, c.want)
		}
	}
	// What a probe goes with.
	w, err := parseTasks(t, "  - {id: build, executor: shell, command: ls, outputs: {files: {f: out.txt}}}\n"+
		"  - id: publish\n    executor: shell\n    command: ls\n"+probe+
		"    retry_safe: true\n    max_attempts: 3\n    env: [PATH, HOME]\n"+
		"    depends_on: [build]\n    inputs: {f: build.files.f}\n"+
		"  - {id: notify, executor: shell, command: ls, done_if: {command: ls}, retry_safe: true, always_run: true, trigger_rule: all_done, depends_on: [publish]}\n")
	if err != nil {
		t.Fatalf("valid combination refused: %v", err)
	}
	// The same problems for a snapshot decoded from JSON, as a resume
	// validates it.
	w.Tasks[1].Checks = []workflow.Check{{Name: "c", Command: "ls", Timeout: time.Minute}}
	w.Tasks[1].Writes = []string{"a/**"}
	w.Tasks[2].Executor, w.Tasks[2].Config = workflow.ExecutorAgent, map[string]string{workflow.ConfigRunner: "claude", workflow.ConfigPromptFile: "p.md"}
	w.Tasks[2].Verdict = workflow.VerdictRequired
	w.Tasks[2].DoneIf = &workflow.Check{Command: " ", Timeout: 0}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(workflow.Validate(&back), "\n")
	for _, want := range []string{
		`task "publish": done_if and checks exclude each other`,
		`task "publish": done_if and writes exclude each other`,
		`task "notify": done_if is for shell tasks`,
		`task "notify": done_if requires a non-empty command`,
		`task "notify": done_if: timeout must be positive`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("snapshot problems lack %q:\n%s", want, got)
		}
	}
}

// The field is omitted from the snapshot when unset, so the snapshot of a
// workflow without it, and its SHA-256, are what they were before
// the field existed.
func TestSnapshotWithoutDoneIfUnchanged(t *testing.T) {
	w, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	// Computed with the build before done_if was added.
	const before = "7f69ddadd4271f02956e2d6cf633a4817d9fa26a0fb37c97ceb52d813d619c80"
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != before {
		t.Errorf("snapshot changed:\n%s", b)
	}
	if strings.Contains(string(b), "done_if") {
		t.Errorf("snapshot carries the unset field: %s", b)
	}
}

func TestSnapshotDoneIfRoundTrip(t *testing.T) {
	w, err := parseTasks(t, "  - {id: publish, executor: shell, command: ls, retry_safe: true, done_if: {command: 'test -f out', timeout: 30s}}\n")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"done_if":{"name":"","command":"test -f out","timeout":30000000000}`) {
		t.Errorf("snapshot: %s", b)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if problems := workflow.Validate(&back); len(problems) > 0 {
		t.Errorf("decoded snapshot is not valid: %v", problems)
	}
	if b2, _ := json.Marshal(&back); string(b2) != string(b) {
		t.Errorf("round trip changed the snapshot:\n%s\n%s", b, b2)
	}
}
