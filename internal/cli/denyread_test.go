//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const unconfined = "run with your privileges and can read and write whatever you can"

// secretHome makes a home directory with credentials in it and makes it the
// commands' HOME.
func secretHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, f := range []string{".ssh/id", ".aws/credentials", "vault/token"} {
		writeFile(t, filepath.Join(home, f), "secret "+f+"\n", 0o600)
	}
	setenv(t, "HOME", home)
	return home
}

func sandboxedWF(execution, tail string) string {
	return "version: v1\nname: agents\nexecution:\n  sandbox: true\n" + execution + `tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
` + tail
}

func readOut(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "read.out"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A sandboxed agent cannot read the denied paths; a shell task and a check
// of the same run can; the attempt's notes name the paths.
func TestSandboxDeniesReads(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	home := secretHome(t)
	files := filepath.Join(home, ".ssh", "id") + " " + filepath.Join(home, ".aws", "credentials") + " " + filepath.Join(home, "vault", "token")
	for _, tc := range []struct{ name, execution, want string }{
		{"built-in list", "", "secret vault/token\n"},
		{"exception", "  sandbox_allow_read: [\"~/.aws\"]\n", "secret .aws/credentials\nsecret vault/token\n"},
		{"added", "  sandbox_deny_read: [\"~/vault\"]\n", ""},
	} {
		dir, _ := agentProject(t)
		setenv(t, "FAKE_READ", files)
		wf := writeWF(t, dir, sandboxedWF(tc.execution, `    checks: [{name: key, command: 'cat "$HOME/.ssh/id"'}]
  - {id: shell, executor: shell, command: 'cat "$HOME/.ssh/id" > shell.out'}
`))
		state := t.TempDir()
		out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
		if code != 0 {
			t.Fatalf("%s: %d %q %q", tc.name, code, out, errOut)
		}
		if got := readOut(t, dir); got != tc.want {
			t.Errorf("%s: the agent read %q, want %q", tc.name, got, tc.want)
		}
		if !exists(filepath.Join(dir, "shell.out")) {
			t.Errorf("%s: the shell task did not run", tc.name)
		}
		if strings.Contains(errOut, unconfined) {
			t.Errorf("%s: a sandboxed run warned: %s", tc.name, errOut)
		}
		var notes string
		filepath.Walk(state, func(p string, fi os.FileInfo, err error) error {
			if err == nil && fi.Name() == "notes.txt" {
				b, _ := os.ReadFile(p)
				notes += string(b)
			}
			return nil
		})
		if !strings.Contains(notes, "did not let it read ~/.ssh") || !strings.Contains(notes, "execution.sandbox_allow_read") {
			t.Errorf("%s: notes: %q", tc.name, notes)
		}
	}
}

// verify confines the checks it re-runs, but lets them read what they read
// in the run.
func TestVerifyDoesNotDenyReads(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	secretHome(t)
	dir, _ := agentProject(t)
	wf := writeWF(t, dir, sandboxedWF("  worktree: true\n", "    writes: [read.out, \"received.*\", \"args.*\"]\n    checks: [{name: key, command: 'grep -q secret \"$HOME/.ssh/id\"'}]\n"))
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "base")
	state := t.TempDir()
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	id := strings.Fields(out)[1]
	out, errOut, code = gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 0 || strings.Contains(out, "Sandbox:   none") || !strings.Contains(out, "reproduced") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
}

// A denied path that hides what an agent needs refuses the run before
// anything exists, and doctor says the same.
func TestDeniedPathConflicts(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	home := secretHome(t)
	dir, _ := agentProject(t)
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, execution, want string }{
		{"writable path", "  sandbox_write: [\"~/vault/cache\"]\n  sandbox_deny_read: [\"~/vault\"]\n", "~/vault, which covers the sandbox_write path " + home},
		{"working directory", "  sandbox_deny_read: [" + filepath.Dir(real) + "]\n", "covers the working directory"},
		{"built-in entry", "  sandbox_write: [\"~/.kube/cache\"]\n", "list it in execution.sandbox_allow_read"},
	} {
		wf := writeWF(t, dir, sandboxedWF(tc.execution, ""))
		state := t.TempDir()
		_, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
		if code != 2 || !strings.Contains(errOut, tc.want) {
			t.Errorf("%s: %d %q", tc.name, code, errOut)
		}
		if out, _, _ := gogol(t, dir, "list", "--state-dir", state); strings.Contains(out, "agents") {
			t.Errorf("%s: a run exists: %s", tc.name, out)
		}
		out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", state)
		if code != 1 {
			t.Errorf("%s: doctor: %d\n%s", tc.name, code, out)
		}
		reported(t, out, "FAIL", "sandbox", tc.want)
	}
}

