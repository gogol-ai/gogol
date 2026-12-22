package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func writeLog(t *testing.T, dir, rel, body string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFeedbackFailingCheck(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e := testEngine(gitrepo.Repository{}, dir)
	writeLog(t, dir, "l/tests.out", "FAIL TestParse\n")
	writeLog(t, dir, "l/tests.err", "exit\x00 status 1\n")
	// The notes copy is what the agent can write; it must not matter.
	writeLog(t, dir, "runs/r/artifacts/a/notes/checks/attempt-1.txt", "all checks passed")
	one := 1
	fb := e.requester().feedback(runmodel.AttemptRecord{N: 1, Iteration: 1, Verdict: runmodel.VerdictPass}, []runmodel.CheckRecord{
		{Name: "lint", Command: "make lint", Outcome: executor.OutcomeSucceeded},
		{Name: "tests", Command: "go test\n./...", Outcome: executor.OutcomeFailed, ExitCode: &one,
			StdoutPath: "l/tests.out", StderrPath: "l/tests.err"},
	})
	want := "--- gogol: why iteration 1 did not pass (attempt 1) ---\nverdict: pass\ncheck lint: passed\n" +
		"check tests: failed (exit code 1)\n$ go test ./...\n[stdout]\nFAIL TestParse\n[stderr]\nexit\uFFFD status 1\n--- end of gogol block ---\n"
	if fb != want {
		t.Errorf("feedback =\n%s\nwant\n%s", fb, want)
	}
}

func TestFeedbackFailVerdict(t *testing.T) {
	t.Parallel()
	e := testEngine(gitrepo.Repository{}, t.TempDir())
	fb := e.requester().feedback(runmodel.AttemptRecord{N: 2, Iteration: 1, Verdict: runmodel.VerdictFail, VerdictReason: "cannot find\nthe parser"}, nil)
	for _, want := range []string{"verdict: fail: cannot find the parser\n", "checks: not run (verdict fail)\n"} {
		if !strings.Contains(fb, want) {
			t.Errorf("feedback lacks %q:\n%s", want, fb)
		}
	}
}

func TestFeedbackBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e := testEngine(gitrepo.Repository{}, dir)
	// 1 MiB with a multi-byte rune and invalid bytes near the cut.
	body := strings.Repeat("x", 1<<20-20) + "\xff\xfeé tail end\n"
	writeLog(t, dir, "l/big.out", body)
	var checks []runmodel.CheckRecord
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		checks = append(checks, runmodel.CheckRecord{Name: n, Command: "x", Outcome: executor.OutcomeTimeout, StdoutPath: "l/big.out"})
	}
	fb := e.requester().feedback(runmodel.AttemptRecord{N: 1, Iteration: 1}, checks)
	if len(fb) > MaxFeedbackBytes {
		t.Errorf("feedback is %d bytes", len(fb))
	}
	for _, want := range []string{"check a: timed out", "of 1048570 bytes; full log: l/big.out]", "é tail end\n", "\uFFFD"} {
		if !strings.Contains(fb, want) {
			t.Errorf("feedback lacks %q", want)
		}
	}
	first := fb[:strings.Index(fb, "check b:")]
	if len(first) > MaxCheckFeedbackBytes+200 {
		t.Errorf("one check takes %d bytes", len(first))
	}
	if !strings.Contains(fb, "[further checks left out") {
		t.Error("cut of further checks is not stated")
	}
}

func TestFeedbackMissingLog(t *testing.T) {
	t.Parallel()
	e := testEngine(gitrepo.Repository{}, t.TempDir())
	fb := e.requester().feedback(runmodel.AttemptRecord{N: 1, Iteration: 2}, []runmodel.CheckRecord{
		{Name: "t", Command: "x", Outcome: executor.OutcomeFailed, StdoutPath: "nope.out"},
	})
	if !strings.Contains(fb, "check t: failed\n") || !strings.Contains(fb, "[stdout: output unavailable:") {
		t.Errorf("feedback = %s", fb)
	}
}

// The cost counted for a session sums the last attempt of each iteration
// back to the one that started it; retried attempts and earlier sessions
// are left out, and an unknown cost in the chain makes the sum unknown.
func TestSessionCost(t *testing.T) {
	t.Parallel()
	f := func(v float64) *float64 { return &v }
	atts := []runmodel.AttemptRecord{
		{N: 1, Iteration: 1, SessionID: "old", CostUSD: f(5)},
		{N: 2, Iteration: 2, SessionID: "s", CostUSD: f(1)},                          // started a new session
		{N: 3, Iteration: 3, SessionID: "s", ContinuedSession: "s", CostUSD: f(0.5)}, // retried
		{N: 4, Iteration: 3, SessionID: "s", ContinuedSession: "s", CostUSD: f(0.25)},
	}
	if got := sessionCost(atts, 4); got == nil || *got != 1.25 {
		t.Fatalf("sessionCost = %v, want 1.25", got)
	}
	if got := sessionCost(atts, 3); got == nil || *got != 1 {
		t.Fatalf("sessionCost(3) = %v, want 1", got)
	}
	atts[1].CostUSD = nil
	if got := sessionCost(atts, 4); got != nil {
		t.Fatalf("sessionCost with unknown = %v, want nil", *got)
	}
	if got := sessionCost(atts, 1); got != nil {
		t.Fatalf("sessionCost(1) = %v, want nil", *got)
	}
}
