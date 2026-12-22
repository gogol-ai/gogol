//go:build unix

package cli_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/cli"
)

// A preparation, two independent groups and a final check that joins them,
// written out of order: graph prints each task after its dependencies, both
// branches, and both dependencies of the final check. Nothing runs.
func TestGraphFanOutFanIn(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	wf := writeWF(t, dir, `
version: v1
name: plan
execution:
  max_parallel: 2
tasks:
  - {id: final-check, executor: shell, command: "touch `+marker+`", depends_on: [group-a, group-b]}
  - {id: group-b, executor: shell, command: "touch `+marker+`", depends_on: [prepare]}
  - {id: prepare, executor: shell, command: "touch `+marker+`"}
  - {id: group-a, executor: shell, command: "touch `+marker+`", depends_on: [prepare]}
`)
	out, errOut, code := inproc(t, "graph", wf)
	if code != 0 || errOut != "" {
		t.Fatalf("graph: %d\n%s%s", code, out, errOut)
	}
	want := `Workflow "plan": 4 tasks, max_parallel 2

TASK         DEPENDS ON        TRIGGER
prepare      -                 all_success
group-b      prepare           all_success
group-a      prepare           all_success
final-check  group-a, group-b  all_success
`
	if out != want {
		t.Errorf("graph output:\n%s\nwant:\n%s", out, want)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("graph ran a task")
	}
}

func TestGraphTriggerRules(t *testing.T) {
	dir := t.TempDir()
	wf := writeWF(t, dir, `
version: v1
name: g
tasks:
  - {id: implement, executor: shell, command: "true"}
  - {id: cleanup, executor: shell, command: "true", depends_on: [implement], trigger_rule: all_done}
  - {id: teardown, executor: shell, command: "true", depends_on: [implement], always_run: true}
  - {id: report, executor: shell, command: "true", depends_on: [implement], trigger_rule: all_success}
`)
	out, _, code := inproc(t, "graph", wf)
	if code != 0 {
		t.Fatalf("graph: %d\n%s", code, out)
	}
	for _, line := range []string{
		"implement  -           all_success\n",
		"cleanup    implement   all_done\n",
		"teardown   implement   all_done (always_run)\n",
		"report     implement   all_success\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("missing %q in:\n%s", line, out)
		}
	}
}

// graph refuses what validate refuses, with validate's messages and exit code 2.
func TestGraphInvalid(t *testing.T) {
	dir := t.TempDir()
	for body, want := range map[string]string{
		"  - {id: a, executor: shell, command: ls, depends_on: [zz]}\n":                                                            `depends on unknown task "zz"`,
		"  - {id: a, executor: shell, command: ls, depends_on: [b]}\n  - {id: b, executor: shell, command: ls, depends_on: [a]}\n": "dependency cycle",
	} {
		wf := writeWF(t, dir, "version: v1\nname: g\ntasks:\n"+body)
		out, errOut, code := inproc(t, "graph", wf)
		if code != 2 || out != "" || !strings.Contains(errOut, want) {
			t.Errorf("%s: %d %q %q", body, code, out, errOut)
		}
	}
	if _, _, code := inproc(t, "graph", filepath.Join(dir, "missing.yaml")); code != 2 {
		t.Errorf("missing file: %d", code)
	}
	if _, _, code := inproc(t, "graph"); code != 2 {
		t.Errorf("no file: %d", code)
	}
}

// A workflow written by gogol plan, whose groups 1 and 2 do not wait for
// each other and both precede group 3.
func TestGraphPlannedWorkflow(t *testing.T) {
	out, errOut, code := inproc(t, "graph", filepath.Join("testdata", "plangolden", "want", "add-report", "workflow.yaml"))
	if code != 0 {
		t.Fatalf("graph: %d\n%s%s", code, out, errOut)
	}
	for _, line := range []string{
		"group-1  -                 all_success\n",
		"group-2  -                 all_success\n",
		"group-3  group-1, group-2  all_success\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("missing %q in:\n%s", line, out)
		}
	}
}

// Scenario "Graph in the usage text".
func TestGraphInUsage(t *testing.T) {
	out, _, _ := inproc(t, "--help")
	if !strings.Contains(out, "gogol graph <workflow.yaml>") || !strings.Contains(out, `"gogol graph" checks a workflow as validate does`) ||
		!strings.Contains(out, "it starts nothing") {
		t.Errorf("usage:\n%s", out)
	}
}

// Scenario "A workflow run would refuse to start here": graph makes none of
// run's start checks, so a rollback task without a worktree is graphed with
// validate's warning, while run refuses it.
func TestGraphRollbackWithoutWorktree(t *testing.T) {
	dir := t.TempDir()
	wf := writeWF(t, dir, `
version: v1
name: rollback-example
tasks:
  - id: fix
    executor: shell
    command: "true"
    max_iterations: 3
    rollback: task_start
    checks:
      - {name: tests, command: "true"}
`)
	const warning = `warning: task "fix": rollback: task_start rewrites the working tree`
	vout, verr, vcode := inproc(t, "validate", wf)
	out, errOut, code := inproc(t, "graph", wf)
	if code != vcode || code != 0 || !strings.Contains(out, "fix   -           all_success\n") {
		t.Fatalf("graph: %d (validate %d)\n%s%s%s", code, vcode, vout, out, errOut)
	}
	if errOut != verr || !strings.Contains(errOut, warning) {
		t.Errorf("graph stderr %q, validate stderr %q", errOut, verr)
	}
	if _, runErr, runCode := gogol(t, dir, "run", wf, "--state-dir", filepath.Join(dir, "state")); runCode != 2 {
		t.Errorf("run: %d %q (want the refusal graph does not make)", runCode, runErr)
	}
}

// limitWriter accepts limit bytes, then fails; short makes the write that
// crosses the limit a short write without an error.
type limitWriter struct {
	limit int
	short bool
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if w.limit >= len(p) {
		w.limit -= len(p)
		return len(p), nil
	}
	n := w.limit
	w.limit = 0
	if w.short {
		return n, nil
	}
	return n, errors.New("disk full")
}

// Scenario "Output cannot be written": at the first write, after the header,
// in the table, and as a short write without an error.
func TestGraphWriteError(t *testing.T) {
	wf := writeWF(t, t.TempDir(), "version: v1\nname: g\ntasks:\n  - {id: a, executor: shell, command: ls}\n")
	full, _, code := inproc(t, "graph", wf)
	if code != 0 {
		t.Fatalf("graph: %d", code)
	}
	header := strings.Index(full, "TASK")
	for name, c := range map[string]struct {
		w    *limitWriter
		want string
	}{
		"first write":  {&limitWriter{limit: 0}, "disk full"},
		"after header": {&limitWriter{limit: header}, "disk full"},
		"in the table": {&limitWriter{limit: len(full) - 3}, "disk full"},
		"short write":  {&limitWriter{limit: header + 2, short: true}, "short write"},
	} {
		var errb strings.Builder
		if code := cli.Run(context.Background(), []string{"graph", wf}, c.w, &errb); code != cli.ExitFailure ||
			!strings.Contains(errb.String(), c.want) {
			t.Errorf("%s: %d %q", name, code, errb.String())
		}
	}
}
