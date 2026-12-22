//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// examples/notify.yaml with examples/notify.sh, a stand-in osascript and
// notify-send on PATH recording what they were asked to show.
func TestNotifyExample(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir := realDir(t)
	for _, p := range []string{"examples/notify.yaml", "examples/notify.sh"} {
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		writeFile(t, filepath.Join(dir, p), fileText(t, filepath.Join(root, p)), mode)
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	bin, shown := realDir(t), filepath.Join(realDir(t), "shown")
	for _, name := range []string{"osascript", "notify-send"} {
		// The last two arguments are the title and the text.
		writeFile(t, filepath.Join(bin, name), "#!/bin/sh\nfor a; do t=\"$m\"; m=\"$a\"; done\nprintf '%s / %s\\n' \"$t\" \"$m\" >> '"+shown+"'\n", 0o755)
	}
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
	state := realDir(t)

	// In a worktree, so that verify finds the committed workflow.
	out, errOut, code := gogol(t, dir, "run", "examples/notify.yaml", "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d %s\n%s", code, errOut, out)
	}
	id := runID(t, out)
	if got := fileText(t, shown); got != "gogol: notify / run "+id+" succeeded\n" {
		t.Fatalf("shown: %q", got)
	}
	v, errOut, code := gogol(t, dir, "verify", id, "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(v, "verify: verified") {
		t.Errorf("verify: %d %s\n%s", code, errOut, v)
	}

	if err := os.Remove(shown); err != nil {
		t.Fatal(err)
	}
	setenv(t, "FAIL", "1")
	out, _, code = gogol(t, dir, "run", "examples/notify.yaml", "--state-dir", state)
	if code == 0 {
		t.Fatalf("run with FAIL=1 succeeded:\n%s", out)
	}
	id = runID(t, out)
	want := "gogol: notify / task test failed: failed (exit 1)\ngogol: notify / run " + id + " failed: failed: test\n"
	if got := fileText(t, shown); got != want {
		t.Fatalf("shown:\n%s\nwant:\n%s", got, want)
	}
}
