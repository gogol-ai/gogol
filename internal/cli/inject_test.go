//go:build unix

package cli_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// Usage errors of cassette inject exit 2 and write nothing; the
// help text lists both commands.
func TestInjectUsage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst")
	for _, args := range [][]string{
		{"cassette", "inject", "src", dst, "--at", "build:1", "--insert", "--fault", "stall", "--resets-in", "5m"},
		{"cassette", "inject", "src", dst, "--at", "build:1", "--insert", "--replace", "--fault", "stall"},
		{"cassette", "inject", "src", dst, "--at", "build:1", "--fault", "stall"},
		{"cassette", "inject", "src", dst, "--at", "build", "--insert", "--fault", "stall"},
		{"cassette", "inject", "src", dst, "--at", "build:1", "--insert"},
		{"cassette", "inject", "src", "--at", "build:1", "--insert", "--fault", "stall"},
		{"cassette", "rehash"},
	} {
		_, errOut, code := gogol(t, dir, args...)
		if code != 2 {
			t.Errorf("%v: exit %d\n%s", args, code, errOut)
		}
		if _, err := os.Stat(dst); err == nil {
			t.Fatalf("%v wrote %s", args, dst)
		}
	}
	out, _, _ := gogol(t, dir, "--help")
	for _, want := range []string{
		"gogol cassette inject SRC DST --at TASK:N --insert|--replace --fault KIND",
		"[--resets-in DUR] [--exit N]",
		"gogol cassette rehash DIR",
		"leaving SRC unchanged",
		"rate-limit-no-reset",
		"For cassette inject and cassette rehash: 0 written, 2 refused",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

// Rehash after a hand edit, and its refusals.
func TestRehash(t *testing.T) {
	t.Parallel()
	dir, state, _ := replayProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	stdout := filepath.Join(cas, "attempts", "plan.1", "stdout.log")
	b, err := os.ReadFile(stdout)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(stdout, append(b, []byte("{\"type\":\"system\",\"subtype\":\"note\"}\n")...), 0o644)
	if _, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state); code != 2 || !strings.Contains(errOut, "plan.1/stdout.log") {
		t.Fatalf("edited cassette replayed: %d\n%s", code, errOut)
	}
	out, errOut, code := gogol(t, dir, "cassette", "rehash", cas)
	if code != 0 || !strings.Contains(out, "changed attempts/plan.1/stdout.log") || !strings.Contains(out, "marked as edited by hand") {
		t.Fatalf("rehash: %d\n%s\n%s", code, out, errOut)
	}
	out, errOut, code = gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Replay: the cassette was edited by hand (gogol cassette rehash); its recorded facts were not updated by gogol") {
		t.Fatalf("replay of the re-hashed cassette: %d\n%s\n%s", code, out, errOut)
	}

	manifest := func() string {
		b, _ := os.ReadFile(filepath.Join(cas, "cassette.json"))
		return string(b)
	}
	for _, tc := range []struct {
		name  string
		plant func()
		undo  func()
		want  string
	}{
		{"link", func() { os.Symlink("/etc/passwd", filepath.Join(cas, "blobs", "link")) }, func() { os.Remove(filepath.Join(cas, "blobs", "link")) }, "symbolic link"},
		{"stray", func() { os.WriteFile(filepath.Join(cas, "notes.txt"), nil, 0o644) }, func() { os.Remove(filepath.Join(cas, "notes.txt")) }, "outside the cassette layout"},
		{"blob", func() {
			os.MkdirAll(filepath.Join(cas, "blobs"), 0o755)
			os.WriteFile(filepath.Join(cas, "blobs", strings.Repeat("a", 64)), []byte("x"), 0o644)
		}, func() { os.Remove(filepath.Join(cas, "blobs", strings.Repeat("a", 64))) }, "a blob is named by its content"},
	} {
		before := manifest()
		tc.plant()
		_, errOut, code := gogol(t, dir, "cassette", "rehash", cas)
		if code != 2 || !strings.Contains(errOut, tc.want) || manifest() != before {
			t.Errorf("%s: %d\n%s", tc.name, code, errOut)
		}
		tc.undo()
	}
}

