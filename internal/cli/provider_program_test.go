//go:build unix

package cli_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gogol-ai/gogol/internal/cli"
)

// A provider program that reads OpenSpec changes and shares no
// code with gogol: internal/plan/testdata/openspec-program, built once.
var (
	openspecProgramOnce sync.Once
	openspecProgram     string
	openspecProgramErr  error
)

func buildOpenSpecProgram(t *testing.T) string {
	t.Helper()
	openspecProgramOnce.Do(func() {
		dir, err := os.MkdirTemp("", "gogol-openspec-program")
		if err != nil {
			openspecProgramErr = err
			return
		}
		openspecProgram = filepath.Join(dir, "openspec-program")
		if out, err := exec.Command("go", "build", "-o", openspecProgram, "../plan/testdata/openspec-program").CombinedOutput(); err != nil {
			openspecProgramErr = err
			openspecProgram = string(out)
		}
	})
	if openspecProgramErr != nil {
		t.Fatalf("build the provider program: %v\n%s", openspecProgramErr, openspecProgram)
	}
	return openspecProgram
}

// programProvider is a v3 provider file naming command.
func programProvider(name, command string) string {
	return "version: v3\nname: " + name + "\nprogram:\n  command: [" + command + "]\n  protocol: 1\n"
}

// withOpenSpecProgram puts the provider program into dir's project
// providers under the name openspec, shadowing the built-in.
func withOpenSpecProgram(t *testing.T, dir string) {
	t.Helper()
	prog := buildOpenSpecProgram(t)
	data, err := os.ReadFile(prog)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".gogol", "providers", "tools", "openspec-program"), string(data), 0o755)
	writeFile(t, filepath.Join(dir, ".gogol", "providers", "openspec.yaml"), programProvider("openspec", "tools/openspec-program"), 0o644)
}

// markerProgram is a provider program that leaves the file ran in the
// directory it runs in, then fails.
const markerProgram = "#!/bin/sh\ntouch ran\necho 'cannot read it' >&2\nexit 1\n"

func TestPlanProgramNeedsTheFlag(t *testing.T) {
	t.Parallel()
	dir := planDir(t)
	writeFile(t, filepath.Join(dir, ".gogol", "providers", "tools", "x"), markerProgram, 0o755)
	writeFile(t, filepath.Join(dir, ".gogol", "providers", "openspec.yaml"), programProvider("openspec", "tools/x, --strict"), 0o644)
	out, errOut, code := gogol(t, dir, "plan", "openspec", "c", "--out", "plans/c", "--profile", "p.yaml")
	if code != 2 {
		t.Fatalf("plan: %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{"nothing was written", filepath.Join(".gogol", "providers", "openspec.yaml"), "(project level)", "shadows builtin:openspec", "tools/x --strict", "--allow-provider-exec"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("message lacks %q:\n%s", want, errOut)
		}
	}
	if exists(filepath.Join(dir, "ran")) || exists(filepath.Join(dir, "plans")) {
		t.Error("the program ran or something was written")
	}

	// With the flag it runs; it fails here, and nothing is written.
	out, errOut, code = gogol(t, dir, "plan", "openspec", "c", "--out", "plans/c", "--profile", "p.yaml", "--allow-provider-exec")
	if code != 2 || !exists(filepath.Join(dir, "ran")) || exists(filepath.Join(dir, "plans")) {
		t.Fatalf("plan: %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{filepath.Join(".gogol", "providers", "openspec.yaml"), "program tools/x --strict exited with status 1", "cannot read it"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("message lacks %q:\n%s", want, errOut)
		}
	}
}

func TestPlanUserLevelProgramNeedsTheFlag(t *testing.T) {
	t.Parallel()
	dir := planDir(t)
	users := filepath.Join(getenv(t, "XDG_CONFIG_HOME"), "gogol", "providers")
	writeFile(t, filepath.Join(users, "x"), markerProgram, 0o755)
	writeFile(t, filepath.Join(users, "backlog.yaml"), programProvider("backlog", "./x"), 0o644)
	out, errOut, code := gogol(t, dir, "plan", "backlog", "c", "--out", "plans/c", "--profile", "p.yaml")
	if code != 2 || !strings.Contains(errOut, "(user level)") || !strings.Contains(errOut, "--allow-provider-exec") {
		t.Fatalf("plan: %d\n%s\n%s", code, out, errOut)
	}
	if exists(filepath.Join(dir, "ran")) {
		t.Error("the program ran")
	}
	// Found beside its provider file, wherever plan runs.
	_, errOut, code = gogol(t, dir, "plan", "backlog", "c", "--out", "plans/c", "--profile", "p.yaml", "--allow-provider-exec")
	if code != 2 || !exists(filepath.Join(dir, "ran")) || !strings.Contains(errOut, "cannot read it") {
		t.Fatalf("plan: %d\n%s", code, errOut)
	}
}

