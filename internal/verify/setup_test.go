//go:build unix

package verify_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
)

// The trusted setup in verify and in the land gate.

// setupFixture is a fixture whose committed workflow sets a setup that
// runs a script outside every checkout. The script appends "<for> <lane
// task>" to calls and runs body, which a test rewrites.
type setupFixture struct {
	*fixture
	script, calls string
}

// makesDeps prepares a checkout: deps/ is ignored by git.
const makesDeps = "mkdir -p deps && touch deps/ready\n"

// setupWFTasks: tests has no check; implement and more have a check that
// passes only in a prepared checkout. Each is committed at a commit of its
// own.
const setupWFTasks = `
  - id: tests
    executor: shell
    command: "printf 'grep -q done impl.txt\n' > test.sh"
    writes: ["test.sh"]
  - id: implement
    executor: shell
    depends_on: [tests]
    command: "printf 'done\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: tests, command: "test -f deps/ready && sh test.sh"}
  - id: more
    executor: shell
    depends_on: [implement]
    command: "printf 'more\n' > more.txt"
    writes: ["more.txt"]
    checks:
      - {name: prepared, command: "test -f deps/ready && test -s more.txt"}
`

func newSetupFixture(t *testing.T, execution, tasks, body string) *setupFixture {
	t.Helper()
	f := &setupFixture{fixture: newFixture(t, "", map[string]string{"README": "r\n", ".gitignore": "deps/\n", "p.md": "p\n"})}
	f.script, f.calls = filepath.Join(f.ext, "setup.sh"), filepath.Join(f.ext, "calls")
	f.body(body)
	write(t, f.top, "wf.yaml", f.workflow(execution, f.command(), tasks))
	git(t, f.top, "commit", "-qam", "wf")
	return f
}

func (f *setupFixture) command() string { return "sh " + f.script }

func (f *setupFixture) workflow(execution, command, tasks string) string {
	return "version: v1\nname: v\nexecution:\n  setup: {command: \"" + command + "\"}\n" + execution + "tasks:\n" + tasks
}

func (f *setupFixture) body(body string) {
	f.t.Helper()
	write(f.t, f.ext, "setup.sh", "echo \"$GOGOL_SETUP_FOR $GOGOL_LANE_TASK\" >> "+f.calls+"\n"+body)
}

// ran is how many times the setup started for the kind and lane task.
func (f *setupFixture) ran(kind, task string) int {
	b, _ := os.ReadFile(f.calls)
	return strings.Count(string(b), kind+" "+task+"\n")
}

// rows are the report's rows named what, of the candidate section or not.
func rows(rep *verify.Report, what string, candidate bool) []verify.Item {
	var out []verify.Item
	for _, it := range rep.Items {
		if it.What == what && it.Candidate == candidate {
			out = append(out, it)
		}
	}
	return out
}

func (f *setupFixture) mustRun() {
	f.t.Helper()
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		f.t.Fatalf("run: %+v", res)
	}
}

// "Two commits checked": the setup runs once after each
// clean checkout on which checks are re-run, and for none on which no
// check runs; the report lists each with its duration, and the logs are
// kept with the check logs.
func TestSetupBeforeRerunChecks(t *testing.T) {
	t.Parallel()
	f := newSetupFixture(t, "", setupWFTasks, makesDeps)
	f.mustRun()
	if f.ran("run", "") != 1 || f.ran("verify", "") != 0 {
		t.Fatalf("setup ran: run %d, verify %d", f.ran("run", ""), f.ran("verify", ""))
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "snapshot matches", "verify: verified: 2 reproduced (run succeeded)")
	if f.ran("verify", "") != 2 {
		t.Errorf("the setup ran %d times in verify:\n%s", f.ran("verify", ""), out)
	}
	set := rows(rep, "setup", false)
	if len(set) != 2 || set[0].Task != "implement" || set[1].Task != "more" {
		t.Fatalf("setup rows = %+v\n%s", set, out)
	}
	for i, it := range set {
		commit := f.attempt(it.Task).CommitSHA
		if d, err := time.ParseDuration(it.Now); err != nil || d <= 0 || it.Kind != verify.KindOK || it.Detail != "at "+commit[:12] {
			t.Errorf("setup row %d = %+v (commit %s)", i, it, commit)
		}
	}
	logs, _ := filepath.Glob(filepath.Join(f.state, "verify", f.id, "*", "logs", "setup.*.stderr.log"))
	if len(logs) != 2 {
		t.Errorf("setup logs: %v", logs)
	}
	if f.worktreeListed() {
		t.Error("temporary worktree left")
	}
	// --task narrows what is re-run, and so what is set up.
	rep, out = f.verify(verify.Request{Task: "more"})
	wantExit(t, rep, out, 0)
	if f.ran("verify", "") != 3 {
		t.Errorf("verify --task ran %d setups in all:\n%s", f.ran("verify", ""), out)
	}
}

