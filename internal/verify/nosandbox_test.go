//go:build unix

package verify_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// --no-sandbox: the re-run checks run unconfined, the probe is
// not called, and the header and the run.verified event name the choice.

// sandboxBreaks runs the shell executor, but a check whose command
// contains "procs" fails (exit 1) whenever it is asked to run confined:
// "passes unconfined, fails under the sandbox", on any machine. No check
// is really confined, so the test does not depend on the OS sandbox.
type sandboxBreaks struct{ confined atomic.Int32 }

func (s *sandboxBreaks) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	if r.Sandbox != nil {
		s.confined.Add(1)
		if strings.Contains(r.Config[workflow.ConfigCommand], "procs") {
			r.Config = maps.Clone(r.Config)
			r.Config[workflow.ConfigCommand] = "exit 1"
		}
		r.Sandbox = nil
	}
	return (&shell.Executor{}).Execute(ctx, r)
}

// procsWF: one guarded task with a check that breaks under the sandbox.
const procsWF = `
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: procs, command: "true procs"}
      - {name: lint, command: "test -s impl.txt"}
`

// countingProbe is a sandbox probe that counts its calls and returns err.
func countingProbe(n *int, err error) func() error {
	return func() error { *n++; return err }
}

func TestNoSandboxCheckThatBreaksUnderTheSandbox(t *testing.T) {
	t.Parallel()
	f := newFixture(t, procsWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	calls := 0
	var sh *sandboxBreaks
	deps := func(d *verify.Deps) {
		sh = &sandboxBreaks{}
		d.Shell, d.Sandbox = sh, probedSandbox(countingProbe(&calls, nil))
	}
	// Without the flag: confined, the check diverges, exit 1.
	rep, out, err := f.verifyWith(context.Background(), verify.Request{}, deps)
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 1, "Sandbox: "+sandbox.Mechanism(), "diverged")
	if calls != 1 || sh.confined.Load() == 0 || strings.Contains(out, "checks ran unconfined") {
		t.Errorf("probe calls %d, confined %d:\n%s", calls, sh.confined.Load(), out)
	}
	p, _ := f.lastEvent(runmodel.EventVerified)
	if _, ok := p["sandbox_disabled"]; ok || p["sandbox"] != sandbox.Mechanism() || p["result"] != "mismatch" {
		t.Errorf("event %v", p)
	}
	// With it: unconfined, reproduced, exit 0, no probe.
	calls = 0
	rep, out, err = f.verifyWith(context.Background(), verify.Request{NoSandbox: true}, deps)
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0, "Sandbox: none\n", "Sandbox:   none (--no-sandbox): checks ran unconfined", "2 reproduced")
	if calls != 0 || sh.confined.Load() != 0 {
		t.Errorf("probe calls %d, confined %d", calls, sh.confined.Load())
	}
	p, _ = f.lastEvent(runmodel.EventVerified)
	if p["sandbox"] != "none" || p["sandbox_disabled"] != true || p["result"] != "verified" {
		t.Errorf("event %v", p)
	}
	s := f.store()
	ev, _, _ := s.LastEvent(context.Background(), f.id, runmodel.EventVerified)
	s.Close()
	if v, err := runmodel.ParseVerified(ev); err != nil || v.Sandbox != "none" || !v.SandboxDisabled {
		t.Errorf("parsed %+v %v", v, err)
	}
	// Combined with --task and --at.
	at := f.attempt("implement").CommitSHA
	rep, out, err = f.verifyWith(context.Background(), verify.Request{NoSandbox: true, Task: "implement", At: at}, deps)
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0, "--at "+at[:12], "checks ran unconfined")
	if p, _ := f.lastEvent(runmodel.EventVerified); p["task"] != "implement" || p["target_source"] != "at" || p["sandbox_disabled"] != true {
		t.Errorf("event %v", p)
	}
}