// injectProject is replayProject with examples/replay-retry.yaml committed:
// replay.yaml with max_attempts 3 and a retry_delay of 1m on plan and build,
// so that counted faults can be retried (a replay does not sleep the delay).
func injectProject(t *testing.T) (dir, state string, noAgent func()) {
	t.Helper()
	dir, state, noAgent = replayProject(t)
	wf := fileText(t, filepath.Join(dir, "examples", "replay.yaml"))
	for _, id := range []string{"plan", "build"} {
		wf = strings.Replace(wf, "  - id: "+id+"\n    executor: agent\n", "  - id: "+id+"\n    executor: agent\n    max_attempts: 3\n    retry_delay: 1m\n", 1)
	}
	if !strings.Contains(wf, "max_attempts: 3") {
		t.Fatal("replay-retry.yaml was not made")
	}
	os.WriteFile(filepath.Join(dir, "examples", "replay-retry.yaml"), []byte(wf), 0o644)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "retry")
	return dir, state, noAgent
}

// injectAndReplay injects into cas and replays the result with no agent.
func injectAndReplay(t *testing.T, dir, state, cas string, inject ...string) (out string, code int, id string) {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "injected")
	args := append([]string{"cassette", "inject", cas, dst}, inject...)
	iout, ierr, icode := gogol(t, dir, args...)
	if icode != 0 {
		t.Fatalf("inject %v: %d\n%s\n%s", inject, icode, iout, ierr)
	}
	out, errOut, code := gogol(t, dir, "run", "--replay", dst, "--state-dir", state)
	return iout + out + errOut, code, runID(t, out)
}

// attempt is the stored attempt n of a task of run id.
func attempt(t *testing.T, state, id, task string, n int) runmodel.AttemptRecord {
	t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	atts, err := s.Attempts(context.Background(), id, task)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range atts {
		if a.N == n {
			return a
		}
	}
	t.Fatalf("run %s has no attempt %d of %s (%d attempts)", id, n, task, len(atts))
	return runmodel.AttemptRecord{}
}

func wantAttempt(t *testing.T, a runmodel.AttemptRecord, outcome, class, errPart string) {
	t.Helper()
	if string(a.Outcome) != outcome || string(a.ErrorClass) != class || !strings.Contains(a.Error, errPart) {
		t.Errorf("%s attempt %d: outcome %s class %q error %q; want %s %q containing %q", a.TaskID, a.N, a.Outcome, a.ErrorClass, a.Error, outcome, class, errPart)
	}
}

func mustContain(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("%s lacks %q:\n%s", what, p, text)
		}
	}
}

// A rate-limit fault before the recorded attempt: the wait is
// recorded but not slept, the waited attempt uses no attempt of
// max_attempts 1, the next attempt rolls back and is served from the
// recording, and its changed earlier-attempts block is expected drift.
func TestInjectRateLimitInsert(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	noAgent()
	start := time.Now()
	out, code, id := injectAndReplay(t, dir, state, cas, "--at", "build:2", "--insert", "--fault", "rate-limit", "--resets-in", "40m")
	if code != 0 {
		t.Fatalf("replay: %d\n%s", code, out)
	}
	if time.Since(start) > 2*time.Minute {
		t.Fatal("the replay slept the wait")
	}
	mustContain(t, "replay output", out,
		"Injected rate-limit at build attempt 2 (insert)",
		"Replay: injected fault: rate-limit at build attempt 2 (insert, resets in 40m0s",
		"Replay: expected prompt drift after the injected fault: task build attempt 3",
		"match the recording")
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	mustContain(t, "status", st, "build  succeeded  2 +1 waited")
	logs, _, _ := gogol(t, dir, "logs", id, "build", "--attempt", "2", "--state-dir", state)
	mustContain(t, "logs of attempt 2", logs, "# session: injected-build-2", "# rate limited: resets", "waited until",
		"# rollback: attempt 1 rolled back to the task start")
	logs, _, _ = gogol(t, dir, "logs", id, "build", "--attempt", "3", "--state-dir", state)
	mustContain(t, "logs of attempt 3", logs, "# rollback: attempt 2 rolled back to the task start")
	notes := fileText(t, filepath.Join(state, "runs", id, "artifacts", "build", "3", "notes.txt"))
	mustContain(t, "notes of attempt 3", notes, "served anyway (expected after the fault injected into the cassette before this attempt)")
	s, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	evs, err := s.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	expected := false
	for _, e := range evs {
		expected = expected || e.TaskID == "build" && strings.Contains(e.Payload, `"replay_prompt_drift":{`) && strings.Contains(e.Payload, `"expected":true`)
	}
	if !expected {
		t.Error("no completion event of build carries replay_prompt_drift marked expected")
	}
}