func TestPlanFlagWithABuiltin(t *testing.T) {
	t.Parallel()
	a, b := planDir(t), planDir(t)
	_, errOut, code := gogol(t, a, "plan", "openspec", "c", "--out", "plans/c", "--profile", "p.yaml")
	if code != 0 {
		t.Fatal(errOut)
	}
	out, errOut, code := gogol(t, b, "plan", "openspec", "c", "--out", "plans/c", "--profile", "p.yaml", "--allow-provider-exec")
	if code != 0 || strings.Contains(out, "ran ") {
		t.Fatalf("plan: %d\n%s\n%s", code, out, errOut)
	}
	ta, tb := tree(t, filepath.Join(a, "plans")), tree(t, filepath.Join(b, "plans"))
	if len(ta) == 0 || len(ta) != len(tb) {
		t.Fatalf("plans differ: %d and %d files", len(ta), len(tb))
	}
	for name, data := range ta {
		if tb[name] != data {
			t.Errorf("%s differs", name)
		}
	}
}

func TestPlanProgramFailureLeavesTheEarlierPlan(t *testing.T) {
	t.Parallel()
	dir := planDir(t)
	withOpenSpecProgram(t, dir)
	_, errOut, code := gogol(t, dir, "plan", "openspec", "c", "--out", "plans/c", "--profile", "p.yaml", "--allow-provider-exec")
	if code != 0 {
		t.Fatal(errOut)
	}
	before := tree(t, filepath.Join(dir, "plans"))
	// The program now writes into the output directory and fails: gogol
	// leaves what it wrote alone, and changes nothing of its own there.
	writeFile(t, filepath.Join(dir, ".gogol", "providers", "tools", "openspec-program"),
		"#!/bin/sh\necho mine > plans/c/by-the-program\necho broken >&2\nexit 1\n", 0o755)
	_, errOut, code = gogol(t, dir, "plan", "openspec", "c", "--out", "plans/c", "--profile", "p.yaml", "--allow-provider-exec", "--force")
	if code != 2 || !strings.Contains(errOut, "broken") {
		t.Fatalf("plan: %d\n%s", code, errOut)
	}
	after := tree(t, filepath.Join(dir, "plans"))
	if after["c/by-the-program"] != "mine\n" {
		t.Error("the program's own file is not there")
	}
	delete(after, "c/by-the-program")
	if len(after) != len(before) {
		t.Fatalf("files: %d before, %d after", len(before), len(after))
	}
	for name, data := range before {
		if after[name] != data {
			t.Errorf("%s changed", name)
		}
	}
}

func TestProvidersListsAProgramWithoutRunningIt(t *testing.T) {
	t.Parallel()
	dir := planDir(t)
	writeFile(t, filepath.Join(dir, ".gogol", "providers", "tools", "x"), markerProgram, 0o755)
	writeFile(t, filepath.Join(dir, ".gogol", "providers", "backlog.yaml"), programProvider("backlog", "tools/x"), 0o644)
	out, errOut, code := gogol(t, dir, "providers")
	if code != 0 {
		t.Fatalf("providers: %d\n%s\n%s", code, out, errOut)
	}
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "backlog ") {
			line = l
		}
	}
	for _, want := range []string{"project", "program: tools/x", "protocol 1", "--allow-provider-exec", filepath.Join(".gogol", "providers", "backlog.yaml")} {
		if !strings.Contains(line, want) {
			t.Errorf("listing lacks %q:\n%s", want, out)
		}
	}
	if exists(filepath.Join(dir, "ran")) {
		t.Error("the program ran")
	}
}

