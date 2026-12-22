//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/procrun"
)

// GOGOL_IDEMPOTENCY_KEY through the binary: every program
// started for a task sees the task's key, and only that.

// keyLines reads a file of "<label> <key>" lines into label -> keys.
func keyLines(t *testing.T, path string) map[string][]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		i := strings.LastIndexByte(l, ' ')
		if i < 0 {
			t.Fatalf("bad line %q in %s", l, path)
		}
		out[l[:i]] = append(out[l[:i]], l[i+1:])
	}
	return out
}

// gitProject is a committed repository, for runs in a worktree.
func gitProject(t *testing.T) string {
	t.Helper()
	isolateGit(t)
	setenv(t, "HOME", t.TempDir())
	dir := realDir(t)
	os.WriteFile(filepath.Join(dir, "README"), []byte("demo\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("wf.yaml\n"), 0o644)
	git(t, dir, "init", "-q", "-b", "main")
	opCommit(t, dir, "init")
	return dir
}

// A retried task, its check, a loop's iterations and verify's re-run of
// the check all see the task's own key; another task sees another.
func TestIdempotencyKeyAcrossAttemptsChecksAndVerify(t *testing.T) {
	t.Parallel()
	dir, state, ext := gitProject(t), realDir(t), realDir(t)
	keys := filepath.Join(ext, "keys")
	wf := writeWF(t, dir, `version: v1
name: keys
execution: {worktree: true}
tasks:
  - id: flaky
    executor: shell
    max_attempts: 2
    command: 'echo "flaky-cmd-$GOGOL_ATTEMPT $GOGOL_IDEMPOTENCY_KEY" >> `+keys+`; test "$GOGOL_ATTEMPT" -ge 2'
    checks:
      - {name: k, command: 'echo "flaky-check $GOGOL_IDEMPOTENCY_KEY" >> `+keys+`'}
  - id: loop
    executor: shell
    max_iterations: 2
    command: 'echo "loop-$GOGOL_ITERATION $GOGOL_IDEMPOTENCY_KEY" >> `+keys+`'
    checks:
      - {name: second, command: 'test "$GOGOL_ITERATION" -ge 2'}
`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	flaky, loop := procrun.IdempotencyKey(id, "flaky"), procrun.IdempotencyKey(id, "loop")
	if flaky == loop {
		t.Fatal("two tasks share a key")
	}
	got := keyLines(t, keys)
	for label, want := range map[string]string{"flaky-cmd-1": flaky, "flaky-cmd-2": flaky, "flaky-check": flaky, "loop-1": loop, "loop-2": loop} {
		if len(got[label]) != 1 || got[label][0] != want {
			t.Errorf("%s saw %q, want [%q]", label, got[label], want)
		}
	}

	out, errOut, code = gogol(t, dir, "verify", id, "--workflow", wf, "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "verify: verified") {
		t.Fatalf("verify: %d\n%s\n%s", code, out, errOut)
	}
	if again := keyLines(t, keys)["flaky-check"]; len(again) != 2 || again[1] != flaky {
		t.Errorf("verify's re-run of the check saw %q, want a second %q", again, flaky)
	}
}

// An interrupted task, its done_if probe on resume and its retry by the
// operator see the key of the interrupted attempt.
func TestIdempotencyKeyAfterInterruption(t *testing.T) {
	t.Parallel()
	dir, state, ext := realDir(t), realDir(t), realDir(t)
	keys := filepath.Join(ext, "keys")
	os.WriteFile(filepath.Join(ext, "go"), nil, 0o644) // announce does not wait
	wf := `version: v1
name: release
tasks:
  - id: publish
    executor: shell
    command: 'echo "cmd-$GOGOL_ATTEMPT $GOGOL_IDEMPOTENCY_KEY" >> ` + keys + `; [ -f ` + ext + `/count ] && exit 0; echo ran > ` + ext + `/count; echo $$ > ` + ext + `/pid; touch ` + ext + `/started; exec sleep 60'
    done_if: {command: 'echo "probe $GOGOL_IDEMPOTENCY_KEY" >> ` + keys + `; exit 1'}
`
	if err := os.WriteFile(filepath.Join(dir, "wf.yaml"), []byte(wf), 0o644); err != nil {
		t.Fatal(err)
	}
	id := killedRun(t, dir, state, ext, "wf.yaml")

	// The probe answers "not done": the task waits for the operator.
	out, errOut, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
	if code == 0 {
		t.Fatalf("resume after a probe that said not done ended with 0:\n%s\n%s", out, errOut)
	}
	out, errOut, code = gogol(t, dir, "resume", id, "--retry", "publish", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume --retry: %d\n%s\n%s", code, out, errOut)
	}
	want := procrun.IdempotencyKey(id, "publish")
	got := keyLines(t, keys)
	for _, label := range []string{"cmd-1", "probe", "cmd-2"} {
		if len(got[label]) != 1 || got[label][0] != want {
			t.Errorf("%s saw %q, want [%q]", label, got[label], want)
		}
	}
}

// An agent attempt and its reviewer see the task's key.
func TestIdempotencyKeyOfAgentAndReviewer(t *testing.T) {
	t.Parallel()
	dir, wf, state, _ := reviewProject(t, true)
	keys := filepath.Join(t.TempDir(), "keys")
	setenv(t, "FAKE_KEYS", keys)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	want := procrun.IdempotencyKey(runID(t, out), "implement")
	got := keyLines(t, keys)
	for _, label := range []string{"agent implement", "reviewer implement"} {
		if len(got[label]) != 1 || got[label][0] != want {
			t.Errorf("%s saw %q, want [%q]", label, got[label], want)
		}
	}
}

// A replay is a run of its own: its tasks see keys of the replay's id.
func TestIdempotencyKeyOfReplay(t *testing.T) {
	t.Parallel()
	dir := gitProject(t)
	state, ext := realDir(t), realDir(t)
	keys := filepath.Join(ext, "keys")
	writeWF(t, dir, `version: v1
name: keys
execution: {worktree: true}
tasks:
  - {id: show, executor: shell, command: 'echo "show $GOGOL_IDEMPOTENCY_KEY" >> `+keys+`'}
`)
	src, cas := recordAndExport(t, dir, state, "wf.yaml", 0)
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
	replay := runID(t, out)
	got := keyLines(t, keys)["show"]
	want := []string{procrun.IdempotencyKey(src, "show"), procrun.IdempotencyKey(replay, "show")}
	if want[0] == want[1] || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("show saw %q, want %q", got, want)
	}
}

// The name is reserved: an env allowlist cannot list it.
func TestIdempotencyKeyReserved(t *testing.T) {
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: g\ntasks:\n  - {id: a, executor: shell, command: ls, env: [PATH, GOGOL_IDEMPOTENCY_KEY]}\n")
	_, errOut, code := inproc(t, "validate", wf)
	if code == 0 || !strings.Contains(errOut, "GOGOL_IDEMPOTENCY_KEY") || !strings.Contains(errOut, "reserved") {
		t.Errorf("validate: %d %s", code, errOut)
	}
}

// A lane task's checks, in its lane, on the merge's candidate and in a
// gated landing, see the task's key.
func TestIdempotencyKeyInLaneAndGatedLanding(t *testing.T) {
	t.Parallel()
	dir, _, state := laneProject(t)
	keys := filepath.Join(t.TempDir(), "keys")
	wf := writeWF(t, dir, `
version: v1
name: lanes
execution: {worktree: true, max_parallel: 2}
tasks:
  - id: impl
    executor: agent
    runner: fake
    prompt: prompts/do.md
    writes: [a.go]
    isolation: worktree
    checks:
      - name: key
        command: 'case $PWD in *candidate*) w=candidate;; *) w=other;; esac; echo "$w $GOGOL_IDEMPOTENCY_KEY" >> `+keys+`'
`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	want := procrun.IdempotencyKey(id, "impl")
	got := keyLines(t, keys)
	if len(got["candidate"]) == 0 || len(got["other"]) == 0 {
		t.Fatalf("the check did not run both in the lane and on the candidate: %q", got)
	}
	before := len(got["candidate"]) + len(got["other"])
	if l, errOut, code := gogol(t, dir, "land", id, "--squash", "--workflow", wf, "--no-sandbox", "--state-dir", state); code != 0 {
		t.Fatalf("land --squash: %d\n%s\n%s", code, l, errOut)
	}
	got = keyLines(t, keys)
	if after := len(got["candidate"]) + len(got["other"]); after <= before {
		t.Errorf("the gate did not re-run the check: %d lines before, %d after", before, after)
	}
	for w, ks := range got {
		for _, k := range ks {
			if k != want {
				t.Errorf("%s saw %q, want %q", w, k, want)
			}
		}
	}
}

// A notification is not a program of its task: neither one about a task
// nor one about the run gets a key, not even one inherited by gogol, while
// the task itself gets its own.
func TestNoIdempotencyKeyInNotifications(t *testing.T) {
	t.Parallel()
	dir, state := realDir(t), realDir(t)
	keys := filepath.Join(realDir(t), "keys")
	setenv(t, "GOGOL_IDEMPOTENCY_KEY", "outer")
	wf := writeWF(t, dir, `version: v1
name: notified
execution:
  notify:
    command: 'echo "notify-$GOGOL_SUBJECT ${GOGOL_IDEMPOTENCY_KEY:-none}" >> `+keys+`'
    on: [task.succeeded, run.succeeded]
tasks:
  - {id: build, executor: shell, command: 'echo "task $GOGOL_IDEMPOTENCY_KEY" >> `+keys+`'}
`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	got := keyLines(t, keys)
	want := map[string]string{"task": procrun.IdempotencyKey(runID(t, out), "build"), "notify-task": "none", "notify-run": "none"}
	for label, w := range want {
		if len(got[label]) != 1 || got[label][0] != w {
			t.Errorf("%s saw %q, want [%q]", label, got[label], w)
		}
	}
}
