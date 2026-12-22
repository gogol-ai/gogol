//go:build unix

package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Judged attempts: gogol built with test hooks is killed at the
// points around a judgement, resumed without decisions, and the settled
// run passes `gogol verify`.

const judgedWF = `version: v1
name: judged
tasks:
  - id: build
    executor: shell
    command: "printf 'built\n' > out.txt"
    writes: ["out.txt"]
    retry_safe: true
    max_attempts: 3
    checks:
      - {name: has, command: "test -s out.txt"}
`

type judgedRun struct {
	t                *testing.T
	dir, state, id   string
	worktree, branch string
}

// newJudgedRun runs judgedWF in a worktree with hooks; the run is killed
// at the hooked point.
func newJudgedRun(t *testing.T, hooks string) *judgedRun {
	t.Helper()
	hookedBinary(t) // built before HOME moves: its module cache stays put
	isolateGit(t)
	setenv(t, "HOME", t.TempDir())
	r := &judgedRun{t: t, dir: realDir(t), state: realDir(t)}
	writeWF(t, r.dir, judgedWF)
	if err := os.WriteFile(filepath.Join(r.dir, "README"), []byte("r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, r.dir, "init", "-q", "-b", "main")
	opCommit(t, r.dir, "init")
	out, code := r.hooked(hooks, "run", "wf.yaml", "--worktree")
	if hooks != "" && code != -1 {
		t.Fatalf("run was not killed at %s: exit %d\n%s", hooks, code, out)
	}
	runs, _ := filepath.Glob(filepath.Join(r.state, "runs", "*"))
	if len(runs) != 1 {
		t.Fatalf("runs: %v\n%s", runs, out)
	}
	r.id = filepath.Base(runs[0])
	r.worktree, r.branch = worktreeOf(r.state, r.id), "gogol/"+r.id
	return r
}

// hooked runs the test build of gogol with hooks; killed is exit -1.
func (r *judgedRun) hooked(hooks string, args ...string) (string, int) {
	r.t.Helper()
	cmd := command(r.t, hookedBinary(r.t), append(args, "--state-dir", r.state)...)
	cmd.Dir = r.dir
	cmd.Env = childEnv(r.t)
	if hooks != "" {
		cmd.Env = append(cmd.Env, "GOGOL_TEST_HOOK="+hooks)
	}
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		return string(out), ee.ExitCode()
	} else if err != nil {
		r.t.Fatal(err)
	}
	return string(out), 0
}

func (r *judgedRun) resume(hooks string, args ...string) (string, int) {
	r.t.Helper()
	return r.hooked(hooks, append([]string{"resume", r.id}, args...)...)
}

func (r *judgedRun) head() string {
	r.t.Helper()
	return git(r.t, r.dir, "rev-parse", "refs/heads/"+r.branch)
}

// verified runs gogol verify, which must pass.
func (r *judgedRun) verified() string {
	r.t.Helper()
	out, code := r.hooked("", "verify", r.id, "--no-sandbox")
	if code != 0 || !strings.Contains(out, "verify: verified") {
		r.t.Fatalf("verify: exit %d\n%s", code, out)
	}
	return out
}

func (r *judgedRun) mustResume(hooks string, args ...string) string {
	r.t.Helper()
	out, code := r.resume(hooks, args...)
	if code != 0 {
		r.t.Fatalf("resume %v: exit %d\n%s", args, code, out)
	}
	return out
}

// Killed at each point of an attempt's end, then resumed without a
// decision: the run succeeds with one run commit and verifies.
func TestJudgeCrashPoints(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"attempt:judged:build", "attempt:published:build", "attempt:finished:build"} {
		t.Run(point, func(t *testing.T) {
			r := newJudgedRun(t, point+"=kill")
			if strings.HasSuffix(point, "judged:build") {
				if head := r.head(); git(t, r.dir, "rev-parse", "main") != head {
					t.Fatalf("branch moved before the commit step: %s", head)
				}
			}
			r.mustResume("")
			if n := git(t, r.dir, "rev-list", "--count", "main.."+r.branch); n != "1" {
				t.Errorf("run commits: %s", n)
			}
			r.verified()
		})
	}
}

