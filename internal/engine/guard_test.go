//go:build unix

package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/runmodel"
	snap "github.com/gogol-ai/gogol/internal/snapshot"
)

// gitRepo creates a temporary git repository holding files and returns its
// path; the test is skipped when git is missing.
func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "t@example.com"}, {"config", "user.name", "t"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	for p, c := range files {
		writeIn(t, dir, p, c)
	}
	cmd := exec.Command("git", "add", "-A")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	return dir
}

func writeIn(t *testing.T, dir, p, content string) {
	t.Helper()
	full := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readIn(t *testing.T, dir, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, p))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const pass = `{"verdict":"pass"}`

// editsTest is an agent that edits the protected test on the attempts
// listed (1-based), and passes.
func editsTest(dir string, onAttempts ...int) fakeExec {
	return func(_ context.Context, r executor.Request) executor.Result {
		for _, n := range onAttempts {
			if r.Attempt == n {
				_ = os.WriteFile(filepath.Join(dir, "t_test.go"), []byte("cheated"), 0o644)
			}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
}

func (e *env) runIn(t *testing.T, agent engine.Executor, w string, dir string) (string, engine.Result) {
	t.Helper()
	id := engine.NewRunID(time.Now())
	res, err := e.verifyEngine(agent).Run(context.Background(), id, parseWF(t, w), dir)
	if err != nil {
		t.Fatal(err)
	}
	return id, res
}

const protectedLoop = `
  - {id: a, ` + agentTask + `, max_iterations: 5, protected_files: ["*_test.go"], checks: [{name: tests, command: "true"}]}
`

// A protected edit fails the attempt with class violation even though the
// agent passed itself: the file is restored, no check runs, the loop stops,
// and the evidence is stored.
func TestProtectedEditFailsAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	id, res := e.runIn(t, editsTest(dir, 1), protectedLoop, dir)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed})
	atts := e.attempts(id, "a")
	if len(atts) != 1 {
		t.Fatalf("attempts = %d, want 1: the loop must stop", len(atts))
	}
	a := atts[0]
	if a.ErrorClass != executor.ClassViolation || a.Outcome != executor.OutcomeFailed || !strings.Contains(a.Error, "t_test.go") {
		t.Errorf("attempt = %+v", a)
	}
	if a.Verdict != runmodel.VerdictPass {
		t.Errorf("the overridden verdict is kept as evidence: %q", a.Verdict)
	}
	want := []guard.Violation{{Path: "t_test.go", Change: guard.Modified, Rule: guard.RuleProtected, Restored: true}}
	if len(a.Violations) != 1 || a.Violations[0] != want[0] {
		t.Errorf("violations = %+v", a.Violations)
	}
	if got := readIn(t, dir, "t_test.go"); got != "orig" {
		t.Errorf("t_test.go = %q, want it restored", got)
	}
	if c := e.checks(id, "a"); len(c) != 0 {
		t.Errorf("checks ran after a violation: %+v", c)
	}
	if p := e.lastEvent(id, "a", "task.failed"); !strings.Contains(p, `"violations":1`) || !strings.Contains(p, `"error_class":"violation"`) {
		t.Errorf("event = %s", p)
	}
}

// After the operator's --retry one new guarded attempt runs.
func TestViolationOperatorRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	agent := editsTest(dir, 1)
	id, _ := e.runIn(t, agent, protectedLoop, dir)
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || len(atts[1].Violations) != 0 || atts[1].ErrorClass != "" {
		t.Fatalf("attempts = %+v", atts)
	}
	if len(e.checks(id, "a")) != 1 {
		t.Error("the clean attempt's checks did not run")
	}
}

// A violation on a later iteration also stops the loop, and a failed run
// is not retried automatically even with attempts left.
func TestViolationOnLaterIteration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	w := `
  - {id: a, ` + agentTask + `, max_iterations: 5, max_attempts: 3, protected_files: ["*_test.go"], checks: [{name: third, command: 'test "$GOGOL_ITERATION" -ge 3'}]}
`
	id, res := e.runIn(t, editsTest(dir, 2), w, dir)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || atts[0].ErrorClass != executor.ClassUnmet || atts[1].ErrorClass != executor.ClassViolation {
		t.Fatalf("attempts = %+v", atts)
	}
}