func TestNoSandboxOnAMachineWithoutOne(t *testing.T) {
	t.Parallel()
	f := newFixture(t, procsWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	calls := 0
	probe := countingProbe(&calls, errors.New("bwrap not found"))
	rep, out, err := f.verifyWith(context.Background(), verify.Request{NoSandbox: true}, func(d *verify.Deps) { d.Sandbox = probedSandbox(probe) })
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0, "Sandbox:   none (--no-sandbox): checks ran unconfined")
	if calls != 0 || strings.Contains(out, "bwrap") {
		t.Errorf("probe calls %d:\n%s", calls, out)
	}
	if p, _ := f.lastEvent(runmodel.EventVerified); p["sandbox"] != "none" || p["sandbox_disabled"] != true {
		t.Errorf("event %v", p)
	}
	// Without the flag the probe's reason is shown, as before.
	rep, out, err = f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) { d.Sandbox = probedSandbox(probe) })
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0, "Sandbox:   none (bwrap not found): checks ran unconfined")
	if p, _ := f.lastEvent(runmodel.EventVerified); calls != 1 || p["sandbox"] != "none" || p["sandbox_disabled"] != nil {
		t.Errorf("calls %d event %v", calls, p)
	}
}

// A check that writes the state directory: refused under a real sandbox,
// written with --no-sandbox, and the verdict is the same either way
// because it comes from the records read before the first check.
func TestNoSandboxCheckWritesStateDir(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", nil)
	planted := filepath.Join(f.state, "planted")
	y := `
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: sneaky, command: "echo x > '` + planted + `' 2>/dev/null; true"}
`
	write(t, f.top, "wf.yaml", wfHeader+y)
	git(t, f.top, "commit", "-qam", "wf")
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	os.Remove(planted)
	before := f.dump()
	rep, out, err := f.verifyWith(context.Background(), verify.Request{NoSandbox: true}, func(d *verify.Deps) { d.Sandbox = nil })
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0, "Sandbox:   none (--no-sandbox)")
	if _, err := os.Stat(planted); err != nil {
		t.Errorf("the unconfined check did not write the state directory: %v", err)
	}
	if f.dump() != before {
		t.Error("records changed")
	}
	os.Remove(planted)
	if sandbox.Check() != nil {
		t.Skip("no sandbox on this machine")
	}
	rep, out, err = f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) { d.Sandbox = nil })
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0, "Sandbox: "+sandbox.Mechanism())
	if _, err := os.Stat(planted); err == nil {
		t.Error("a check wrote the state directory under the sandbox")
	}
}

// The gate: both parts unconfined with the flag.
func TestGateNoSandbox(t *testing.T) {
	t.Parallel()
	f := newFixture(t, procsWF, map[string]string{"README": "r\n"})
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	f.opCommit(map[string]string{"other.txt": "op\n"})
	deps := func(d *verify.Deps) {
		d.Shell, d.Sandbox = &sandboxBreaks{}, probedSandbox(func() error { return nil })
	}
	r := f.mustGate(verify.GateRequest{}, deps)
	if r.out.Passed || r.out.Overridable || r.out.SandboxDisabled || r.out.Sandbox != sandbox.Mechanism() {
		t.Fatalf("sandboxed gate %+v\n%s", r.out, r.text)
	}
	r = f.mustGate(verify.GateRequest{NoSandbox: true}, deps)
	if !r.out.Passed || !r.out.SandboxDisabled || r.out.Sandbox != "none" || r.out.CandidateCounts["reproduced"] != 2 {
		t.Fatalf("unsandboxed gate %+v\n%s", r.out, r.text)
	}
	if !strings.Contains(r.text, "Sandbox:   none (--no-sandbox): checks ran unconfined") {
		t.Errorf("report:\n%s", r.text)
	}
	if p, _ := f.lastEvent(runmodel.EventVerified); p["target_source"] != "candidate" || p["sandbox"] != "none" || p["sandbox_disabled"] != true {
		t.Errorf("event %v", p)
	}
	// A machine without a sandbox: accepted, named, no probe.
	calls := 0
	r = f.mustGate(verify.GateRequest{NoSandbox: true, Mode: "merge"}, func(d *verify.Deps) {
		d.Sandbox = probedSandbox(countingProbe(&calls, errors.New("bwrap not found")))
	})
	if !r.out.Passed || !r.out.SandboxDisabled || calls != 0 || !strings.Contains(r.text, "(--no-sandbox)") || strings.Contains(r.text, "bwrap") {
		t.Errorf("no-sandbox machine: calls %d %+v\n%s", calls, r.out, r.text)
	}
}
