//go:build unix

package cli_test

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestValidateTriggerRules(t *testing.T) {
	dir := t.TempDir()
	good := writeWF(t, dir, `
version: v1
name: g
tasks:
  - {id: implement, executor: shell, command: "true"}
  - {id: cleanup, executor: shell, command: "true", depends_on: [implement], trigger_rule: all_done}
  - {id: teardown, executor: shell, command: "true", depends_on: [implement], always_run: true}
  - {id: lone, executor: shell, command: "true", trigger_rule: all_done}
`)
	out, errOut, code := inproc(t, "validate", good)
	if code != 0 || !strings.Contains(out, "valid") {
		t.Fatalf("validate: %d\n%s%s", code, out, errOut)
	}
	if !strings.Contains(errOut, `warning: task "lone": trigger_rule: all_done has no effect without depends_on`) ||
		strings.Contains(errOut, `"cleanup"`) || strings.Contains(errOut, `"teardown"`) {
		t.Errorf("warnings:\n%s", errOut)
	}
	for body, want := range map[string]string{
		"  - {id: a, executor: shell, command: ls, trigger_rule: one_failed}\n":                    `task "a": trigger_rule must be "all_success" or "all_done", got "one_failed"`,
		"  - {id: a, executor: shell, command: ls, always_run: true, trigger_rule: all_success}\n": `task "a": always_run: true`,
	} {
		bad := writeWF(t, dir, "version: v1\nname: g\ntasks:\n"+body)
		if _, errOut, code := inproc(t, "validate", bad); code != 2 || !strings.Contains(errOut, want) {
			t.Errorf("%s: %d %q", body, code, errOut)
		}
	}
}

// Scenarios "Cleanup after a failure" and "Default rule" of status.
func TestStatusShowsTriggerRules(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: cleanup
tasks:
  - {id: setup, executor: shell, command: "true"}
  - {id: implement, executor: shell, depends_on: [setup], command: "exit 3"}
  - {id: test, executor: shell, depends_on: [implement], command: "true"}
  - {id: report, executor: shell, depends_on: [test], trigger_rule: all_done, command: "true"}
  - {id: cleanup, executor: shell, depends_on: [setup, implement], trigger_rule: all_done, command: "true"}
  - {id: teardown, executor: shell, depends_on: [setup], always_run: true, command: "true"}
`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 || !regexp.MustCompile(`Status:\s+failed`).MatchString(out) {
		t.Fatalf("run: %d\n%s%s", code, out, errOut)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	st, _, code := gogol(t, dir, "status", id, "--state-dir", state)
	if code != 0 {
		t.Fatalf("status: %d", code)
	}
	for _, re := range []string{
		`(?m)^cleanup\s+succeeded\s+1/1\s+all_done: ran after implement failed; verdict pass$`,
		`(?m)^report\s+succeeded\s+1/1\s+all_done: ran after test blocked; verdict pass$`,
		`(?m)^teardown\s+succeeded\s+1/1\s+always_run; verdict pass$`,
		`(?m)^setup\s+succeeded\s+1/1\s+verdict pass$`,
		`(?m)^test\s+blocked\s+0/1\s+blocked by implement \(failed\)$`,
	} {
		if !regexp.MustCompile(re).MatchString(st) {
			t.Errorf("status lacks %s:\n%s", re, st)
		}
	}
	if regexp.MustCompile(`(?m)^(setup|implement|test)\s.*(all_done|always_run)`).MatchString(st) {
		t.Errorf("a default task shows a trigger rule:\n%s", st)
	}
}

// startFinalizerRun starts a run whose task implement blocks until killed
// and whose finalizer teardown runs teardownCmd; it returns once implement
// runs. A file "ok" in dir makes implement finish at once.
func startFinalizerRun(t *testing.T, dir, state, teardownCmd string) (*exec.Cmd, string) {
	t.Helper()
	started, ok := filepath.Join(dir, "started"), filepath.Join(dir, "ok")
	wf := writeWF(t, dir, `
version: v1
name: final
tasks:
  - id: implement
    executor: shell
    command: "if [ -f `+ok+` ]; then exit 0; fi; touch `+started+`; exec sleep 60"
  - id: teardown
    executor: shell
    depends_on: [implement]
    always_run: true
    command: "`+teardownCmd+`"
`)
	cmd := command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(line)[1]
	waitFile(t, started)
	return cmd, id
}

// Scenario "Cleanup after Ctrl-C" through the binary: the first SIGINT
// stops implement, teardown runs to its end, the run is cancelled and
// gogol exits 1; status says teardown ran during the cancellation.
func TestFinalizerRunsAfterSIGINT(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	done := filepath.Join(dir, "teardown.done")
	cmd, id := startFinalizerRun(t, dir, state, "sleep 1; touch "+done)
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
		t.Fatalf("exit: %v", err)
	}
	if _, err := os.Stat(done); err != nil {
		t.Error("teardown did not run to its end")
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	for _, re := range []string{
		`Status:\s+cancelled`,
		`(?m)^implement\s+cancelled`,
		`(?m)^teardown\s+succeeded\s+1/1\s+always_run: ran during the cancellation, after implement cancelled; verdict pass$`,
	} {
		if !regexp.MustCompile(re).MatchString(st) {
			t.Errorf("status lacks %s:\n%s", re, st)
		}
	}
}

// Scenario "Second signal": a second SIGINT while the finalizer runs ends
// gogol at once; resume --kill-orphans reconciles the finalizer like any
// running task, and it runs again only on the operator's decision.
func TestSecondSIGINTDuringFinalizer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	tpid, tstarted, ok := filepath.Join(dir, "teardown.pid"), filepath.Join(dir, "teardown.started"), filepath.Join(dir, "ok")
	cmd, id := startFinalizerRun(t, dir, state,
		"if [ -f "+ok+" ]; then exit 0; fi; echo $$ > "+tpid+"; touch "+tstarted+"; while :; do sleep 1; done")
	t.Cleanup(func() {
		if b, err := os.ReadFile(tpid); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	waitFile(t, tstarted)
	time.Sleep(50 * time.Millisecond) // let the pid be written
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		if err == nil {
			t.Error("expected non-zero exit")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("gogol still running 10s after a second SIGINT")
	}

	// implement, cancelled by the first SIGINT, runs again on resume and
	// now finishes at once.
	if err := os.WriteFile(ok, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
	if code == 0 || !regexp.MustCompile(`(?m)^teardown\s+interrupted`).MatchString(out) ||
		!regexp.MustCompile(`(?m)^implement\s+succeeded`).MatchString(out) {
		t.Fatalf("resume --kill-orphans: %d\n%s%s", code, out, errOut)
	}
	if b, err := os.ReadFile(tpid); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && syscall.Kill(pid, 0) == nil {
			t.Error("the finalizer's process survived resume --kill-orphans")
		}
	}
	out, errOut, code = gogol(t, dir, "resume", id, "--retry", "teardown", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(`Status:\s+succeeded`).MatchString(out) ||
		!regexp.MustCompile(`(?m)^teardown\s+succeeded\s+2 \(max 1\)\s+always_run; verdict pass$`).MatchString(out) {
		t.Fatalf("resume --retry: %d\n%s%s", code, out, errOut)
	}
}