// With writes, changes outside it are violations and are not reverted; a
// protected change inside it still is.
func TestWritesViolationNotRestored(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"src/x.go": "x", "go.mod": "mod", "src/x_test.go": "t"})
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		writeIn(t, dir, "src/x.go", "edited")      // allowed
		writeIn(t, dir, "go.mod", "changed")       // outside writes
		writeIn(t, dir, "src/x_test.go", "edited") // protected
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	id, res := e.runIn(t, agent, `
  - {id: a, `+agentTask+`, writes: ["src/**"], protected_files: ["**/*_test.go"], checks: [{name: t, command: "true"}]}
`, dir)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	a := e.attempts(id, "a")[0]
	if len(a.Violations) != 2 || a.Violations[0].Path != "go.mod" || a.Violations[0].Restored ||
		a.Violations[1].Path != "src/x_test.go" || !a.Violations[1].Restored {
		t.Fatalf("violations = %+v", a.Violations)
	}
	if readIn(t, dir, "go.mod") != "changed" || readIn(t, dir, "src/x_test.go") != "t" || readIn(t, dir, "src/x.go") != "edited" {
		t.Error("restoration touched the wrong files")
	}
}

// A guarded attempt that changes nothing it should not is unaffected.
func TestCleanGuardedAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	id, res := e.runIn(t, editsTest(dir), protectedLoop, dir)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	a := e.attempts(id, "a")[0]
	if len(a.Violations) != 0 || a.ErrorClass != "" || len(e.checks(id, "a")) != 1 {
		t.Fatalf("attempt = %+v", a)
	}
	if _, err := os.Stat(filepath.Join(e.stateDir, "runs", id, "guard", "a.1", "snapshot.json")); err != nil {
		t.Errorf("snapshot manifest: %v", err)
	}
}

// A guarded task outside a git work tree is refused before the run is
// created: the guard lists the files it compares with git.
func TestGuardedRunRefusedOutsideWorkTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := t.TempDir() // not a git repository
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	var ran atomic.Int32
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		ran.Add(1)
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	id := engine.NewRunID(time.Now())
	_, err := e.verifyEngine(agent).Run(context.Background(), id, parseWF(t, `
  - {id: a, `+agentTask+`, max_attempts: 3, protected_files: ["*_test.go"]}
`), dir)
	if !errors.Is(err, engine.ErrStartRefused) || !strings.Contains(err.Error(), "git work tree") || ran.Load() != 0 {
		t.Fatalf("Run = %v, ran = %d; want a refusal for the work tree", err, ran.Load())
	}
	if _, err := e.store.GetRun(context.Background(), id); !errors.Is(err, runmodel.ErrNotFound) {
		t.Fatalf("a refused run was created: %v", err)
	}
}

// takeFails is the machine's Repository whose guard snapshot cannot be
// taken.
type takeFails struct{ engine.Repository }

func (takeFails) Take(context.Context, string, string, string, snap.Rules) error {
	return errors.New("no space left on device")
}

// A snapshot that cannot be taken fails the attempt as an infrastructure
// error, before the agent runs.
func TestSnapshotFailureIsInfraError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	var ran atomic.Int32
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		ran.Add(1)
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	eng := e.verifyEngine(agent)
	eng.UseRepository(takeFails{localCollaborators().Repository})
	id := engine.NewRunID(time.Now())
	res, err := eng.Run(context.Background(), id, parseWF(t, `
  - {id: a, `+agentTask+`, max_attempts: 3, protected_files: ["*_test.go"]}
`), dir)
	if err != nil || res.Status != runmodel.RunFailed || ran.Load() != 0 {
		t.Fatalf("res = %+v, %v, ran = %d", res, err, ran.Load())
	}
	a := e.attempts(id, "a")
	if len(a) != 1 || a[0].Outcome != executor.OutcomeInfraError || !strings.Contains(a[0].Error, "snapshot") {
		t.Fatalf("attempts = %+v", a)
	}
}