// ownRunner adds a runner that says it confines itself.
func ownRunner(t *testing.T, dir string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "runners", "fake.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Replace(string(b), "name: fake\n", "name: own\nown_sandbox: true\npermission_modes: [safe]\nread_only: {permission_modes: [safe]}\n", 1)
	s = strings.Replace(s, `"{@budget}"]`, `"{@budget}", "{@permission_mode}"]`, 1)
	s = strings.Replace(s, "options:\n", "options:\n  permission_mode: [--mode, \"{permission_mode}\"]\n", 1)
	writeFile(t, filepath.Join(dir, "runners", "own.yaml"), s, 0o644)
	s = strings.Replace(string(b), "name: fake\n", "name: judge\npermission_modes: [safe]\nread_only: {permission_modes: [safe]}\nsandbox_write: [\"~/judge\"]\n", 1)
	s = strings.Replace(s, `"{@budget}"]`, `"{@budget}", "{@permission_mode}"]`, 1)
	s = strings.Replace(s, "options:\n", "options:\n  permission_mode: [--mode, \"{permission_mode}\"]\n", 1)
	writeFile(t, filepath.Join(dir, "runners", "judge.yaml"), s, 0o644)
	writeFile(t, filepath.Join(dir, "prompts", "judge.md"), "judge", 0o644)
}

const ownTask = "  - {id: fix, executor: agent, runner: own, permission_mode: safe, prompt: prompts/do.md"
const judged = ", review: {runner: judge, permission_mode: safe, prompt: prompts/judge.md}"

// The denied paths do not reach a runner that confines itself, which the
// start says; its reviewer is confined and checked all the same.
func TestDeniedPathsAndOwnSandbox(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	home := secretHome(t)
	dir, _ := agentProject(t)
	ownRunner(t, dir)
	head := "version: v1\nname: agents\nexecution:\n  sandbox: true\n  sandbox_deny_read: [\"~/vault\"]\ntasks:\n"
	wf := writeWF(t, dir, head+ownTask+"}\n")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", t.TempDir())
	if code != 0 || !strings.Contains(errOut, "sandbox_deny_read does not apply to fix:") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	git(t, dir, "init", "-q")
	wf = writeWF(t, dir, head+ownTask+judged+"}\n")
	out, errOut, _ = gogol(t, dir, "doctor", wf, "--state-dir", t.TempDir())
	if !strings.Contains(out, "confines fix (review); fix: the runner's own sandbox") {
		t.Errorf("%s\n%s", out, errOut)
	}
	// The reviewer's writable path is inside the state directory.
	_, errOut, code = gogol(t, dir, "run", wf, "--state-dir", home)
	if code != 2 || !strings.Contains(errOut, "sandbox_write path ~/judge is inside the state directory") {
		t.Errorf("%d %q", code, errOut)
	}
}

func TestUnconfinedWarning(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	ownRunner(t, dir)
	git(t, dir, "init", "-q")
	const head = "version: v1\nname: agents\n"
	fake := "tasks:\n  - {id: implement, executor: agent, runner: fake, prompt: prompts/do.md}\n"
	for _, tc := range []struct {
		name, body string
		flags      []string
		want       string
	}{
		{"nobody chose", head + fake, nil, "the agents of implement " + unconfined},
		{"declined by flag", head + fake, []string{"--no-sandbox"}, ""},
		{"declined in the file", head + "execution: {sandbox: false}\n" + fake, nil, ""},
		{"own sandbox", head + "tasks:\n" + ownTask + "}\n", nil, ""},
		{"only the reviewer", head + "tasks:\n" + ownTask + judged + "}\n", nil, "the agents of fix (review) " + unconfined},
		{"shell", head + "tasks:\n  - {id: s, executor: shell, command: \"true\"}\n", nil, ""},
	} {
		writeWF(t, dir, tc.body)
		check := func(command, text string) {
			if tc.want == "" && strings.Contains(text, unconfined) || !strings.Contains(text, tc.want) {
				t.Errorf("%s: %s: %q", tc.name, command, text)
			}
		}
		state := t.TempDir()
		args := append([]string{wf, "--state-dir", state}, tc.flags...)
		out, errOut, code := gogol(t, dir, append([]string{"run"}, args...)...)
		// The stand-in reviewer writes files and fails its review; what
		// matters here is that the run started.
		if code == 2 {
			t.Errorf("%s: %d %q %q", tc.name, code, out, errOut)
		}
		check("run", errOut)
		out, _, _ = gogol(t, dir, append([]string{"doctor"}, args...)...)
		check("doctor", out)
		if tc.want != "" {
			reported(t, out, "warn", "sandbox", tc.want)
		}
		if _, errOut, _ := gogol(t, dir, "validate", wf); strings.Contains(errOut, unconfined) {
			t.Errorf("%s: validate warned: %s", tc.name, errOut)
		}
	}
}

// resume follows the stored run and does not repeat the warning.
func TestResumeDoesNotWarnUnconfined(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	setenv(t, "FAKE_FAIL", "1")
	state := t.TempDir()
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code == 0 || !strings.Contains(errOut, unconfined) {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	setenv(t, "FAKE_FAIL", "")
	if _, errOut, code := gogol(t, dir, "resume", strings.Fields(out)[1], "--retry", "implement", "--state-dir", state); code != 0 || strings.Contains(errOut, unconfined) {
		t.Errorf("resume: %d %q", code, errOut)
	}
}
