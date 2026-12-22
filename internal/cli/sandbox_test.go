//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/sandbox"
)

// nonScratchDir makes a directory the sandbox treats as outside the
// working directory and outside scratch space (/tmp, /var/tmp, the user's
// temporary directory). The package directory is used, which is not
// scratch in a normal checkout; when the checkout itself sits in scratch
// (a clone under /tmp) the home directory is used instead. It is removed
// when the test ends.
func nonScratchDir(t *testing.T) string {
	t.Helper()
	base, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	scratch := []string{os.TempDir(), "/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp"}
	for _, s := range scratch {
		if r, err := filepath.EvalSymlinks(s); err == nil {
			scratch = append(scratch, r)
		}
	}
	if real, err := filepath.EvalSymlinks(base); err == nil {
		base = real
	}
	for _, s := range scratch {
		if base == s || strings.HasPrefix(base, strings.TrimSuffix(s, "/")+"/") {
			home, err := os.UserHomeDir()
			if err != nil {
				t.Skipf("no directory outside scratch space: %v", err)
			}
			base = home
			break
		}
	}
	dir, err := os.MkdirTemp(base, "gogol-outside-")
	if err != nil {
		t.Skipf("cannot make a directory outside scratch space: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	abs, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func requireSandbox(t *testing.T) {
	t.Helper()
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
}

func TestSandboxFlagsExcludeEachOther(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	_, errOut, code := gogol(t, dir, "run", wf, "--sandbox", "--no-sandbox", "--state-dir", filepath.Join(dir, "st"))
	if code != 2 || !strings.Contains(errOut, "--sandbox and --no-sandbox exclude each other") {
		t.Fatalf("%d %q", code, errOut)
	}
}

// With --sandbox an agent cannot write the state directory, and the run says
// so; the same workflow without it can.
func TestSandboxStopsAgentWritingState(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	dir, wf := agentProject(t)
	state := t.TempDir()
	victim := filepath.Join(state, "evil")
	setenv(t, "FAKE_WRITE", victim)

	out, errOut, code := gogol(t, dir, "run", wf, "--sandbox", "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if !exists(filepath.Join(dir, "write.denied")) || exists(filepath.Join(dir, "write.ok")) || exists(victim) {
		t.Fatalf("the agent wrote the state directory (denied=%v ok=%v victim=%v)",
			exists(filepath.Join(dir, "write.denied")), exists(filepath.Join(dir, "write.ok")), exists(victim))
	}
	if strings.Count(out, "Sandbox:  ") != 2 || !strings.Contains(out, "confines implement") {
		t.Errorf("run and status should show the sandbox:\n%s", out)
	}

	os.Remove(filepath.Join(dir, "write.denied"))
	_, errOut, code = gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 || !exists(filepath.Join(dir, "write.ok")) || !exists(victim) {
		t.Fatalf("without the sandbox the write should succeed: %d %q", code, errOut)
	}
}

// The workflow's own setting applies, and --no-sandbox overrides it.
func TestSandboxWorkflowSettingAndOverride(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	dir, _ := agentProject(t)
	wf := writeWF(t, dir, `
version: v1
name: agents
execution:
  sandbox: true
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
`)
	state := t.TempDir()
	victim := filepath.Join(state, "evil")
	setenv(t, "FAKE_WRITE", victim)
	if _, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state); code != 0 || exists(victim) {
		t.Fatalf("workflow setting not applied: %d %q", code, errOut)
	}
	out, errOut, code := gogol(t, dir, "run", wf, "--no-sandbox", "--state-dir", state)
	if code != 0 || !exists(victim) || strings.Contains(out, "Sandbox:") {
		t.Fatalf("--no-sandbox did not override: %d %q %q", code, out, errOut)
	}
}

// sandbox_write opens a path outside the working directory.
func TestSandboxWritePath(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	dir, _ := agentProject(t)
	// Not scratch space, which is writable anyway.
	outside := nonScratchDir(t)
	body := `
version: v1
name: agents
execution:
  sandbox: true
  sandbox_write: [` + outside + `]
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
`
	wf := writeWF(t, dir, body)
	setenv(t, "FAKE_WRITE", filepath.Join(outside, "f"))
	if _, errOut, code := gogol(t, dir, "run", wf, "--state-dir", t.TempDir()); code != 0 || !exists(filepath.Join(outside, "f")) {
		t.Fatalf("%d %q", code, errOut)
	}
	// Without it the same write is refused.
	os.Remove(filepath.Join(outside, "f"))
	wf = writeWF(t, dir, strings.Replace(body, "sandbox_write: ["+outside+"]", "", 1))
	if _, errOut, code := gogol(t, dir, "run", wf, "--state-dir", t.TempDir()); code != 0 || exists(filepath.Join(outside, "f")) {
		t.Fatalf("%d %q", code, errOut)
	}
}

func TestSandboxWriteInsideStateIsRefused(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	dir, _ := agentProject(t)
	state := t.TempDir()
	wf := writeWF(t, dir, `
version: v1
name: agents
execution:
  sandbox: true
  sandbox_write: [`+filepath.Join(state, "runs")+`]
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
`)
	_, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "inside the state directory") {
		t.Fatalf("%d %q", code, errOut)
	}
	if exists(filepath.Join(state, "state.db")) && len(listRuns(t, dir, state)) > 0 {
		t.Error("a run was created")
	}
}

func listRuns(t *testing.T, dir, state string) []string {
	t.Helper()
	out, _, _ := gogol(t, dir, "list", "--state-dir", state)
	var runs []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "agents") {
			runs = append(runs, l)
		}
	}
	return runs
}

func TestSandboxWithoutAgentTasksWarns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: sh\ntasks:\n  - id: a\n    executor: shell\n    command: \"true\"\n")
	_, errOut, code := gogol(t, dir, "run", wf, "--sandbox", "--state-dir", t.TempDir())
	if code != 0 || !strings.Contains(errOut, "the sandbox has no effect") {
		t.Fatalf("%d %q", code, errOut)
	}
}

// A resume follows the effective setting stored with the run, also one that a
// flag turned on.
func TestSandboxFlagIsStoredWithTheRun(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	dir, wf := agentProject(t)
	state := t.TempDir()
	out, _, code := gogol(t, dir, "run", wf, "--sandbox", "--state-dir", state)
	if code != 0 {
		t.Fatal(out)
	}
	id := strings.Fields(strings.Split(out, "\n")[0])[1]
	status, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(status, "Sandbox:  ") {
		t.Errorf("status does not show the sandbox:\n%s", status)
	}
}