// Guarded attempts run alone: no other attempt overlaps with one, and the
// other tasks wait instead of failing.
func TestGuardedAttemptsRunExclusively(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	type window struct {
		task       string
		start, end time.Time
	}
	var mu sync.Mutex
	var windows []window
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		w := window{task: r.TaskID, start: time.Now()}
		time.Sleep(60 * time.Millisecond)
		w.end = time.Now()
		mu.Lock()
		windows = append(windows, w)
		mu.Unlock()
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	id, res := e.runIn(t, agent, `
  - {id: u1, `+agentTask+`}
  - {id: g1, `+agentTask+`, protected_files: ["*_test.go"]}
  - {id: u2, `+agentTask+`}
  - {id: u3, `+agentTask+`}
  - {id: g2, `+agentTask+`, writes: ["src/**"], depends_on: [u1]}
`, dir)
	if res.Status != runmodel.RunSucceeded || len(windows) != 5 {
		t.Fatalf("res = %+v, windows = %d", res, len(windows))
	}
	for _, g := range windows {
		if g.task != "g1" && g.task != "g2" {
			continue
		}
		for _, o := range windows {
			if o.task != g.task && o.start.Before(g.end) && g.start.Before(o.end) {
				t.Errorf("guarded %s [%s, %s] overlaps %s [%s, %s]", g.task, g.start, g.end, o.task, o.start, o.end)
			}
		}
	}
	_ = id
}

// A guarded retry that is due while another task runs does not spin the
// scheduler and still runs alone.
func TestGuardedRetryWaitsForRunningTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	var running, overlap atomic.Int32
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		n := running.Add(1)
		defer running.Add(-1)
		if r.TaskID == "g" && n > 1 {
			overlap.Add(1)
		}
		if r.TaskID == "g" && r.Attempt == 1 {
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient}
		}
		if r.TaskID == "slow" {
			time.Sleep(150 * time.Millisecond)
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	_, res := e.runIn(t, agent, `
  - {id: g, `+agentTask+`, max_attempts: 2, retry_delay: 1ms, protected_files: ["*_test.go"]}
  - {id: slow, `+agentTask+`, depends_on: [g]}
  - {id: slow2, `+agentTask+`, depends_on: [g]}
`, dir)
	if res.Status != runmodel.RunSucceeded || overlap.Load() != 0 {
		t.Fatalf("res = %+v, overlap = %d", res, overlap.Load())
	}
}

