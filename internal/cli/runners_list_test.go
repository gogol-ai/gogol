//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const mineRunner = "name: mine\ncustom_program: true\ncommand: [mine, \"{prompt}\"]\noutput: {format: text}\n"

// runnersDirs returns a directory with a workflow file in it and the
// user's runner directory, neither of which holds a runner yet.
func runnersDirs(t *testing.T) (dir, wf, user string) {
	t.Helper()
	dir = t.TempDir()
	xdg := filepath.Join(t.TempDir(), "xdg")
	setenv(t, "XDG_CONFIG_HOME", xdg)
	wf = writeWF(t, dir, "version: v1\nname: x\ntasks:\n  - id: a\n    command: \"true\"\n")
	return dir, wf, filepath.Join(xdg, "gogol", "runners")
}

func listed(t *testing.T, out, re string) {
	t.Helper()
	if !regexp.MustCompile(re).MatchString(out) {
		t.Errorf("missing %s in:\n%s", re, out)
	}
}

func TestRunnersNoRunnerDirectory(t *testing.T) {
	t.Parallel()
	dir, wf, _ := runnersDirs(t)
	out, errOut, code := gogol(t, dir, "runners", "--workflow", wf)
	if code != 0 || errOut != "" {
		t.Fatalf("%d %q", code, errOut)
	}
	listed(t, out, `claude\s+builtin\s`)
	listed(t, out, `codex\s+builtin\s`)
}

// A directory where a runner file should be is that name's definition: the
// listing shows it with an error and the built-in as shadowed, as a task
// naming the runner fails to validate.
func TestRunnersDirectoryInPlaceOfRunnerFile(t *testing.T) {
	t.Parallel()
	dir, wf, _ := runnersDirs(t)
	if err := os.MkdirAll(filepath.Join(dir, "runners", "claude.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, dir, "runners", "--workflow", wf)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	listed(t, out, `claude\s+project\s+-\s+-\s+-\s+-\s+-\s+\S+claude\.yaml: ERROR: not a regular file \(shadows builtin:claude\)`)
	if regexp.MustCompile(`claude\s+builtin`).MatchString(out) {
		t.Errorf("the built-in claude is listed as usable:\n%s", out)
	}
	agentWF := filepath.Join(dir, "agent.yaml")
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("do it\n"), 0o644)
	os.WriteFile(agentWF, []byte("version: v1\nname: x\ntasks:\n  - id: a\n    executor: agent\n    runner: claude\n    prompt: p.md\n"), 0o644)
	if _, errOut, code := gogol(t, dir, "validate", agentWF); code == 0 || !strings.Contains(errOut, "claude.yaml") {
		t.Errorf("validate: %d %q", code, errOut)
	}
}

func TestRunnersLinkToRunnerFile(t *testing.T) {
	t.Parallel()
	dir, wf, user := runnersDirs(t)
	store := t.TempDir()
	os.WriteFile(filepath.Join(store, "real.yaml"), []byte(mineRunner), 0o644)
	os.MkdirAll(user, 0o755)
	if err := os.Symlink(filepath.Join(store, "real.yaml"), filepath.Join(user, "mine.yaml")); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, dir, "runners", "--workflow", wf)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	listed(t, out, `mine\s+user\s+mine`)
}

func TestRunnersDirectorySearchedNotListed(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir, wf, user := runnersDirs(t)
	os.MkdirAll(user, 0o755)
	os.WriteFile(filepath.Join(user, "mine.yaml"), []byte(mineRunner), 0o644)
	os.Chmod(user, 0o111)
	t.Cleanup(func() { os.Chmod(user, 0o755) })
	out, errOut, code := gogol(t, dir, "runners", "--workflow", wf)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	listed(t, out, `claude\s+builtin\s+claude`)
	if strings.Contains(out, "ERROR") || regexp.MustCompile(`(?m)^mine\s`).MatchString(out) {
		t.Errorf("listing:\n%s", out)
	}
	if !strings.Contains(errOut, user) || !strings.Contains(errOut, "could not be listed") || !strings.Contains(errOut, "not shown") {
		t.Errorf("stderr = %q", errOut)
	}
}

func TestRunnersDirectoryListedNotSearched(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir, wf, user := runnersDirs(t)
	os.MkdirAll(user, 0o755)
	os.WriteFile(filepath.Join(user, "mine.yaml"), []byte(mineRunner), 0o644)
	os.Chmod(user, 0o444)
	t.Cleanup(func() { os.Chmod(user, 0o755) })
	out, errOut, code := gogol(t, dir, "runners", "--workflow", wf)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	// What a task naming claude gets: the lookup in the user's directory fails.
	listed(t, out, `claude\s+user\s+-\s+-\s+-\s+-\s+-\s+\S+claude\.yaml: ERROR: .*permission denied \(shadows builtin:claude\)`)
	listed(t, out, `mine\s+user\s+-\s+-\s+-\s+-\s+-\s+\S+mine\.yaml: ERROR: .*permission denied`)
}

// Each built-in names the program version its mapping was recorded with; a
// runner from a file names none.
func TestRunnersRecordedColumn(t *testing.T) {
	t.Parallel()
	dir, wf, _ := runnersDirs(t)
	os.MkdirAll(filepath.Join(dir, "runners"), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "mine.yaml"), []byte(mineRunner), 0o644)
	out, errOut, code := gogol(t, dir, "runners", "--workflow", wf)
	if code != 0 || errOut != "" {
		t.Fatalf("%d %q\n%s", code, errOut, out)
	}
	listed(t, out, `(?m)^RUNNER\s+SOURCE\s+PROGRAM\s+CAPABILITIES\s+READ_ONLY\s+LIVE_USAGE\s+RECORDED\s+LOCATION$`)
	listed(t, out, `(?m)^claude\s+builtin\s.*\syes\s+2\.1\.341\s+builtin:`)
	listed(t, out, `(?m)^codex\s+builtin\s.*\s-\s+0\.175\.0\s+builtin:`)
	listed(t, out, `(?m)^qwen\s+builtin\s+qwen.*\smodes=plan\s+-\s+0\.30\.6\s+builtin:`)
	listed(t, out, `(?m)^agy\s+builtin\s+agy.*\smodes=plan\s+-\s+1\.6\.1\s+builtin:`)
	listed(t, out, `(?m)^mine\s+project\s.*\s-\s+-\s+\S+mine\.yaml`)
}
