package workflowfile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
)

const outputsWorkflow = `
version: v1
name: chain
tasks:
  - id: design
    executor: shell
    command: echo
    outputs:
      files:
        plan: docs/plan.md
        notes: docs/notes.md
      result:
        schema: schemas/design.json
  - id: build
    executor: shell
    command: echo
    depends_on: [design]
    inputs:
      plan: design.files.plan
      verdict: design.result
  - id: ship
    executor: shell
    command: echo
    depends_on: [build]
    inputs:
      plan: design.files.plan
`

func TestParseOutputsAndInputs(t *testing.T) {
	w, err := Parse(strings.NewReader(outputsWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	d, _ := w.Task("design")
	if d.OutputFiles["plan"] != "docs/plan.md" || len(d.OutputFiles) != 2 || d.ResultSchemaFile != "schemas/design.json" || !d.HasResult() || !d.HasOutputs() {
		t.Fatalf("design: %+v", d)
	}
	b, _ := w.Task("build")
	if b.Inputs["plan"] != "design.files.plan" || b.HasOutputs() {
		t.Fatalf("build: %+v", b)
	}
	refs, err := w.ParseInputs(b)
	want := []workflow.InputRef{{Name: "plan", Task: "design", FileName: "plan"}, {Name: "verdict", Task: "design", Result: true}}
	if err != nil || !reflect.DeepEqual(refs, want) {
		t.Fatalf("refs = %+v, %v", refs, err)
	}
	// Transitive: ship depends on build only.
	s, _ := w.Task("ship")
	if _, err := w.ParseInputs(s); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRoundTripKeepsOutputs(t *testing.T) {
	w, err := Parse(strings.NewReader(outputsWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	w.Tasks[0].ResultSchema = `{"type":"object"}`
	data, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(w.Tasks, back.Tasks) {
		t.Fatalf("round trip changed tasks:\n%+v\n%+v", w.Tasks, back.Tasks)
	}
	if problems := workflow.Validate(&back); len(problems) > 0 {
		t.Fatalf("snapshot no longer valid: %v", problems)
	}
}

func TestOldSnapshotDecodesWithoutOutputs(t *testing.T) {
	old := `{"version":"v1","name":"x","max_parallel":1,"tasks":[{"id":"a","executor":"shell","depends_on":[],"config":{"command":"x"},"timeout":1000000000,"max_attempts":1,"retry_delay":0,"retry_safe":false,"kill_grace":0,"env":null}]}`
	var w workflow.Workflow
	if err := json.Unmarshal([]byte(old), &w); err != nil {
		t.Fatal(err)
	}
	if w.Tasks[0].HasOutputs() || len(w.Tasks[0].Inputs) != 0 || len(workflow.Validate(&w)) != 0 {
		t.Fatalf("%+v %v", w.Tasks[0], workflow.Validate(&w))
	}
	// Without outputs the snapshot is unchanged byte for byte.
	w2, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x}\n"))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(w2)
	for _, k := range []string{"output_files", "result_schema", "inputs"} {
		if strings.Contains(string(data), k) {
			t.Errorf("snapshot of a workflow without outputs mentions %q: %s", k, data)
		}
	}
}

func TestOutputsAndInputsProblems(t *testing.T) {
	prod := func(extra string) string {
		return "version: v1\nname: x\ntasks:\n  - {id: p, executor: shell, command: x" + extra + "}\n  - {id: c, executor: shell, command: x, depends_on: [p], inputs: {a: p.files.out}}\n"
	}
	cons := func(inputs, deps string) string {
		return "version: v1\nname: x\ntasks:\n  - {id: p, executor: shell, command: x, outputs: {files: {out: o.txt}, result: {schema: s.json}}}\n" +
			"  - {id: m, executor: shell, command: x, depends_on: [p]}\n  - {id: z, executor: shell, command: x}\n" +
			"  - {id: c, executor: shell, command: x, depends_on: [" + deps + "], inputs: {" + inputs + "}}\n"
	}
	tests := []struct{ name, yaml, want string }{
		{"path outside", prod(", outputs: {files: {out: ../plan.md}}"), `output "out": path "../plan.md"`},
		{"absolute path", prod(", outputs: {files: {out: /etc/passwd}}"), `must be relative`},
		{"glob path", prod(", outputs: {files: {out: 'docs/*.md'}}"), `without glob characters`},
		{"dir trailing slash", prod(", outputs: {files: {out: docs/}}"), `empty path element`},
		{"outside writes", prod(", writes: ['src/**'], outputs: {files: {out: docs/plan.md}}"), `does not match the task's writes`},
		{"inside writes", "version: v1\nname: x\ntasks:\n  - {id: p, executor: shell, command: x, writes: ['docs/**'], outputs: {files: {out: docs/plan.md}}}\n", ""},
		{"bad output name", prod(", outputs: {files: {Out: a.md, out: b.md}}"), `invalid output name "Out"`},
		{"digit-first name", prod(", outputs: {files: {1a: a.md, out: b.md}}"), `invalid output name "1a"`},
		{"empty outputs", prod(", outputs: {}"), `outputs declares nothing`},
		{"empty files", prod(", outputs: {files: {}}"), `outputs.files must list at least one file`},
		{"result needs schema", prod(", outputs: {files: {out: a}, result: {schema: ''}}"), `needs a schema file`},
		{"unknown outputs field", prod(", outputs: {file: {}}"), `unknown field "file" in outputs`},
		{"empty inputs", "version: v1\nname: x\ntasks:\n  - {id: c, executor: shell, command: x, inputs: {}}\n", `inputs must list at least one`},
		{"not a dependency", cons("a: p.files.out", "z"), `"p.files.out", which is not among its dependencies`},
		{"transitive ok", "version: v1\nname: x\ntasks:\n  - {id: p, executor: shell, command: x, outputs: {files: {out: o}}}\n  - {id: m, executor: shell, command: x, depends_on: [p]}\n  - {id: c, executor: shell, command: x, depends_on: [m], inputs: {a: p.files.out}}\n", ""},
		{"undeclared result", "version: v1\nname: x\ntasks:\n  - {id: p, executor: shell, command: x}\n  - {id: c, executor: shell, command: x, depends_on: [p], inputs: {a: p.result}}\n", `task "p" declares no result`},
		{"undeclared file", cons("a: p.files.nope", "p"), `declares no output file "nope"`},
		{"unknown task", cons("a: zz.files.out", "p"), `unknown task "zz"`},
		{"bad shape", cons("a: p.out", "p"), `must be <task>.files.<name> or <task>.result`},
		{"bad input name", cons("A: p.files.out", "p"), `invalid input name "A"`},
		{"self", "version: v1\nname: x\ntasks:\n  - {id: p, executor: shell, command: x, outputs: {files: {o: f}}, inputs: {a: p.files.o}}\n", `refers to the task itself`},
		{"agent result needs verdict", "version: v1\nname: x\ntasks:\n  - {id: p, executor: agent, runner: r, prompt: p.md, verdict: none, outputs: {result: {schema: s.json}}}\n", `needs verdict: required`},
		{"agent result default verdict", "version: v1\nname: x\ntasks:\n  - {id: p, executor: agent, runner: r, prompt: p.md, outputs: {result: {schema: s.json}}}\n", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tc.yaml))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestInputReferenceWithDottedTaskIDs(t *testing.T) {
	y := "version: v1\nname: x\ntasks:\n" +
		"  - {id: a, executor: shell, command: x, outputs: {files: {result: f}}}\n" +
		"  - {id: a.files, executor: shell, command: x, outputs: {result: {schema: s.json}}}\n" +
		"  - {id: v1.2, executor: shell, command: x, outputs: {files: {out: f}}}\n" +
		"  - {id: c, executor: shell, command: x, depends_on: [a, v1.2], inputs: {x: v1.2.files.out}}\n" +
		"  - {id: d, executor: shell, command: x, depends_on: [a, a.files], inputs: {x: a.files.result}}\n"
	_, err := Parse(strings.NewReader(y))
	if err == nil || !strings.Contains(err.Error(), "ambiguous") || strings.Contains(err.Error(), `task "c"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadSchemas(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "schemas"), 0o755)
	good := `{"type":"object","required":["approved"],"properties":{"approved":{"type":"boolean"}}}`
	os.WriteFile(filepath.Join(dir, "schemas", "ok.json"), []byte(good), 0o644)
	os.WriteFile(filepath.Join(dir, "schemas", "pattern.json"), []byte(`{"pattern":"x"}`), 0o644)
	os.WriteFile(filepath.Join(dir, "schemas", "big.json"), []byte(`{"description":"`+strings.Repeat("x", workflow.MaxSchemaBytes)+`"}`), 0o644)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "s.json"), []byte(`{}`), 0o644)
	os.Symlink(filepath.Join(outside, "s.json"), filepath.Join(dir, "schemas", "link.json"))

	load := func(schema string) (*workflow.Workflow, []string) {
		w, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x, outputs: {result: {schema: " + schema + "}}}\n"))
		if err != nil {
			t.Fatal(err)
		}
		return w, LoadSchemas(w, dir)
	}
	w, problems := load("schemas/ok.json")
	if len(problems) != 0 || w.Tasks[0].ResultSchema != good {
		t.Fatalf("%v %q", problems, w.Tasks[0].ResultSchema)
	}
	for schema, want := range map[string]string{
		"schemas/pattern.json": `unsupported keyword "pattern"`,
		"schemas/big.json":     "larger than",
		"schemas/missing.json": "no such file",
		"schemas/link.json":    "inside the workflow file's directory",
		"/etc/hosts":           "relative",
	} {
		_, problems := load(schema)
		if len(problems) != 1 || !strings.Contains(problems[0], want) || !strings.Contains(problems[0], `task "a"`) {
			t.Errorf("%s: %v, want %q", schema, problems, want)
		}
	}
	// A task without a result is left alone.
	w2, _ := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x}\n"))
	if p := LoadSchemas(w2, dir); len(p) != 0 || w2.Tasks[0].ResultSchema != "" {
		t.Fatal(p)
	}
}

func TestValidateRecompilesFrozenSchema(t *testing.T) {
	w, _ := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x, outputs: {result: {schema: s.json}}}\n"))
	w.Tasks[0].ResultSchema = `{"pattern":"x"}`
	if p := workflow.Validate(w); len(p) != 1 || !strings.Contains(p[0], "unsupported keyword") {
		t.Fatalf("%v", p)
	}
}

func TestOutputCountLimit(t *testing.T) {
	var files, inputs []string
	for i := 0; i <= workflow.MaxOutputsPerTask; i++ {
		files = append(files, "f"+strings.Repeat("a", i)+": x"+strings.Repeat("b", i))
		inputs = append(inputs, "i"+strings.Repeat("a", i)+": p.files.fa")
	}
	y := "version: v1\nname: x\ntasks:\n  - {id: p, executor: shell, command: x, outputs: {files: {" + strings.Join(files, ", ") + "}}}\n" +
		"  - {id: c, executor: shell, command: x, depends_on: [p], inputs: {" + strings.Join(inputs, ", ") + "}}\n"
	_, err := Parse(strings.NewReader(y))
	if err == nil || !strings.Contains(err.Error(), "output files declared, at most 32") || !strings.Contains(err.Error(), "inputs declared, at most 32") {
		t.Fatalf("%v", err)
	}
}