// A reset beyond max_rate_limit_wait (6h by default) ends the
// task: with --replace, build fails at once, show is blocked, and neither
// they nor the final status are compared.
func TestInjectRateLimitBeyondCap(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	noAgent()
	dst := filepath.Join(t.TempDir(), "refused")
	if _, errOut, code := gogol(t, dir, "cassette", "inject", cas, dst, "--at", "build:2", "--insert", "--fault", "rate-limit", "--resets-in", "8h"); code != 2 ||
		!strings.Contains(errOut, "exceeds max_rate_limit_wait 6h0m0s") || !strings.Contains(errOut, "use --replace") {
		t.Fatalf("insert beyond the cap: %d\n%s", code, errOut)
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("a refused injection wrote its target")
	}
	out, code, id := injectAndReplay(t, dir, state, cas, "--at", "build:2", "--replace", "--fault", "rate-limit", "--resets-in", "8h")
	if code != 0 {
		t.Fatalf("replay: %d\n%s", code, out)
	}
	mustContain(t, "replay output", out, "The fault ends task build",
		"Replay: the injected fault at build attempt 2 ends the task; its later attempts, the facts of the tasks after it and the final status are not compared, only the task states it predicts",
		"match the recording")
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	mustContain(t, "status", st, "Status:   failed", "rate_limited", "show   blocked")
}

// Counted retries: a 429 without a reset and a 529 are retried
// like transient failures, a stall as stalled; each uses an attempt of
// max_attempts 3, and the recorded attempts follow under new numbers.
func TestInjectCountedRetries(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := injectProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay-retry.yaml", 0)
	noAgent()

	out, code, id := injectAndReplay(t, dir, state, cas, "--at", "build:2", "--insert", "--fault", "rate-limit-no-reset")
	if code != 0 {
		t.Fatalf("no-reset: %d\n%s", code, out)
	}
	wantAttempt(t, attempt(t, state, id, "build", 2), "failed", "rate_limited", "429")
	if a := attempt(t, state, id, "build", 2); a.WaitUntil != nil {
		t.Errorf("a 429 without a reset waited until %v", a.WaitUntil)
	}
	wantAttempt(t, attempt(t, state, id, "build", 3), "succeeded", "", "")

	out, code, id = injectAndReplay(t, dir, state, cas, "--at", "plan:1", "--insert", "--fault", "overloaded")
	if code != 0 {
		t.Fatalf("overloaded: %d\n%s", code, out)
	}
	wantAttempt(t, attempt(t, state, id, "plan", 1), "failed", "transient", "529")
	wantAttempt(t, attempt(t, state, id, "plan", 2), "succeeded", "", "")

	// A stall in iteration 1: the recorded attempt 1 starts with a rollback
	// from the stall (its trees are not compared), attempt 3 with one from
	// attempt 2.
	out, code, id = injectAndReplay(t, dir, state, cas, "--at", "build:1", "--insert", "--fault", "stall")
	if code != 0 {
		t.Fatalf("stall: %d\n%s", code, out)
	}
	wantAttempt(t, attempt(t, state, id, "build", 1), "timeout", "stalled", "stopped as stalled (stall_timeout 5m0s)")
	logs, _, _ := gogol(t, dir, "logs", id, "build", "--attempt", "2", "--state-dir", state)
	mustContain(t, "logs (after the stall)", logs, "# rollback: attempt 1 rolled back to the task start")
	wantAttempt(t, attempt(t, state, id, "build", 3), "succeeded", "", "")
}

