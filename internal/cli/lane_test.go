//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A workflow with a lane task is refused by run --no-worktree, and no run
// is created.
func TestLaneWithoutWorktreeRefused(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: lanes
execution: {worktree: true}
tasks:
  - {id: impl, executor: agent, runner: claude, prompt: p.md, writes: ["a/**"], isolation: worktree, allowed_tools: [Read], checks: [{name: t, command: "true"}]}
`)
	if err := os.WriteFile(filepath.Join(dir, "p.md"), []byte("do it\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q")
	if out, errOut, code := gogol(t, dir, "validate", wf); code != 0 {
		t.Fatalf("validate: %d\n%s%s", code, out, errOut)
	}
	_, errOut, code := gogol(t, dir, "run", wf, "--no-worktree", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, `task "impl" sets isolation: worktree`) {
		t.Errorf("run --no-worktree: %d %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(state, "runs")); err == nil {
		entries, _ := os.ReadDir(filepath.Join(state, "runs"))
		if len(entries) > 0 {
			t.Errorf("a run was created: %v", entries)
		}
	}
}
