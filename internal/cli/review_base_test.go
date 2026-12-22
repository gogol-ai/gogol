//go:build unix

package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// baseProject is reviewProject in a git repository with no system or
// global configuration, where the fake programs' own files are ignored.
func baseProject(t *testing.T) (dir, wf, state, out string) {
	t.Helper()
	// TestMain has isolated git from the developer's configuration.
	dir, wf, state, out = reviewProject(t, true)
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("received.*\nargs.*\nstate/\n"), 0o644)
	cmd := exec.Command("git", "add", "-A")
	cmd.Dir = dir
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, b)
	}
	return dir, wf, state, out
}

func reviewDiffLine(t *testing.T, logs string) string {
	t.Helper()
	for _, l := range strings.Split(logs, "\n") {
		if strings.HasPrefix(l, "# review diff: ") {
			return l
		}
	}
	t.Fatalf("logs have no review diff line:\n%s", logs)
	return ""
}

// The base of a review after a retry, end to end: attempt 1 edits a.go and answers
// human, so no review runs; the operator retries; attempt 2 changes
// nothing. Its reviewer receives the change to a.go against the tree at the
// start of the task, and logs name that base.
func TestReviewDiffBaseAfterRetry(t *testing.T) {
	t.Parallel()
	dir, wf, state, out := baseProject(t)
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"unsure\"}`)
	stdout, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, stdout, errOut)
	}
	id := runID(t, stdout)
	if _, err := os.Stat(filepath.Join(out, "received.1")); err == nil {
		t.Fatal("a reviewer ran for attempt 1")
	}
	setenv(t, "FAKE_REPLY", "")
	setenv(t, "FAKE_EDIT", "")
	if stdout, errOut, code := gogol(t, dir, "resume", id, "--retry", "implement", "--state-dir", state); code != 0 {
		t.Fatalf("resume --retry: %d\n%s\n%s", code, stdout, errOut)
	}
	sent, _ := os.ReadFile(filepath.Join(out, "received.2"))
	for _, want := range []string{"diff base: tree at the start of task implement (taken in attempt 1, iteration 1), sha256 ",
		"## changed paths since the task started\nmodified a.go\n", "## changed in this attempt\nnone\n", "+cheated"} {
		if !strings.Contains(string(sent), want) {
			t.Errorf("reviewer was not sent %q:\n%s", want, sent)
		}
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	line := reviewDiffLine(t, logs)
	t.Logf("observed: %s", line)
	if !regexp.MustCompile(`^# review diff: \S+/review/implement\.2/diff\.patch \(1 paths, [1-9]\d* bytes, since task start \(attempt 1, tree [0-9a-f]{12}\); this attempt changed 0\)$`).MatchString(line) {
		t.Errorf("review diff line = %q", line)
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "review pass (rev m2)") || strings.Contains(l, "empty diff") {
		t.Errorf("status: %s", l)
	}
}

// A task that changed nothing is reviewed, and status and logs say its
// diff was empty.
func TestReviewEmptyDiffShown(t *testing.T) {
	t.Parallel()
	dir, wf, state, out := baseProject(t)
	setenv(t, "FAKE_EDIT", "")
	stdout, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, stdout, errOut)
	}
	id := runID(t, stdout)
	if sent, _ := os.ReadFile(filepath.Join(out, "received.1")); !strings.Contains(string(sent), "no change since the task started") {
		t.Errorf("reviewer was sent:\n%s", sent)
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "review pass (rev m2), empty diff") {
		t.Errorf("status: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if line := reviewDiffLine(t, logs); !strings.Contains(line, "(0 paths, 0 bytes, since task start (attempt 1, tree ") ||
		!strings.HasSuffix(line, "; this attempt changed 0; empty diff)") {
		t.Errorf("review diff line = %q", line)
	}
}
