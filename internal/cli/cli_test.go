//go:build unix

package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/cli"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gogol-bin")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "gogol")
	// The default state directory is under XDG_STATE_HOME: keep it out of
	// the real home directory.
	os.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state-home"))
	os.Unsetenv("GOGOL_STATE_DIR")
	// Git without the developer's configuration and without an identity
	// from the environment, once for the package rather than with t.Setenv
	// in each test, so that tests can run in parallel.
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
		os.Unsetenv(k)
	}
	if out, err := exec.Command("go", "build", "-o", binary, "github.com/gogol-ai/gogol/cmd/gogol").CombinedOutput(); err != nil {
		panic("build failed: " + string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// testEnv holds, by test name, the variables setenv gave each test for the
// processes it starts. Tests set them here rather than with t.Setenv, which
// changes the environment of the whole test process and so keeps a test
// from running in parallel.
var testEnv = struct {
	sync.Mutex
	vars map[string][]string // test name -> KEY=VALUE, in the order set
}{vars: map[string][]string{}}

// setenv sets key to value in the environment of the processes t starts with
// command, and of its subtests' processes, until t ends. The test process's
// own environment does not change: inproc copies these variables into it.
func setenv(t testing.TB, key, value string) {
	t.Helper()
	name := t.Name()
	testEnv.Lock()
	defer testEnv.Unlock()
	if _, ok := testEnv.vars[name]; !ok {
		t.Cleanup(func() {
			testEnv.Lock()
			defer testEnv.Unlock()
			delete(testEnv.vars, name)
		})
	}
	testEnv.vars[name] = append(testEnv.vars[name], key+"="+value)
}

// unsetenv removes key from the environment of the processes t starts from
// here on, as setenv would set it.
func unsetenv(t testing.TB, key string) {
	t.Helper()
	setenv(t, key, "")
	testEnv.Lock()
	defer testEnv.Unlock()
	vars := testEnv.vars[t.Name()]
	vars[len(vars)-1] = key // no "=": unset
}

// getenv returns key as the processes t starts see it.
func getenv(t testing.TB, key string) string {
	v, _ := lookupVar(childEnv(t), key)
	return v
}

// lookPath is exec.LookPath on the PATH the processes t starts see.
func lookPath(t testing.TB, name string) (string, error) {
	for _, d := range filepath.SplitList(getenv(t, "PATH")) {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

func lookupVar(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if env[i] == key {
			return "", false
		}
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// setVars returns, in the order set, what setenv gave t and the tests it
// runs within.
func setVars(t testing.TB) []string {
	testEnv.Lock()
	defer testEnv.Unlock()
	var vars []string
	parts := strings.Split(t.Name(), "/")
	for i := range parts {
		vars = append(vars, testEnv.vars[strings.Join(parts[:i+1], "/")]...)
	}
	return vars
}

// childEnv returns the environment for a process t starts: the test process's,
// then what setenv gave t, then extra. A later value of a key wins.
func childEnv(t testing.TB, extra ...string) []string {
	all := append(append(os.Environ(), setVars(t)...), extra...)
	// exec takes the last value of a key; a key without "=" removes it.
	var env []string
	seen := map[string]bool{}
	for i := len(all) - 1; i >= 0; i-- {
		k, _, _ := strings.Cut(all[i], "=")
		if seen[k] {
			continue
		}
		seen[k] = true
		if strings.Contains(all[i], "=") {
			env = append(env, all[i])
		}
	}
	slices.Reverse(env)
	return env
}

// command is exec.Command with the environment childEnv gives t.
func command(t testing.TB, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = childEnv(t)
	return cmd
}

// ownEnv puts what setenv gave t into the test process's environment, for
// code t runs in-process. It takes t.Setenv, so t cannot run in parallel.
func ownEnv(t testing.TB) {
	t.Helper()
	for _, kv := range setVars(t) {
		k, v, ok := strings.Cut(kv, "=")
		t.Setenv(k, v)
		if !ok {
			os.Unsetenv(k)
		}
	}
}

// inproc runs the CLI in-process, after ownEnv.
func inproc(t testing.TB, args ...string) (string, string, int) {
	t.Helper()
	ownEnv(t)
	var out, errb bytes.Buffer
	code := cli.Run(context.Background(), args, &out, &errb)
	return out.String(), errb.String(), code
}

// gogol runs the built binary and waits for it.
func gogol(t *testing.T, dir string, args ...string) (string, string, int) {
	t.Helper()
	cmd := command(t, binary, args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

func writeWF(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "wf.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// waitFile waits until path is there. The deadline only ends a test that
// hangs: a command with several children before it can take well over ten
// seconds on a loaded machine.
func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHelpVersionUsage(t *testing.T) {
	if out, _, code := inproc(t, "--version"); code != 0 || !strings.Contains(out, cli.Version) {
		t.Errorf("--version: %q %d", out, code)
	}
	if out, _, code := inproc(t, "--help"); code != 0 || !strings.Contains(out, "gogol run") {
		t.Errorf("--help: %q %d", out, code)
	}
	if _, errOut, code := inproc(t); code != 2 || !strings.Contains(errOut, "Usage") {
		t.Errorf("no args: %q %d", errOut, code)
	}
	if _, errOut, code := inproc(t, "frobnicate"); code != 2 || !strings.Contains(errOut, "unknown command") {
		t.Errorf("unknown: %q %d", errOut, code)
	}
	if _, _, code := inproc(t, "run"); code != 2 {
		t.Errorf("run without file: %d", code)
	}
}

func TestValidate(t *testing.T) {
	dir := t.TempDir()
	good := writeWF(t, dir, "version: v1\nname: g\ntasks:\n  - {id: a, executor: shell, command: ls}\n")
	if out, _, code := inproc(t, "validate", good); code != 0 || !strings.Contains(out, "valid") {
		t.Errorf("good: %q %d", out, code)
	}
	bad := writeWF(t, dir, "version: v1\nname: g\ntasks:\n  - {id: a, executor: shell, command: ls, depends_on: [a]}\n")
	if _, errOut, code := inproc(t, "validate", bad); code != 2 || !strings.Contains(errOut, "depends on itself") {
		t.Errorf("bad: %q %d", errOut, code)
	}
	if _, _, code := inproc(t, "validate", filepath.Join(dir, "missing.yaml")); code != 2 {
		t.Errorf("missing file: %d", code)
	}
}

func TestInvalidWorkflowCreatesNoRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bad := writeWF(t, dir, "version: v1\nname: g\ntasks:\n  - {id: a, executor: shell, command: ls, depends_on: [zz]}\n")
	state := filepath.Join(dir, "state")
	_, _, code := gogol(t, dir, "run", bad, "--state-dir", state)
	if code != 2 {
		t.Errorf("exit = %d, want 2", code)
	}
	if _, err := os.Stat(state); err == nil {
		t.Error("state directory created for an invalid workflow")
	}
}

func TestRunStatusListLogs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: demo
execution: {max_parallel: 2}
tasks:
  - {id: ok, executor: shell, command: "echo hello-out; echo hello-err >&2"}
  - {id: bad, executor: shell, command: "echo broke >&2; exit 7"}
  - {id: child, executor: shell, depends_on: [bad], command: "echo never"}
`)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n%s", code, out)
	}
	for _, want := range []string{"failed", "exit code 7", "blocked by bad (failed)", "succeeded"} {
		if !strings.Contains(out, want) {
			t.Errorf("run output lacks %q:\n%s", want, out)
		}
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]

	st, _, code := gogol(t, dir, "status", id, "--state-dir", state)
	if code != 0 || !strings.Contains(st, "blocked") {
		t.Errorf("status: %d\n%s", code, st)
	}
	ls, _, code := gogol(t, dir, "list", "--state-dir", state)
	if code != 0 || !strings.Contains(ls, id) {
		t.Errorf("list: %d\n%s", code, ls)
	}
	lg, _, code := gogol(t, dir, "logs", id, "ok", "--state-dir", state)
	if code != 0 || !strings.Contains(lg, "hello-out") || !strings.Contains(lg, "hello-err") {
		t.Errorf("logs: %d\n%s", code, lg)
	}
	// Flags may follow positional arguments.
	if _, _, code := gogol(t, dir, "logs", id, "bad", "--state-dir", state, "--attempt", "1"); code != 0 {
		t.Errorf("logs --attempt: %d", code)
	}
	if _, errOut, code := gogol(t, dir, "logs", id, "child", "--state-dir", state); code != 1 || !strings.Contains(errOut, "no attempts") {
		t.Errorf("logs of unrun task: %d %q", code, errOut)
	}
	if _, _, code := gogol(t, dir, "status", "nope", "--state-dir", state); code != 1 {
		t.Errorf("status of unknown run: %d", code)
	}
	if _, errOut, code := gogol(t, dir, "status", id, "--state-dir", filepath.Join(dir, "empty")); code != 1 || !strings.Contains(errOut, "no gogol runs recorded") {
		t.Errorf("status without state: %d %q", code, errOut)
	}
}

// startSlow starts a workflow whose task "slow" blocks until killed.
// The command records its pid and, on its second execution, returns at once.
func startSlow(t *testing.T, dir, state string, safe bool) (cmd *exec.Cmd, runID, pidFile, startedFile string) {
	t.Helper()
	pidFile = filepath.Join(dir, "slow.pid")
	startedFile = filepath.Join(dir, "slow.started")
	marker := filepath.Join(dir, "slow.marker")
	wf := writeWF(t, dir, `
version: v1
name: slow
tasks:
  - {id: first, executor: shell, command: "echo first-done"}
  - id: slow
    executor: shell
    depends_on: [first]
    max_attempts: 2
    retry_safe: `+strconv.FormatBool(safe)+`
    command: |
      if [ -f `+marker+` ]; then echo recovered; exit 0; fi
      touch `+marker+`
      echo $$ > `+pidFile+`
      touch `+startedFile+`
      exec sleep 60
  - {id: last, executor: shell, depends_on: [slow], command: "echo last-done"}
`)
	cmd = command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	runID = regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(line)[1]
	waitFile(t, startedFile)
	t.Cleanup(func() { // never leave the orphaned sleep behind
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		_ = cmd.Process.Kill()
	})
	return
}

func TestKillAndResume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	cmd, id, pidFile, _ := startSlow(t, dir, state, false)

	// A second orchestrator must be refused while the first is alive.
	_, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state)
	if code != 1 || !strings.Contains(errOut, "another process") {
		t.Fatalf("concurrent resume: %d %q", code, errOut)
	}

	// Simulate a crash.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "no orchestrator") {
		t.Errorf("status should flag a missing orchestrator:\n%s", st)
	}

	// The task's process outlived the orchestrator: resume must refuse.
	_, errOut, code = gogol(t, dir, "resume", id, "--state-dir", state)
	if code != 1 || !strings.Contains(errOut, "still running") || !strings.Contains(errOut, "--kill-orphans") {
		t.Fatalf("resume over live orphan: %d %q", code, errOut)
	}
	if b, _ := os.ReadFile(pidFile); len(b) > 0 {
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if syscall.Kill(pid, 0) != nil {
			t.Fatal("orphan was killed without --kill-orphans")
		}
	}

	// With --kill-orphans the orphan is stopped and the task is classified as
	// interrupted; it is NOT rerun.
	out, _, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "Operator decision required") || !strings.Contains(out, "interrupted") {
		t.Fatalf("resume: %d\n%s", code, out)
	}
	if !regexp.MustCompile(`first\s+succeeded\s+1/1`).MatchString(out) || !regexp.MustCompile(`slow\s+interrupted\s+1/2`).MatchString(out) {
		t.Errorf("unexpected task table:\n%s", out)
	}

	// The operator decides to retry; completed tasks are not repeated.
	out, _, code = gogol(t, dir, "resume", id, "--retry", "slow", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume --retry: %d\n%s", code, out)
	}
	if !regexp.MustCompile(`first\s+succeeded\s+1/1`).MatchString(out) || !regexp.MustCompile(`slow\s+succeeded\s+2/2`).MatchString(out) ||
		!regexp.MustCompile(`last\s+succeeded\s+1/1`).MatchString(out) {
		t.Errorf("unexpected task table:\n%s", out)
	}
	lg, _, _ := gogol(t, dir, "logs", id, "slow", "--state-dir", state)
	if !strings.Contains(lg, "recovered") {
		t.Errorf("logs of attempt 2:\n%s", lg)
	}
	lg, _, _ = gogol(t, dir, "logs", id, "slow", "--attempt", "1", "--state-dir", state)
	if !strings.Contains(lg, "unknown") {
		t.Errorf("attempt 1 should be recorded as unknown:\n%s", lg)
	}
}

func TestResumeRetrySafeNeedsNoDecision(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	cmd, id, _, _ := startSlow(t, dir, state, true)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	out, _, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "succeeded") {
		t.Fatalf("resume: %d\n%s", code, out)
	}
}

// SIGHUP (the terminal closed) cancels the run like SIGINT instead of
// killing gogol and leaving its tasks behind.
func TestSIGHUPCancelsRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	cmd, id, _, _ := startSlow(t, dir, state, false)
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Error("expected non-zero exit after SIGHUP")
	} else if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() < 0 {
		t.Errorf("gogol was killed by the signal instead of cancelling: %v", err)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !regexp.MustCompile(`Status:\s+cancelled`).MatchString(st) {
		t.Errorf("status after SIGHUP:\n%s", st)
	}
}

// A second SIGINT ends gogol at once, even while a task ignores
// SIGTERM under a long kill_grace.
func TestSecondSIGINTQuitsAtOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	wf := writeWF(t, dir, `
version: v1
name: stubborn
tasks:
  - id: stubborn
    executor: shell
    kill_grace: 10m
    command: "trap '' TERM; echo $$ > `+started+`; while :; do sleep 1; done"
`)
	cmd := command(t, binary, "run", wf, "--state-dir", filepath.Join(dir, "state"))
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, started)
	time.Sleep(50 * time.Millisecond) // let the pid be written
	b, _ := os.ReadFile(started)
	pgid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("task pid: %q", b)
	}
	// The task is left behind on purpose; never leave it running.
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("expected non-zero exit")
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("gogol still running 10s after a second SIGINT")
	}
}

func TestSIGINTCancelsRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	cmd, id, pidFile, _ := startSlow(t, dir, state, false)
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Error("expected non-zero exit after SIGINT")
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !regexp.MustCompile(`Status:\s+cancelled`).MatchString(st) || !regexp.MustCompile(`slow\s+cancelled`).MatchString(st) ||
		!regexp.MustCompile(`last\s+cancelled`).MatchString(st) {
		t.Errorf("status after SIGINT:\n%s", st)
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if err := syscall.Kill(pid, 0); err == nil {
		t.Error("task process survived cancellation")
	}
	// A cancelled run can be continued: its cancelled tasks run again (the
	// slow task now finds its marker and finishes at once).
	out, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state)
	if code != 0 || !regexp.MustCompile(`Status:\s+succeeded`).MatchString(out) {
		t.Errorf("resume of the cancelled run: %d\n%s\n%s", code, out, errOut)
	}
}

func TestRunIdentityVisibleToTask(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: ident
tasks:
  - id: t
    executor: shell
    max_attempts: 2
    retry_delay: 1ms
    command: 'echo "id=$GOGOL_RUN_ID/$GOGOL_TASK_ID/$GOGOL_ATTEMPT"; [ "$GOGOL_ATTEMPT" = 2 ]'
`)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	lg, _, _ := gogol(t, dir, "logs", id, "t", "--attempt", "2", "--state-dir", state)
	if !strings.Contains(lg, "id="+id+"/t/2") {
		t.Errorf("attempt 2 log:\n%s", lg)
	}
}

func TestEnvAllowlistKeepsSecretsOut(t *testing.T) {
	t.Parallel()
	setenv(t, "GOGOL_TEST_SECRET_TOKEN", "s3cret")
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: envs
execution: {max_parallel: 3}
tasks:
  - id: inherit
    executor: shell
    command: 'echo "tok=[$GOGOL_TEST_SECRET_TOKEN]"'
  - id: limited
    executor: shell
    env: [PATH]
    command: 'echo "tok=[$GOGOL_TEST_SECRET_TOKEN] has_path=[${PATH:+yes}]"'
  - id: clean
    executor: shell
    env: []
    command: 'echo "tok=[$GOGOL_TEST_SECRET_TOKEN] task=[$GOGOL_TASK_ID]"'
`)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	logOf := func(task string) string {
		lg, _, _ := gogol(t, dir, "logs", id, task, "--state-dir", state)
		return lg
	}
	if lg := logOf("inherit"); !strings.Contains(lg, "tok=[s3cret]") {
		t.Errorf("default must inherit:\n%s", lg)
	}
	if lg := logOf("limited"); !strings.Contains(lg, "tok=[]") || !strings.Contains(lg, "has_path=[yes]") {
		t.Errorf("allowlist with PATH:\n%s", lg)
	}
	if lg := logOf("clean"); !strings.Contains(lg, "tok=[]") || !strings.Contains(lg, "task=[clean]") {
		t.Errorf("empty allowlist:\n%s", lg)
	}
}

// After a failed run, the operator can fix the cause and run the failed task
// again; the task it blocked then runs too.
func TestResumeRetriesFailedRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	fixed := filepath.Join(dir, "fixed")
	wf := writeWF(t, dir, `
version: v1
name: fixable
tasks:
  - {id: check, executor: shell, command: "test -f `+fixed+`"}
  - {id: deploy, executor: shell, depends_on: [check], command: "echo deployed"}
`)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "--retry <task>") {
		t.Fatalf("run: %d\n%s", code, out)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if _, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state); code != 2 || !strings.Contains(errOut, "--retry") {
		t.Fatalf("resume without --retry: %d %q", code, errOut)
	}
	if err := os.WriteFile(fixed, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, code = gogol(t, dir, "resume", id, "--retry", "check", "--reason", "created the file", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(`deploy\s+succeeded`).MatchString(out) {
		t.Fatalf("resume --retry: %d\n%s", code, out)
	}
	// The operator's retry goes beyond max_attempts: shown as such, not "2/1".
	if !regexp.MustCompile(`check\s+succeeded\s+2 \(max 1\)`).MatchString(out) {
		t.Errorf("attempts column:\n%s", out)
	}
}

// Every shipped example validates.
func TestExamplesValidate(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(root, "examples", "*.yaml"))
	if len(files) == 0 {
		t.Fatal("no examples found")
	}
	for _, f := range files {
		if out, errOut, code := gogol(t, root, "validate", f); code != 0 {
			t.Errorf("%s: %d\n%s%s", filepath.Base(f), code, out, errOut)
		}
	}
}

func TestRunnersMissingWorkflowIsUsageError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, errOut, code := gogol(t, dir, "runners", "--workflow", filepath.Join(dir, "nope.yaml"))
	if code != 2 || !strings.Contains(errOut, "nope.yaml") {
		t.Fatalf("%d %q", code, errOut)
	}
}

// A gogol started with SIGHUP ignored (nohup) keeps running when it
// arrives; handling it would cancel runs that were meant to survive.
func TestIgnoredSIGHUPStaysIgnored(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	wf := writeWF(t, dir, `
version: v1
name: bg
tasks:
  - {id: a, executor: shell, command: "touch `+started+`; sleep 1; echo done"}
`)
	cmd := command(t, "/bin/sh", "-c", `trap '' HUP; exec "$0" "$@"`, binary, "run", wf, "--state-dir", filepath.Join(dir, "state"))
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, started)
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("run under nohup ended with %v:\n%s", err, out.String())
	}
	if !regexp.MustCompile(`a\s+succeeded`).MatchString(out.String()) {
		t.Errorf("output:\n%s", out.String())
	}
}

// After a second Ctrl-C killed gogol while it was cancelling, resume
// finishes the run: the tasks the first Ctrl-C cancelled run again.
func TestResumeAfterSecondSIGINT(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	started, ok := filepath.Join(dir, "started"), filepath.Join(dir, "ok")
	wf := writeWF(t, dir, `
version: v1
name: stubborn
tasks:
  - id: a
    executor: shell
    kill_grace: 10m
    command: "if [ -f `+ok+` ]; then exit 0; fi; trap '' TERM; echo $$ > `+started+`; while :; do sleep 1; done"
  - {id: b, executor: shell, depends_on: [a], command: "echo b-done"}
`)
	cmd := command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(line)[1]
	waitFile(t, started)
	time.Sleep(50 * time.Millisecond)
	b, _ := os.ReadFile(started)
	pgid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	_ = cmd.Process.Signal(syscall.SIGINT)
	time.Sleep(300 * time.Millisecond)
	_ = cmd.Process.Signal(syscall.SIGINT)
	_ = cmd.Wait()

	if err := os.WriteFile(ok, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, dir, "resume", id, "--kill-orphans", "--retry", "a", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(`b\s+succeeded`).MatchString(out) {
		t.Fatalf("resume: %d\n%s%s", code, out, errOut)
	}
}

// When the reader of gogol's output has gone (`gogol run | tee`,
// and the same Ctrl-C ended tee), cancelling still stops the tasks: the
// gogol does not die of SIGPIPE on its first write.
func TestCancelWithClosedOutputPipe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started, termed := filepath.Join(dir, "started"), filepath.Join(dir, "termed")
	wf := writeWF(t, dir, `
version: v1
name: piped
tasks:
  - {id: a, executor: shell, command: "trap 'touch `+termed+`; exit 1' TERM; touch `+started+`; while :; do sleep 0.1; done"}
`)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := command(t, binary, "run", wf, "--state-dir", filepath.Join(dir, "state"))
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitFile(t, started)
	r.Close() // the reader goes away
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("gogol ended with %v, want exit status 1 (cancelled)", err)
	}
	waitFile(t, termed)
}

// Found by review (seventh round): the default state directory was
// ./.gogol, inside the working directory that agents may write, so an
// agent could change what a resume runs.
func TestDefaultStateDirOutsideWorkDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: s\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, code := gogol(t, dir, "run", wf)
	if code != 0 {
		t.Fatalf("run: %d\n%s", code, out)
	}
	m := regexp.MustCompile(`\(state: (.+)\)`).FindStringSubmatch(out)
	if m == nil || !strings.HasPrefix(m[1], os.Getenv("XDG_STATE_HOME")+string(filepath.Separator)+"gogol"+string(filepath.Separator)) {
		t.Fatalf("state directory: %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".gogol")); err == nil {
		t.Error("state written into the working directory")
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if out, _, code := gogol(t, dir, "status", id); code != 0 || !strings.Contains(out, "succeeded") {
		t.Errorf("status from the same directory: %d\n%s", code, out)
	}
	if _, _, code := gogol(t, t.TempDir(), "status", id); code == 0 {
		t.Error("another directory found this one's state")
	}
}

// Found by review (eighth round): the state directory was named after the
// logical working directory, so the same directory reached through a
// symlink found no runs; and the inside-the-workdir warning compared paths
// as text.
func TestStateDirThroughSymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	real := filepath.Join(base, "real")
	os.Mkdir(real, 0o755)
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	wf := writeWF(t, real, "version: v1\nname: s\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	// Run through the link (a shell sets PWD to the logical path).
	cmd := command(t, binary, "run", wf)
	cmd.Dir = link
	cmd.Env = append(childEnv(t), "PWD="+link)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if out, _, code := gogol(t, real, "list"); code != 0 || !strings.Contains(out, "succeeded") {
		t.Errorf("list from the real path: %d\n%s", code, out)
	}
}

// Found by review (eighth round): the state directory, the database and
// the logs were readable by every local user, and they hold prompts,
// agent transcripts and whatever checks print.
func TestStateReadableByOwnerOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: p\ntasks:\n  - {id: a, executor: shell, command: \"echo hi\"}\n")
	st := filepath.Join(dir, "st")
	if _, errOut, code := gogol(t, dir, "run", wf, "--state-dir", st); code != 0 {
		t.Fatalf("run: %d\n%s", code, errOut)
	}
	filepath.WalkDir(st, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		fi, _ := d.Info()
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: mode %v", p, fi.Mode().Perm())
		}
		return nil
	})
}

// Found by review (ninth round): state an earlier version left stayed
// readable by others.
func TestExistingStateMadePrivate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: p\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	st := filepath.Join(dir, "st")
	if _, errOut, code := gogol(t, dir, "run", wf, "--state-dir", st); code != 0 {
		t.Fatalf("run: %d\n%s", code, errOut)
	}
	os.Chmod(st, 0o755)
	os.Chmod(filepath.Join(st, "state.db"), 0o644)
	if _, errOut, code := gogol(t, dir, "run", wf, "--state-dir", st); code != 0 {
		t.Fatalf("run: %d\n%s", code, errOut)
	}
	for _, p := range []string{st, filepath.Join(st, "state.db")} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: %v %v", p, fi.Mode().Perm(), err)
		}
	}
	// A directory gogol did not make keeps its mode.
	other := filepath.Join(dir, "other")
	os.Mkdir(other, 0o755)
	gogol(t, dir, "run", wf, "--state-dir", other)
	if fi, _ := os.Stat(other); fi.Mode().Perm() != 0o755 {
		t.Errorf("a new state directory in an existing one: mode %v", fi.Mode().Perm())
	}
}

// Found by review (tenth round): check notes were written through a
// symbolic or hard link the task put into its notes directory, so gogol
// overwrote the link's target.
func TestCheckNotesDoNotFollowLinks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sym := filepath.Join(dir, "sym-victim.txt")
	hard := filepath.Join(dir, "hard-victim.txt")
	os.WriteFile(sym, []byte("keep"), 0o600)
	os.WriteFile(hard, []byte("keep"), 0o600)
	wf := writeWF(t, dir, `
version: v1
name: links
tasks:
  - id: s
    executor: shell
    command: 'mkdir -p "$GOGOL_ARTIFACT_DIR/checks" && ln -s `+sym+` "$GOGOL_ARTIFACT_DIR/checks/attempt-1.txt"'
    checks: [{name: c, command: "echo check-output"}]
  - id: h
    executor: shell
    command: 'mkdir -p "$GOGOL_ARTIFACT_DIR/checks" && ln `+hard+` "$GOGOL_ARTIFACT_DIR/checks/attempt-1.txt"'
    checks: [{name: c, command: "echo check-output"}]
  - id: d
    executor: shell
    command: 'ln -s `+dir+` "$GOGOL_ARTIFACT_DIR/checks"'
    checks: [{name: c, command: "echo check-output"}]
`)
	if _, errOut, code := gogol(t, dir, "run", wf, "--state-dir", filepath.Join(dir, "st")); code != 0 {
		t.Fatalf("run: %d\n%s", code, errOut)
	}
	for _, p := range []string{sym, hard} {
		if b, _ := os.ReadFile(p); string(b) != "keep" {
			t.Errorf("%s overwritten: %q", p, b)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "attempt-1.txt")); err == nil {
		t.Error("notes written through a symlinked checks directory")
	}
}

// Found by review (eleventh round): a task whose env did not list PATH got
// /bin/sh's default PATH, which ends in "." (the working directory).
func TestDefaultPathWithoutDot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ls"), []byte("#!/bin/sh\necho planted\n"), 0o755)
	wf := writeWF(t, dir, "version: v1\nname: p\ntasks:\n  - {id: a, executor: shell, command: 'echo \"PATH=$PATH\"; ls >/dev/null && echo real-ls', env: [HOME]}\n")
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", filepath.Join(dir, "st"))
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	lg, _, _ := gogol(t, dir, "logs", id, "a", "--state-dir", filepath.Join(dir, "st"))
	if code != 0 || !strings.Contains(lg, "PATH=/usr/bin:/bin\n") || strings.Contains(lg, "planted") {
		t.Errorf("%d\n%s", code, lg)
	}
}

// Found by review (eleventh round): list in a directory with no runs was
// an error, the error did not say that state is kept per working
// directory, and logs of a misspelled task said it had no attempts.
func TestNoStateMessages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, _, code := gogol(t, dir, "list")
	if code != 0 || !strings.Contains(out, "no runs") {
		t.Errorf("list: %d %q", code, out)
	}
	if _, errOut, code := gogol(t, dir, "status", "x"); code != 1 || !strings.Contains(errOut, "runs are kept per working directory") {
		t.Errorf("status: %d %q", code, errOut)
	}
	wf := writeWF(t, dir, "version: v1\nname: n\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ = gogol(t, dir, "run", wf)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if _, errOut, code := gogol(t, dir, "logs", id, "nosuch"); code != 1 || !strings.Contains(errOut, `has no task "nosuch"`) {
		t.Errorf("logs: %d %q", code, errOut)
	}
}

// Found by review (eleventh round): --retry of a blocked task did not say
// which task to retry.
func TestRetryBlockedNamesUpstream(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "st")
	wf := writeWF(t, dir, "version: v1\nname: b\ntasks:\n  - {id: a, executor: shell, command: \"false\"}\n  - {id: b, executor: shell, command: \"true\", depends_on: [a]}\n  - {id: c, executor: shell, command: \"true\", depends_on: [b]}\n")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if _, errOut, code := gogol(t, dir, "resume", id, "--retry", "c", "--state-dir", state); code != 2 || !strings.Contains(errOut, "--retry a") {
		t.Errorf("%d %q", code, errOut)
	}
}

// The shipped group example validates.
func TestGroupExampleValidates(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, root, "group", "validate", filepath.Join("examples", "group", "group.yaml"))
	if code != 0 || !strings.Contains(out, "2. web") {
		t.Errorf("exit %d\n%s%s", code, out, errOut)
	}
}