// The built-in OpenSpec provider rewritten as a program gives the same
// plans as the built-in over the OpenSpec inputs of the golden plans, apart
// from the line of workflow.yaml with the hashes.
func TestPlanOpenSpecAsAProgram(t *testing.T) {
	t.Parallel()
	golden, err := filepath.Abs(filepath.Join("testdata", "plangolden", "in"))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"add-greeting", "add-report", "bare"} {
		t.Run(change, func(t *testing.T) {
			setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
			plan := func(program bool) map[string]string {
				dir := t.TempDir()
				if err := os.CopyFS(dir, os.DirFS(golden)); err != nil {
					t.Fatal(err)
				}
				args := []string{"plan", "openspec", "openspec/changes/" + change, "--out", "plan", "--profile", "profile.yaml"}
				if program {
					withOpenSpecProgram(t, dir)
					args = append(args, "--allow-provider-exec")
				}
				out, errOut, code := gogol(t, dir, args...)
				if code != 0 {
					t.Fatalf("plan: %d\n%s\n%s", code, out, errOut)
				}
				if program && (!strings.Contains(out, "ran tools/openspec-program") || !strings.Contains(out, "shadows builtin:openspec")) {
					t.Errorf("output does not name the program:\n%s", out)
				}
				return tree(t, filepath.Join(dir, "plan"))
			}
			builtin, program := plan(false), plan(true)
			if len(builtin) == 0 || len(builtin) != len(program) {
				t.Fatalf("%d files with the built-in, %d with the program", len(builtin), len(program))
			}
			for name, want := range builtin {
				got := program[name]
				if name == "workflow.yaml" {
					w, g := strings.SplitN(want, "\n", 3), strings.SplitN(got, "\n", 3)
					if len(w) < 3 || len(g) < 3 || w[0] != g[0] || w[2] != g[2] {
						t.Errorf("workflow.yaml differs below its hashes:\n%s", got)
					}
					if !strings.Contains(g[1], ", provider sha256 ") || !strings.Contains(g[1], ", reply sha256 ") {
						t.Errorf("hashes: %s", g[1])
					}
					continue
				}
				if got != want {
					t.Errorf("%s differs:\n%s", name, got)
				}
			}
		})
	}
}

// Replies the program is made to get wrong are refused.
func TestPlanOpenSpecProgramWrongReplies(t *testing.T) {
	t.Parallel()
	golden, err := filepath.Abs(filepath.Join("testdata", "plangolden", "in"))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"missing-heading":   `has no heading line "## 99. Nowhere"`,
		"one-heading-twice": "which is unit 1's already",
		"two-levels":        "is of level 3",
		"out-of-order":      "above the heading of the unit listed before it",
		"drop-unit":         "a checkbox outside a group",
	}
	for mode, want := range cases {
		t.Run(mode, func(t *testing.T) {
			setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS(golden)); err != nil {
				t.Fatal(err)
			}
			withOpenSpecProgram(t, dir)
			if mode == "two-levels" {
				// A heading of level 3 for the program to name.
				writeFile(t, filepath.Join(dir, "openspec/changes/add-report/tasks.md"),
					readText(t, filepath.Join(dir, "openspec/changes/add-report/tasks.md"))+"\n### Notes\n", 0o644)
			}
			setenv(t, "OPENSPEC_PROGRAM_BREAK", mode)
			out, errOut, code := gogol(t, dir, "plan", "openspec", "openspec/changes/add-report", "--out", "plan", "--profile", "profile.yaml", "--allow-provider-exec")
			if code != 2 || !strings.Contains(errOut, want) || exists(filepath.Join(dir, "plan")) {
				t.Errorf("plan: %d\n%s\n%s\nwant %q", code, out, errOut, want)
			}
		})
	}
}

// A command element with a terminal escape sequence is shown quoted, both
// in the listing and in the refusal before the program may run.
func TestProgramCommandIsShownWithoutControlCharacters(t *testing.T) {
	t.Parallel()
	dir := planDir(t)
	writeFile(t, filepath.Join(dir, ".gogol", "providers", "openspec.yaml"),
		"version: v3\nname: openspec\nprogram:\n  command: [tools/x, \"\\e]0;pwned\\a\\e[2J\"]\n  protocol: 1\n", 0o644)
	out, errOut, code := gogol(t, dir, "providers")
	if code != 0 || strings.ContainsAny(out+errOut, "\x1b\x07") || !strings.Contains(out, `"\x1b]0;pwned\a\x1b[2J"`) {
		t.Errorf("providers: %d %q %q", code, out, errOut)
	}
	out, errOut, code = gogol(t, dir, "plan", "openspec", "c", "--out", "plans/c", "--profile", "p.yaml")
	if code != 2 || strings.ContainsAny(out+errOut, "\x1b\x07") || !strings.Contains(errOut, `"\x1b]0;pwned\a\x1b[2J"`) {
		t.Errorf("plan: %d %q %q", code, out, errOut)
	}
}

// An interrupt that comes after the provider has answered still writes
// nothing: the plan is checked for it just before it is written.
func TestPlanInterruptedBeforeWritingWritesNothing(t *testing.T) {
	dir := planDir(t)
	t.Chdir(dir)
	ownEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errb bytes.Buffer
	code := cli.Run(ctx, []string{"plan", "openspec", "c", "--out", "plans/c", "--profile", "p.yaml"}, &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "gogol plan was interrupted; plans/c is as it was") {
		t.Fatalf("plan: %d\n%s%s", code, out.String(), errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "plans")); !os.IsNotExist(err) {
		t.Errorf("plans: %v", err)
	}
}