// "Setup changed in the snapshot": the trusted setup is
// compared with the snapshot's; a difference is a mismatch naming both
// commands, and the trusted one is what runs.
func TestSetupChangedInSnapshot(t *testing.T) {
	t.Parallel()
	f := newSetupFixture(t, "", setupWFTasks, makesDeps)
	f.mustRun()
	trustedCalls := filepath.Join(f.ext, "trusted")
	write(t, f.ext, "trusted.sh", "echo x >> "+trustedCalls+"\n"+makesDeps)
	other := "sh " + filepath.Join(f.ext, "trusted.sh")
	wf := filepath.Join(f.ext, "trusted.yaml")
	write(t, f.ext, "trusted.yaml", f.workflow("", other, setupWFTasks))
	rep, out := f.verify(verify.Request{Workflow: wf})
	wantExit(t, rep, out, 1, "definition execution.setup", f.command(), other, "snapshot differs (1)")
	it, ok := item(rep, "", "definition execution.setup")
	if !ok || it.Recorded != f.command() || it.Now != other || it.Kind != verify.KindMismatch {
		t.Errorf("row = %+v", it)
	}
	if b, _ := os.ReadFile(trustedCalls); string(b) != "x\nx\n" || f.ran("verify", "") != 0 {
		t.Errorf("trusted setup ran %q; the snapshot's ran %d times in verify", b, f.ran("verify", ""))
	}
	// The checks reproduce on what the trusted setup prepared.
	if n := rep.Counts()[verify.CountReproduced]; n != 2 {
		t.Errorf("reproduced = %d:\n%s", n, out)
	}
	// Only the timeout differs: named with it.
	write(t, f.ext, "timeout.yaml", "version: v1\nname: v\nexecution:\n  setup: {command: \""+f.command()+"\", timeout: 1m}\ntasks:\n"+setupWFTasks)
	rep, out = f.verify(verify.Request{Workflow: filepath.Join(f.ext, "timeout.yaml")})
	wantExit(t, rep, out, 1, "(timeout 10m0s)", "(timeout 1m0s)")
}

// "Setup fails in verify" and "Setup changes the tree in
// verify": the checks of that checkout could not run (setup), which is not
// a mismatch, and no check runs on a checkout that was not prepared.
func TestSetupFailsInVerify(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		words      []string
	}{
		{"exit 1", "echo no registry >&2; exit 1\n", []string{"exited with status 1", "logs/setup.1.stderr.log"}},
		{"changed tree", "echo rewritten > README\n" + makesDeps, []string{"README"}},
		{"timeout", "sleep 60\n", []string{"timeout"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupFixture(t, "", setupWFTasks, makesDeps)
			if tc.name == "timeout" {
				write(t, f.top, "wf.yaml", "version: v1\nname: v\nexecution:\n  setup: {command: \""+f.command()+"\", timeout: 1s}\ntasks:\n"+setupWFTasks)
				git(t, f.top, "commit", "-qam", "timeout")
			}
			f.mustRun()
			f.body("if [ \"$GOGOL_SETUP_FOR\" = verify ]; then\n" + tc.body + "fi\n" + makesDeps)
			rep, out := f.verify(verify.Request{})
			wantExit(t, rep, out, 2, append(tc.words, "could not run (setup)", "verify: cannot verify: 2 could not run")...)
			for _, task := range []string{"implement", "more"} {
				name := map[string]string{"implement": "check tests", "more": "check prepared"}[task]
				it, ok := item(rep, task, name)
				if !ok || it.Kind != verify.KindCouldNotRunSetup || it.Contrib != verify.Unverifiable || it.Recorded == "" || it.Now != "" {
					t.Errorf("%s row = %+v", task, it)
				}
			}
			for _, it := range rows(rep, "setup", false) {
				if it.Kind != verify.KindFailed || it.Contrib != verify.Neutral {
					t.Errorf("setup row = %+v", it)
				}
			}
			if rep.Counts()[verify.CountTree] != 0 || rep.Counts()[verify.CountDiverged] != 0 {
				t.Errorf("a failed setup counted as a mismatch: %v", rep.Counts())
			}
			if p, _ := f.lastEvent(runmodel.EventVerified); p["result"] != runmodel.VerifyUnverifiable {
				t.Errorf("event = %v", p)
			}
			if f.worktreeListed() {
				t.Error("temporary worktree left")
			}
		})
	}
}

// "Land gate": the gate of a squash landing sets up the
// candidate's checkout before the checks it re-runs there.
func TestGateSetsUpTheCandidate(t *testing.T) {
	t.Parallel()
	f := newSetupFixture(t, "", setupWFTasks, makesDeps)
	f.mustRun()
	f.opCommit(map[string]string{"other.txt": "op\n"})
	r := f.mustGate(verify.GateRequest{}, nil)
	if !r.out.Passed || r.out.Result != runmodel.VerifyVerified || r.out.CandidateCounts["reproduced"] != 2 {
		t.Fatalf("outcome %+v\n%s", r.out, r.text)
	}
	cand := rows(r.out.Report, "setup", true)
	if len(cand) != 2 || cand[0].Kind != verify.KindOK || cand[0].Detail != "at "+r.candidate[:12] {
		t.Errorf("candidate setup rows = %+v\n%s", cand, r.text)
	}
	// Two commits of the run and two clean checkouts of the candidate.
	if f.ran("verify", "") != 4 {
		t.Errorf("the setup ran %d times:\n%s", f.ran("verify", ""), r.text)
	}

	// A setup that fails on the candidate keeps the gate from passing.
	f.body("if [ \"$GOGOL_SETUP_FOR\" = verify ] && [ -f other.txt ]; then exit 1; fi\n" + makesDeps)
	r = f.mustGate(verify.GateRequest{}, nil)
	if r.out.Passed || r.out.Overridable {
		t.Fatalf("outcome %+v\n%s", r.out, r.text)
	}
	if !strings.Contains(r.text, "could not run (setup)") {
		t.Errorf("report:\n%s", r.text)
	}
}

