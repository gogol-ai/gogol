//go:build unix

package cli_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// realCassette makes the fixture repository of the cassette in
// internal/cassette/testdata/replay-claude with the script that was used to
// record it (internal/cassette/testdata/make-replay-repo.sh), in a
// temporary directory, with a PATH that has no agent CLI on it, and returns
// the repository, a state directory and the cassette. The repository's one
// commit has a fixed id, the cassette's base commit, so the replay needs
// nothing of this repository's history: it runs in a shallow checkout and
// in a directory other than the one the run was recorded in. It skips with
// -short.
func realCassette(t *testing.T) (dir, state, cas string) {
	t.Helper()
	if testing.Short() {
		t.Skip("replays a recorded cassette in a fixture repository")
	}
	isolateGit(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	testdata := filepath.Join(root, "internal", "cassette", "testdata")
	cas = filepath.Join(testdata, "replay-claude")
	tmp := t.TempDir()
	if real, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = real
	}
	dir, state = filepath.Join(tmp, "repo"), filepath.Join(tmp, "state")
	out, err := command(t, "sh", filepath.Join(testdata, "make-replay-repo.sh"), dir).CombinedOutput()
	if err != nil {
		t.Fatalf("make the fixture repository: %v\n%s", err, out)
	}
	var m struct {
		BaseCommit string `json:"base_commit"`
	}
	if err := json.Unmarshal([]byte(fileText(t, filepath.Join(cas, "cassette.json"))), &m); err != nil {
		t.Fatal(err)
	}
	if head := strings.TrimSpace(string(out)); head != m.BaseCommit {
		t.Fatalf("the fixture repository is commit %s, the cassette was recorded from %s: the fixture's files changed; record the cassette again or restore them", head, m.BaseCommit)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	setenv(t, "PATH", filepath.Dir(gitPath)+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	if _, err := lookPath(t, "claude"); err == nil {
		t.Fatal("claude is still on PATH")
	}
	return dir, state, cas
}

// The cassette of a real claude run replays unchanged, with no
// agent, and matches the recording.
func TestRealCassetteReplay(t *testing.T) {
	t.Parallel()
	dir, state, cas := realCassette(t)
	start := time.Now()
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
	mustContain(t, "replay output", out, "Replay: 3 attempts and 1 review match the recording")
	// What the checks of the recorded run printed is in the cassette: the
	// failed check of the agent's first attempt, and the shell task's check.
	for name, want := range map[string]string{
		"colour.1/blue/stdout.log": "the check expects the colour blue in replay-fixture/colour.txt\n",
		"colour.2/blue/stdout.log": "",
		"show.1/kept/stdout.log":   "blue\n",
	} {
		if got := fileText(t, filepath.Join(cas, "checks", filepath.FromSlash(name))); got != want {
			t.Errorf("checks/%s: %q, want %q", name, got, want)
		}
	}
	t.Logf("replayed in %s", time.Since(start).Round(time.Millisecond))
}

// A rate-limit fault inserted before colour attempt 2 of the real
// cassette: the wait is recorded, not slept, and the recorded attempt 2 is
// served as attempt 3 with its prompt drift expected.
func TestRealCassetteRateLimit(t *testing.T) {
	t.Parallel()
	dir, state, cas := realCassette(t)
	out, code, id := injectAndReplay(t, dir, state, cas, "--at", "colour:2", "--insert", "--fault", "rate-limit", "--resets-in", "40m")
	if code != 0 {
		t.Fatalf("replay: %d\n%s", code, out)
	}
	mustContain(t, "replay output", out,
		"Replay: injected fault: rate-limit at colour attempt 2 (insert",
		"match the recording")
	wantAttempt(t, attempt(t, state, id, "colour", 2), "failed", "rate_limited", "429")
	if a := attempt(t, state, id, "colour", 2); a.WaitUntil == nil {
		t.Error("the injected rate limit recorded no wait")
	}
	wantAttempt(t, attempt(t, state, id, "colour", 3), "succeeded", "", "")
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); !strings.Contains(st, "colour  succeeded  2 +1 waited") {
		t.Errorf("status:\n%s", st)
	}
}