// Faults that end the task, and one that does not.
func TestInjectTerminalFaults(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	noAgent()

	out, code, id := injectAndReplay(t, dir, state, cas, "--at", "build:2", "--replace", "--fault", "cut")
	if code != 0 {
		t.Fatalf("cut: %d\n%s", code, out)
	}
	wantAttempt(t, attempt(t, state, id, "build", 2), "failed", "unknown", "the stream ended without a type=result line (exit status 1)")
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	mustContain(t, "status (cut)", st, "show   blocked")

	out, code, id = injectAndReplay(t, dir, state, cas, "--at", "plan:1", "--replace", "--fault", "cut", "--exit", "0")
	if code != 0 {
		t.Fatalf("cut exit 0: %d\n%s", code, out)
	}
	mustContain(t, "replay output (cut exit 0)", out, "cut at plan attempt 1 (replace, exit 0",
		"the injected fault at plan attempt 1 ends the task")
	wantAttempt(t, attempt(t, state, id, "plan", 1), "failed", "unknown", "unusable reply")

	out, code, id = injectAndReplay(t, dir, state, cas, "--at", "plan:1", "--replace", "--fault", "bad-line")
	if code != 0 {
		t.Fatalf("bad-line: %d\n%s", code, out)
	}
	notes := fileText(t, filepath.Join(state, "runs", id, "artifacts", "plan", "1", "notes.txt"))
	mustContain(t, "notes (bad-line)", notes, "1 non-JSON line(s) in the reply were skipped")
	st, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	mustContain(t, "status (bad-line)", st, "Status:   succeeded")

	out, code, id = injectAndReplay(t, dir, state, cas, "--at", "build:2", "--replace", "--fault", "no-verdict")
	if code != 0 {
		t.Fatalf("no-verdict: %d\n%s", code, out)
	}
	st, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	mustContain(t, "status (no-verdict)", st, "needs_human")
}

// Formats, and the injection named in the replay output.
func TestInjectFormats(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	noAgent()
	if m := fileText(t, filepath.Join(cas, "cassette.json")); !strings.Contains(m, `"format": 1`) || strings.Contains(m, "injections") {
		t.Fatalf("export manifest:\n%s", m)
	}
	dst := filepath.Join(t.TempDir(), "injected")
	if out, errOut, code := gogol(t, dir, "cassette", "inject", cas, dst, "--at", "plan:1", "--insert", "--fault", "stall"); code != 2 ||
		!strings.Contains(errOut, "max_attempts 1") {
		// plan has max_attempts 1: a counted stall ends it, so insert is refused.
		t.Fatalf("stall insert with max_attempts 1: %d\n%s\n%s", code, out, errOut)
	}
	dst = filepath.Join(t.TempDir(), "stall")
	if _, errOut, code := gogol(t, dir, "cassette", "inject", cas, dst, "--at", "plan:1", "--replace", "--fault", "stall"); code != 0 {
		t.Fatalf("inject: %s", errOut)
	}
	if m := fileText(t, filepath.Join(dst, "cassette.json")); !strings.Contains(m, `"format": 2`) || !strings.Contains(m, `"injections"`) {
		t.Fatalf("injected manifest:\n%s", m)
	}
	out, code, _ := injectAndReplay(t, dir, state, cas, "--at", "plan:1", "--replace", "--fault", "stall")
	if code != 0 {
		t.Fatalf("stall replace: %d\n%s", code, out)
	}
	mustContain(t, "replay output", out, "Replay: injected fault: stall at plan attempt 1 (replace")
}

// A cleanup task (trigger_rule all_done) after a fault
// that ends the task it depends on starts, and the replay checks that it
// does: blocked, it would be a difference.
func TestInjectCleanupAfterTerminalFault(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	wf := fileText(t, filepath.Join(dir, "examples", "replay.yaml"))
	wf = strings.Replace(wf, "  - id: show\n    executor: shell\n    depends_on: [build]\n", "  - id: show\n    executor: shell\n    depends_on: [build]\n    trigger_rule: all_done\n", 1)
	if !strings.Contains(wf, "trigger_rule: all_done") {
		t.Fatal("replay-cleanup.yaml was not made")
	}
	os.WriteFile(filepath.Join(dir, "examples", "replay-cleanup.yaml"), []byte(wf), 0o644)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "cleanup")
	_, cas := recordAndExport(t, dir, state, "examples/replay-cleanup.yaml", 0)
	noAgent()
	if m := fileText(t, filepath.Join(cas, "cassette.json")); strings.Contains(m, "rate_limit_waited") {
		t.Fatalf("a run without rate limits exported rate_limit_waited:\n%s", m)
	}
	out, code, id := injectAndReplay(t, dir, state, cas, "--at", "build:2", "--replace", "--fault", "cut")
	if code != 0 {
		t.Fatalf("replay: %d\n%s", code, out)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	mustContain(t, "status", st, "build  failed", "show   ")
	if strings.Contains(st, "show   blocked") {
		t.Errorf("the all_done task was blocked:\n%s", st)
	}
	if a := attempt(t, state, id, "show", 1); a.Outcome == "" {
		t.Errorf("show did not run: %+v", a)
	}
}