// Killed before the judgement: interrupted as before, retried
// automatically because retry_safe, and verifies.
func TestJudgeCrashBeforeJudgement(t *testing.T) {
	t.Parallel()
	r := newJudgedRun(t, "attempt:prepared:build=kill")
	if r.head() != git(t, r.dir, "rev-parse", "main") {
		t.Fatal("the branch moved before the judgement")
	}
	r.mustResume("", "--kill-orphans")
	r.verified()
}

// The resume itself killed at each recovery point, then resumed again.
func TestJudgeRecoveryKilled(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"recover:orphans-killed", "recover:published:build", "recover:compared:build"} {
		t.Run(point, func(t *testing.T) {
			r := newJudgedRun(t, "attempt:judged:build=kill")
			if _, code := r.resume(point + "=kill"); code != -1 && point != "recover:orphans-killed" {
				t.Fatalf("resume was not killed at %s: %d", point, code)
			}
			r.mustResume("")
			if n := git(t, r.dir, "rev-list", "--count", "main.."+r.branch); n != "1" {
				t.Errorf("run commits: %s", n)
			}
			r.verified()
		})
	}
}

// A drift after the judgement: the task succeeds, the run fails with the
// changed file named, land is refused; restored, a plain resume succeeds.
func TestJudgeDrift(t *testing.T) {
	t.Parallel()
	r := newJudgedRun(t, "attempt:judged:build=kill")
	if err := os.WriteFile(filepath.Join(r.worktree, "README"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code := r.resume("")
	if code == 0 || !strings.Contains(out, "README") {
		t.Fatalf("resume over a drift: exit %d\n%s", code, out)
	}
	if out, code := r.hooked("", "land", r.id); code == 0 {
		t.Fatalf("land of a drifted run: %s", out)
	}
	out, code = r.resume("")
	if code != 2 || !strings.Contains(out, "README") {
		t.Fatalf("resume without restoring: exit %d\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(r.worktree, "README"), []byte("r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.mustResume("")
	r.verified()
}

// An outside commit after the judgement: branch_moved, not retried
// although retry_safe; --retry of the judged task is refused before the
// completion; a --retry afterwards runs on the moved branch and verifies.
func TestJudgeBranchMoved(t *testing.T) {
	t.Parallel()
	r := newJudgedRun(t, "attempt:judged:build=kill")
	if out, code := r.resume("", "--retry", "build"); code != 2 || !strings.Contains(out, "judged") {
		t.Fatalf("--retry before the completion: exit %d\n%s", code, out)
	}
	git(t, r.worktree, "-c", "user.name=op", "-c", "user.email=op@example.com", "commit", "-q", "--allow-empty", "-m", "outside")
	outside := r.head()
	out, _ := r.resume("")
	if !strings.Contains(out, "branch_moved") {
		t.Errorf("resume does not name the reason:\n%s", out)
	}
	st, _ := r.hooked("", "status", r.id)
	if !strings.Contains(st, "branch_moved") {
		t.Errorf("status:\n%s", st)
	}
	r.resume("")
	if r.head() != outside {
		t.Fatalf("branch at %s, want the outside commit", r.head())
	}
	r.mustResume("", "--retry", "build")
	// The retry commits on the moved branch (or records its head when the
	// tree is unchanged).
	git(t, r.dir, "merge-base", "--is-ancestor", outside, r.head())
	r.verified()
}

// P deleted before the commit step: commit_missing, the branch unchanged.
func TestJudgeCommitMissing(t *testing.T) {
	t.Parallel()
	r := newJudgedRun(t, "attempt:judged:build=kill")
	base := r.head()
	// The only new commit object is P: remove every unreachable object.
	git(t, r.dir, "-c", "gc.reflogExpire=now", "reflog", "expire", "--expire=now", "--all")
	git(t, r.dir, "prune", "--expire=now")
	out, _ := r.resume("")
	if !strings.Contains(out, "commit_missing") || r.head() != base {
		t.Errorf("resume: head %s\n%s", r.head(), out)
	}
}