// crashedGuarded leaves task "a" of a new run Running, as after the
// orchestrator died mid-attempt: its snapshot exists (unless noSnapshot)
// and, if started, its process was recorded. Returns the run id.
func crashedGuarded(t *testing.T, e *env, w string, dir string, started, snapshot bool) string {
	t.Helper()
	wfl := parseWF(t, w)
	snap, err := json.Marshal(wfl)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(snap)
	id := engine.NewRunID(time.Now())
	ctx := context.Background()
	if err := e.db.CreateRun(ctx, runmodel.NewRun{ID: id, Name: wfl.Name, WorkDir: dir, Snapshot: snap,
		SHA256: hex.EncodeToString(sum[:]), TaskIDs: []string{"a"}, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	attemptID, err := e.db.Transition(ctx, runmodel.Transition{RunID: id, TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot {
		task, _ := wfl.Task("a")
		gdir := filepath.Join(e.stateDir, "runs", id, "guard", "a.1")
		if err := guard.Take(ctx, dir, e.stateDir, gdir, guard.Rules{Protected: task.ProtectedFiles, Writes: task.Writes}); err != nil {
			t.Fatal(err)
		}
	}
	if started {
		// Process group 1 is never alive for proc.Classify.
		if err := e.db.SetAttemptProcess(ctx, attemptID, 1, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

const safeLoop = `
  - {id: a, ` + agentTask + `, retry_safe: true, max_attempts: 2, protected_files: ["*_test.go"]}
`

// An attempt interrupted after it changed a protected file is compared on
// resume: the file is restored and the task fails with class violation,
// even though retry_safe would otherwise run it again.
func TestRecoverInterruptedProtectedEdit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	id := crashedGuarded(t, e, safeLoop, dir, true, true)
	writeIn(t, dir, "t_test.go", "cheated")

	var ran atomic.Int32
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		ran.Add(1)
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != runmodel.RunFailed || ran.Load() != 0 {
		t.Fatalf("res = %+v, ran = %d: a violation must not be retried automatically", res, ran.Load())
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed})
	a := e.attempts(id, "a")[0]
	if a.ErrorClass != executor.ClassViolation || a.Outcome != executor.OutcomeUnknown ||
		len(a.Violations) != 1 || !a.Violations[0].Restored || a.Violations[0].Path != "t_test.go" {
		t.Fatalf("attempt = %+v", a)
	}
	if got := readIn(t, dir, "t_test.go"); got != "orig" {
		t.Errorf("t_test.go = %q, want it restored", got)
	}

	// The operator decides: one new attempt.
	res, err = e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded || ran.Load() != 1 {
		t.Fatalf("retry: res=%+v err=%v ran=%d", res, err, ran.Load())
	}
}

// --fail on a task whose interrupted attempt broke the rules agrees with
// what recovery already did.
func TestRecoverViolationWithOperatorFail(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	id := crashedGuarded(t, e, safeLoop, dir, true, true)
	writeIn(t, dir, "t_test.go", "cheated")
	res, err := e.verifyEngine(replies(nil)).Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if e.attempts(id, "a")[0].ErrorClass != executor.ClassViolation {
		t.Error("violation not recorded")
	}
}

// An interrupted guarded attempt that changed nothing is handled as before:
// retry_safe runs it again.
func TestRecoverInterruptedWithoutViolation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	id := crashedGuarded(t, e, safeLoop, dir, true, true)
	writeIn(t, dir, "other.txt", "not protected, and no writes rule")
	var ran atomic.Int32
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		ran.Add(1)
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || ran.Load() != 1 {
		t.Fatalf("res=%+v err=%v ran=%d", res, err, ran.Load())
	}
	a := e.attempts(id, "a")
	if len(a) != 2 || a[0].Outcome != executor.OutcomeUnknown || a[0].ErrorClass != "" || len(a[0].Violations) != 0 {
		t.Fatalf("attempts = %+v", a)
	}
}

// An attempt that crashed before its snapshot was complete never ran its
// work: it is not compared and simply runs again.
func TestRecoverWithoutSnapshotIsNotStarted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	id := crashedGuarded(t, e, safeLoop, dir, false, false)
	writeIn(t, dir, "t_test.go", "edited by the user by hand")
	var ran atomic.Int32
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		ran.Add(1)
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || ran.Load() != 1 {
		t.Fatalf("res=%+v err=%v ran=%d", res, err, ran.Load())
	}
	if got := readIn(t, dir, "t_test.go"); got != "edited by the user by hand" {
		t.Errorf("t_test.go = %q: nothing should have been restored", got)
	}
	if a := e.attempts(id, "a")[0]; a.Outcome != executor.OutcomeInfraError || a.ErrorClass == executor.ClassViolation {
		t.Errorf("attempt = %+v", a)
	}
}

// While an orphan of the attempt is alive nothing is restored: a restore
// must not race a running agent. With --kill-orphans it is stopped first,
// and then the tree is compared.
func TestRecoverGuardWaitsForOrphans(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"t_test.go": "orig"})
	id := crashedGuarded(t, e, safeLoop, dir, true, true)
	writeIn(t, dir, "t_test.go", "cheated")

	cmd := exec.Command("/bin/sh", "-c", "exec sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); <-reaped })
	start := proc.StartTime(pgid)
	if start == "" {
		t.Skip("ps not available")
	}
	atts := e.attempts(id, "a")
	if err := e.db.SetAttemptProcess(context.Background(), atts[0].ID, pgid, start, ""); err != nil {
		t.Fatal(err)
	}

	agent := replies(nil)
	_, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{})
	var oe *engine.OrphanError
	if !errors.As(err, &oe) {
		t.Fatalf("err = %v, want an OrphanError", err)
	}
	if got := readIn(t, dir, "t_test.go"); got != "cheated" {
		t.Errorf("t_test.go = %q: restored while the agent may still run", got)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running})

	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{KillOrphans: true})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := readIn(t, dir, "t_test.go"); got != "orig" {
		t.Errorf("t_test.go = %q, want it restored", got)
	}
	if a := e.attempts(id, "a")[0]; a.ErrorClass != executor.ClassViolation {
		t.Errorf("attempt = %+v", a)
	}
}
