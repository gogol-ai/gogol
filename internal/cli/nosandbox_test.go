//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/sandbox"
)

// --no-sandbox for verify and the gate of land through the
// binary and the real sandbox.

func TestNoSandboxInUsage(t *testing.T) {
	out, _, code := inproc(t, "--help")
	if code != 0 {
		t.Fatal(code)
	}
	flat := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{"[--at COMMIT] [--task T] [--no-sandbox]", "[--accept-unverified --reason TEXT] [--no-sandbox]",
		"--no-sandbox runs the re-run checks unconfined with your privileges", "it is recorded and shown, and it is not an override",
		"--no-sandbox runs the gate's checks unconfined"} {
		if !strings.Contains(flat, want) {
			t.Errorf("usage lacks %q", want)
		}
	}
}

func TestVerifyNoSandboxCommand(t *testing.T) {
	t.Parallel()
	dir, state := verifyProject(t)
	out, errOut, code := gogol(t, dir, "run", "ci/wf.yaml", "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	// Deterministic on every machine: with the flag no probe runs.
	out, errOut, code = gogol(t, dir, "verify", id, "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Sandbox: none\n") || !strings.Contains(out, "Sandbox:   none (--no-sandbox): checks ran unconfined\n") {
		t.Fatalf("verify --no-sandbox: %d\n%s\n%s", code, out, errOut)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, ", checks ran unconfined (--no-sandbox)\n") || !strings.Contains(st, "Verified: verified at ") {
		t.Errorf("status:\n%s", st)
	}
	out, _, code = gogol(t, dir, "verify", id, "--no-sandbox", "--task", "implement", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "task implement") || !strings.Contains(out, "(--no-sandbox)") {
		t.Errorf("with --task: %d\n%s", code, out)
	}
}

// stateWriteProject is verifyProject whose check also writes the state
// directory: it passes in the run (checks run unconfined) and fails under
// verify's sandbox.
func stateWriteProject(t *testing.T) (dir, state string) {
	t.Helper()
	dir, state = verifyProject(t)
	wf := filepath.Join(dir, "ci", "wf.yaml")
	data, _ := os.ReadFile(wf)
	body := strings.Replace(string(data), `      - {name: tests, command: "sh test.sh"}`,
		"      - {name: tests, command: \"sh test.sh\"}\n      - {name: procs, command: \"echo x > '"+filepath.Join(state, "planted")+"'\"}", 1)
	if err := os.WriteFile(wf, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	opCommit(t, dir, "procs check")
	return dir, state
}

func TestNoSandboxWhereTheSandboxBreaksACheck(t *testing.T) {
	t.Parallel()
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox on this machine: %v", err)
	}
	dir, state := stateWriteProject(t)
	id := gatedRunID(t, dir, state)
	out, _, code := gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "diverged") {
		t.Fatalf("verify under the sandbox: %d\n%s", code, out)
	}
	out, errOut, code := gogol(t, dir, "verify", id, "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "2 reproduced") {
		t.Fatalf("verify --no-sandbox: %d\n%s\n%s", code, out, errOut)
	}

	os.WriteFile(filepath.Join(dir, "other.txt"), []byte("op\n"), 0o644)
	opCommit(t, dir, "op")
	head, tip := git(t, dir, "rev-parse", "main"), git(t, dir, "rev-parse", "gogol/"+id)
	_, errOut, code = gogol(t, dir, "land", id, "--squash", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "the gate did not pass") || strings.Contains(errOut, "--accept-unverified") ||
		strings.Contains(errOut, "--no-sandbox") {
		t.Fatalf("sandboxed gate: %d\n%s", code, errOut)
	}
	if git(t, dir, "rev-parse", "main") != head || git(t, dir, "rev-parse", "gogol/"+id) != tip {
		t.Fatal("a refused gate moved something")
	}
	out, errOut, code = gogol(t, dir, "land", id, "--squash", "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "on main: 2 reproduced   Sandbox: none (--no-sandbox)\n") || !strings.Contains(out, "Landed run "+id+" into main by squash") {
		t.Fatalf("unsandboxed gate: %d\n%s\n%s", code, out, errOut)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "(squash, gate verified, gate unsandboxed), ") || !strings.Contains(st, "(land gate candidate)") ||
		!strings.Contains(st, ", checks ran unconfined (--no-sandbox)") {
		t.Errorf("status:\n%s", st)
	}
	out, _, code = gogol(t, dir, "land", id, "--squash", "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "already landed") || strings.Contains(out, "Gate:") {
		t.Errorf("again: %d\n%s", code, out)
	}
}

func TestNoSandboxIsNotAnOverride(t *testing.T) {
	t.Parallel()
	dir, state := gatedProject(t)
	id := gatedRunID(t, dir, state)
	os.WriteFile(filepath.Join(dir, "broken"), []byte("b\n"), 0o644)
	opCommit(t, dir, "break")
	_, errOut, code := gogol(t, dir, "land", id, "--squash", "--no-sandbox", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "check clean: diverged") || !strings.Contains(errOut, "gogol land "+id+" --squash --accept-unverified --reason <text>") {
		t.Fatalf("real failure: %d\n%s", code, errOut)
	}
	out, errOut, code := gogol(t, dir, "land", id, "--merge", "--no-sandbox", "--accept-unverified", "--reason", "main is red", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Gate:      overridden: ") || !strings.Contains(out, "Sandbox: none (--no-sandbox)") {
		t.Fatalf("both flags: %d\n%s\n%s", code, out, errOut)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "(merge, gate overridden, gate unsandboxed") {
		t.Errorf("status:\n%s", st)
	}
}

func TestLandNoSandboxUsage(t *testing.T) {
	t.Parallel()
	dir, state := gatedProject(t)
	id := gatedRunID(t, dir, state)
	head := git(t, dir, "rev-parse", "main")
	_, errOut, code := gogol(t, dir, "land", id, "--no-sandbox", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "--no-sandbox needs --squash or --merge: landing by fast-forward runs no checks") ||
		!strings.Contains(errOut, "usage: gogol land") {
		t.Errorf("%d %s", code, errOut)
	}
	if git(t, dir, "rev-parse", "main") != head {
		t.Error("a usage error moved main")
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(st, "Landed:") || strings.Contains(st, "Verified:") {
		t.Errorf("a usage error recorded something:\n%s", st)
	}
}