// "Setup under the sandbox": the setup is confined as the
// checks are; the temporary worktree is writable, the state directory is
// not.
func TestSetupUnderTheSandbox(t *testing.T) {
	t.Parallel()
	f := newSetupFixture(t, "", setupWFTasks, makesDeps)
	f.mustRun()
	real := func(d *verify.Deps) { d.Sandbox = nil }
	rep, out, err := f.verifyWith(context.Background(), verify.Request{}, real)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Sandbox: none") {
		t.Skipf("no sandbox on this machine:\n%s", out)
	}
	wantExit(t, rep, out, 0, "2 reproduced")

	planted := filepath.Join(f.state, "planted")
	f.body("if [ \"$GOGOL_SETUP_FOR\" = verify ]; then echo x > '" + planted + "' || exit 1; fi\n" + makesDeps)
	rep, out, err = f.verifyWith(context.Background(), verify.Request{}, real)
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 2, "could not run (setup)")
	if _, err := os.Stat(planted); err == nil {
		t.Error("the setup wrote the state directory under the sandbox")
	}
	// Unconfined with --no-sandbox, as the checks are.
	rep, out, err = f.verifyWith(context.Background(), verify.Request{NoSandbox: true}, real)
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0)
	if _, err := os.Stat(planted); err != nil {
		t.Error("the setup was confined under --no-sandbox")
	}
}

// componentSetup installs only the component of the lane task the checkout
// belongs to, and every component where there is none.
const componentSetup = "mkdir -p deps\nif [ -n \"$GOGOL_LANE_TASK\" ]; then echo \"$GOGOL_LANE_TASK\" > deps/components; else printf 'a\\nb\\n' > deps/components; fi\n"

const componentLanes = `
  - id: a
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/a/**"]
    isolation: worktree
    checks: [{name: component, command: "grep -qx a deps/components"}]
  - id: b
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["src/b/**"]
    isolation: worktree
    checks: [{name: component, command: "grep -qx b deps/components"}]
`

// "Setup that depends on the lane" and "Two lane tasks at
// one commit": a lane task's checks are re-run at its lane commit and on
// its candidate in a checkout set up for that task, also when two lane
// tasks are judged at the same commit.
func TestSetupGetsTheLaneTask(t *testing.T) {
	t.Parallel()
	for name, agent := range map[string]passAgent{
		"separate commits": laneFiles,
		// Neither lane changes anything: both are judged at the run's base.
		"one commit": {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture(t, "  worktree: true\n  max_parallel: 2\n", componentLanes, componentSetup)
			if res := f.run("", f.ordered(agent, "a", "b")); res.Status != runmodel.RunSucceeded {
				t.Fatalf("run: %+v", res)
			}
			if f.ran("lane", "a") != 1 || f.ran("lane", "b") != 1 {
				t.Fatalf("lane setups: a %d, b %d", f.ran("lane", "a"), f.ran("lane", "b"))
			}
			rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
			wantExit(t, rep, out, 0, "reproduced")
			for _, task := range []string{"a", "b"} {
				if f.ran("verify", task) < 1 {
					t.Errorf("no setup for lane task %s in verify:\n%s", task, out)
				}
				if it, ok := item(rep, task, "check component"); !ok || it.Kind != verify.KindReproduced {
					t.Errorf("%s: check row = %+v\n%s", task, it, out)
				}
				if name == "separate commits" {
					if it, ok := item(rep, task, "merge check component"); !ok || it.Kind != verify.KindReproduced {
						t.Errorf("%s: merge check row = %+v\n%s", task, it, out)
					}
					if f.ran("verify", task) != 2 {
						t.Errorf("%s: %d setups in verify, want its lane commit and its candidate:\n%s", task, f.ran("verify", task), out)
					}
				}
			}
			if f.ran("verify", "") != 0 {
				t.Errorf("a lane task's checkout was set up without its task:\n%s", out)
			}
			// The gate's candidate belongs to no lane: set up whole.
			f.opCommit(map[string]string{"other.txt": "op\n"})
			r := f.mustGate(verify.GateRequest{}, nil)
			if !r.out.Passed || r.out.CandidateCounts["reproduced"] != 2 || len(rows(r.out.Report, "setup", true)) != 2 {
				t.Errorf("gate: %+v\n%s", r.out, r.text)
			}
		})
	}
}
