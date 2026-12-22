//go:build unix

package verifyenv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The policy verify asks for is the one the command is confined by: every
// field arrives, and no policy stays no policy.
func TestSandboxPolicy(t *testing.T) {
	if got := sandboxPolicy(nil); got != nil {
		t.Errorf("no policy became %+v", got)
	}
	got := sandboxPolicy(&verify.SandboxPolicy{WorkDir: "/w", StateDir: "/s", Write: []string{"/a", "/b"},
		Git: &verify.SandboxGit{Dir: "/w/.git", Common: "/r/.git", HeadRef: "refs/heads/x"}})
	want := &sandbox.Policy{WorkDir: "/w", StateDir: "/s", Write: []string{"/a", "/b"},
		Git: &sandbox.Git{Dir: "/w/.git", Common: "/r/.git", HeadRef: "refs/heads/x"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("policy = %+v, want %+v", got, want)
	}
	if got := sandboxPolicy(&verify.SandboxPolicy{WorkDir: "/w"}); got.Git != nil {
		t.Errorf("no repository became %+v", got.Git)
	}
}

// A directory outside every repository has no repository to describe.
func TestFindGitOutsideARepository(t *testing.T) {
	if g := Sandbox().FindGit(context.Background(), t.TempDir()); g != nil {
		t.Errorf("FindGit = %+v", g)
	}
}

// The setup's command runs in the checkout Begin hashed, and its result
// says what verify asks of it.
func TestSetup(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir, logs := t.TempDir(), t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "base"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	co := verify.SetupCheckout{Root: dir, Dir: dir, StateDir: filepath.Join(dir, ".gogol")}
	run := func(command string, st verify.SetupStart) verify.SetupResult {
		return Setup().Run(context.Background(), verify.SetupRequest{
			Setup: &workflow.Setup{Command: command, Timeout: time.Minute}, Checkout: co,
			RunID: "r", For: workflow.SetupForVerify, LaneTask: "lane", Environ: []string{"PATH=" + os.Getenv("PATH"), "GIVEN=yes"},
			StdoutPath: filepath.Join(logs, "out"), StderrPath: filepath.Join(logs, "err"),
		}, st)
	}
	st, err := Setup().Begin(context.Background(), co, "")
	if err != nil {
		t.Fatal(err)
	}
	res := run(`echo "$GOGOL_SETUP_FOR $GOGOL_LANE_TASK $GOGOL_RUN_ID $GIVEN"; echo warn >&2`, st)
	if !res.Succeeded || res.Changed || res.NotStarted || res.Error != "" || res.Took <= 0 {
		t.Errorf("result = %+v", res)
	}
	for name, want := range map[string]string{"out": "verify lane r yes\n", "err": "warn\n"} {
		if b, err := os.ReadFile(filepath.Join(logs, name)); err != nil || string(b) != want {
			t.Errorf("%s = %q (%v), want %q", name, b, err, want)
		}
	}
	if res := run("exit 3", st); res.Succeeded || res.Changed || res.NotStarted || res.Error == "" {
		t.Errorf("failed: %+v", res)
	}
	// A start this adapter did not make has nothing to compare with.
	if res := run("echo ran > ran", verify.SetupStart{}); res.Succeeded || !res.NotStarted || res.Error == "" {
		t.Errorf("foreign start: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("the command ran without a start")
	}
	if res := run("echo made > made", st); res.Succeeded || !res.Changed || res.NotStarted || res.Error == "" {
		t.Errorf("changed the checkout: %+v", res)
	}
}
