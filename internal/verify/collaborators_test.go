//go:build unix

package verify_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/verifyenv"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Verify's collaborators replaced: what it does with the answers of git,
// of a hashed tree, of a setup's command and of the sandbox.

// noWorktree is the Repo that runs git, except that the temporary
// worktree cannot be made.
type noWorktree struct {
	verify.Repo
	removed int
}

func (r *noWorktree) AddDetached(context.Context, string, string, string) error {
	return errors.New("no space left on device")
}

func (r *noWorktree) RemoveDetached(ctx context.Context, top, path string) error {
	r.removed++
	return r.Repo.RemoveDetached(ctx, top, path)
}

// Verify reaches git through its Repo: one that cannot make the temporary
// worktree refuses the verification, and nothing is left to remove.
func TestVerifyRefusesWithoutItsWorktree(t *testing.T) {
	t.Parallel()
	f := newFixture(t, procsWF, nil)
	if res := f.run("", nil); res.Status != "succeeded" {
		t.Fatalf("run: %+v", res)
	}
	repo := &noWorktree{Repo: verifyenv.Repo()}
	_, _, err := f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) { d.Repo = repo })
	var ve *verify.Error
	if !errors.As(err, &ve) || !strings.Contains(err.Error(), "create the temporary worktree: no space left on device") {
		t.Fatalf("err = %v", err)
	}
	if repo.removed != 0 {
		t.Errorf("removed a worktree that was not made: %d", repo.removed)
	}
	if f.worktreeListed() {
		t.Error("temporary worktree left")
	}
}

// brokenTrees hashes as package guard does until fail is set.
type brokenTrees struct {
	mu    sync.Mutex
	fail  error
	scans int
}

func (b *brokenTrees) Scan(ctx context.Context, workDir, stateDir string) (*guard.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.scans++
	if b.fail != nil {
		return nil, b.fail
	}
	return guard.Scan(ctx, workDir, stateDir)
}

func (b *brokenTrees) LoadSnapshot(path string) (*guard.Snapshot, error) { return guard.LoadFile(path) }

// Verify hashes trees through its Trees: a tree that cannot be hashed is
// an error of the verification, not a mismatch.
func TestVerifyHashesThroughItsTrees(t *testing.T) {
	t.Parallel()
	f := newFixture(t, procsWF, nil)
	if res := f.run("", nil); res.Status != "succeeded" {
		t.Fatalf("run: %+v", res)
	}
	trees := &brokenTrees{}
	rep, out, err := f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) { d.Trees = trees })
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0)
	if trees.scans == 0 {
		t.Fatal("verify hashed no tree through its Trees")
	}
	trees = &brokenTrees{fail: errors.New("input/output error")}
	_, _, err = f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) { d.Trees = trees })
	if err == nil || !strings.Contains(err.Error(), "input/output error") {
		t.Fatalf("err = %v", err)
	}
	if f.worktreeListed() {
		t.Error("temporary worktree left")
	}
}

// fakeBox is a sandbox that confines nothing: it answers the probe with
// err, names itself, and records what a policy was built from.
type fakeBox struct {
	mu       sync.Mutex
	err      error
	homeErr  error
	git      *verify.SandboxGit
	found    []string
	expanded []string
}

func (b *fakeBox) Check() error      { return b.err }
func (b *fakeBox) Mechanism() string { return "fakebox" }

func (b *fakeBox) FindGit(_ context.Context, dir string) *verify.SandboxGit {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.found = append(b.found, dir)
	return b.git
}

func (b *fakeBox) ExpandHome(path string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expanded = append(b.expanded, path)
	if b.homeErr != nil {
		return "", b.homeErr
	}
	return strings.Replace(path, "~/", "/home/fake/", 1), nil
}

// The header and the checks' confinement follow verify's Sandbox: its
// probe decides whether the checks are confined, and its name is the one
// reported.
func TestVerifyAsksItsSandbox(t *testing.T) {
	t.Parallel()
	f := newFixture(t, procsWF, nil)
	if res := f.run("", nil); res.Status != "succeeded" {
		t.Fatalf("run: %+v", res)
	}
	var sh *sandboxBreaks
	with := func(box *fakeBox) func(*verify.Deps) {
		return func(d *verify.Deps) {
			sh = &sandboxBreaks{}
			d.Shell, d.Sandbox = sh, box
		}
	}
	// The sandbox works: the checks are confined, and the one that breaks
	// under it diverges.
	rep, out, err := f.verifyWith(context.Background(), verify.Request{}, with(&fakeBox{}))
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 1, "Sandbox: fakebox", "diverged")
	if sh.confined.Load() == 0 {
		t.Errorf("no check was confined:\n%s", out)
	}
	// It does not: the checks run unconfined, and the header says why.
	rep, out, err = f.verifyWith(context.Background(), verify.Request{}, with(&fakeBox{err: errors.New("fakebox is not installed")}))
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0, "Sandbox: none", "none (fakebox is not installed): checks ran unconfined")
	if sh.confined.Load() != 0 {
		t.Errorf("confined %d checks without a sandbox:\n%s", sh.confined.Load(), out)
	}
}

// fakeSetup stands for the setup's command: it prepares nothing, answers
// as told and records what it was asked.
type fakeSetup struct {
	mu       sync.Mutex
	beginErr error
	result   func(verify.SetupRequest) verify.SetupResult
	begun    []verify.SetupCheckout
	ran      []verify.SetupRequest
}

func (s *fakeSetup) Begin(_ context.Context, c verify.SetupCheckout, _ string) (verify.SetupStart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begun = append(s.begun, c)
	if s.beginErr != nil {
		return verify.SetupStart{}, s.beginErr
	}
	return verify.SetupStart{Handle: s}, nil
}

func (s *fakeSetup) Run(_ context.Context, r verify.SetupRequest, st verify.SetupStart) verify.SetupResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.Handle != any(s) {
		return verify.SetupResult{NotStarted: true, Error: "not the start that Begin returned"}
	}
	s.ran = append(s.ran, r)
	return s.result(r)
}

func setupOK(verify.SetupRequest) verify.SetupResult {
	return verify.SetupResult{Succeeded: true, Took: 1500 * time.Millisecond}
}

// The trusted setup runs through verify's Setup: the command in the
// workflow does not start, and a checkout the Setup calls prepared is
// one its checks run on.
func TestVerifySetsUpThroughItsSetup(t *testing.T) {
	t.Parallel()
	f := newSetupFixture(t, "", setupWFTasks, makesDeps)
	f.mustRun()
	fs := &fakeSetup{result: setupOK}
	rep, out, err := f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) { d.Setup = fs })
	if err != nil {
		t.Fatal(err)
	}
	// Nothing made deps/ready, so the checks that need it diverge.
	wantExit(t, rep, out, 1, "diverged")
	if f.ran("verify", "") != 0 {
		t.Errorf("the setup's command ran %d times:\n%s", f.ran("verify", ""), out)
	}
	if len(fs.begun) != 2 || len(fs.ran) != 2 {
		t.Fatalf("begun %d, ran %d", len(fs.begun), len(fs.ran))
	}
	for _, r := range fs.ran {
		if r.For != workflow.SetupForVerify || r.RunID != f.id || r.Setup == nil || r.Setup.Command != f.command() ||
			r.Checkout.Root != fs.begun[0].Root || r.Policy != nil {
			t.Errorf("request = %+v", r)
		}
	}
	for _, it := range rows(rep, "setup", false) {
		if it.Kind != verify.KindOK || it.Now != "1.5s" {
			t.Errorf("setup row = %+v", it)
		}
	}
	// A Setup that refuses the checkout: its checks could not run.
	fs = &fakeSetup{beginErr: errors.New("the checkout cannot be hashed"), result: setupOK}
	rep, out, err = f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) { d.Setup = fs })
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 2, "the checkout cannot be hashed", "could not run (setup)")
	if len(fs.ran) != 0 {
		t.Errorf("ran a setup that was refused: %d", len(fs.ran))
	}
}

// With the sandbox on, the setup's policy is built from verify's Sandbox:
// the repository it finds around the temporary worktree and the writable
// paths it expands.
func TestSetupPolicyFromItsSandbox(t *testing.T) {
	t.Parallel()
	f := newSetupFixture(t, "  sandbox_write: [\"~/.cache/tool\"]\n", setupWFTasks, makesDeps)
	f.mustRun()
	g := &verify.SandboxGit{}
	box := &fakeBox{git: g}
	fs := &fakeSetup{result: setupOK}
	deps := func(d *verify.Deps) {
		d.Shell, d.Sandbox, d.Setup = &sandboxBreaks{}, box, fs
	}
	if _, _, err := f.verifyWith(context.Background(), verify.Request{}, deps); err != nil {
		t.Fatal(err)
	}
	if len(fs.ran) == 0 {
		t.Fatal("no setup ran")
	}
	pol := fs.ran[0].Policy
	if pol == nil || pol.Git != g || pol.WorkDir != fs.begun[0].Root || pol.StateDir != f.state {
		t.Fatalf("policy = %+v", pol)
	}
	if len(box.found) == 0 || box.found[0] != fs.begun[0].Root {
		t.Errorf("FindGit asked about %v, the worktree is %s", box.found, fs.begun[0].Root)
	}
	found := false
	for _, w := range pol.Write {
		found = found || w == "/home/fake/.cache/tool"
	}
	if !found {
		t.Errorf("writable paths = %v", pol.Write)
	}
	// A path that cannot be expanded fails the setup before it starts.
	box = &fakeBox{git: g, homeErr: errors.New("no home directory")}
	fs = &fakeSetup{result: setupOK}
	rep, out, err := f.verifyWith(context.Background(), verify.Request{}, deps)
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 2, "sandbox: no home directory", "could not run (setup)")
	if len(fs.begun) != 0 || len(fs.ran) != 0 {
		t.Errorf("begun %d, ran %d", len(fs.begun), len(fs.ran))
	}
}

// The run.verified event and verify's directory carry the time of its Now.
func TestVerifyRecordsTheTimeOfItsNow(t *testing.T) {
	t.Parallel()
	f := newFixture(t, procsWF, nil)
	if res := f.run("", nil); res.Status != "succeeded" {
		t.Fatalf("run: %+v", res)
	}
	at := time.Date(2031, 2, 3, 4, 5, 6, 789, time.UTC)
	if _, _, err := f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) {
		d.Now = func() time.Time { return at }
	}); err != nil {
		t.Fatal(err)
	}
	s := f.store()
	defer s.Close()
	es, err := s.ChainEntries(context.Background(), f.id)
	if err != nil || len(es) == 0 {
		t.Fatalf("journal: %d entries, %v", len(es), err)
	}
	last := es[len(es)-1]
	if got, err := time.Parse(time.RFC3339Nano, last.At); err != nil || !got.Equal(at) {
		t.Errorf("the last event is at %q (%v), want %s", last.At, err, at)
	}
	p, _ := f.lastEvent(runmodel.EventVerified)
	if logs, _ := p["logs"].(string); !strings.Contains(logs, "/20310203T040506.000000789Z-") {
		t.Errorf("logs = %q", logs)
	}
}

// Which collaborator to use is the caller's choice: verify names no
// default, and says which field is missing.
func TestDepsWithoutACollaboratorPanic(t *testing.T) {
	full := verifyenv.Fill(verify.Deps{Store: struct{ verify.Store }{}, Shell: &shell.Executor{}})
	for field, d := range map[string]verify.Deps{
		"Repo":    func() verify.Deps { d := full; d.Repo = nil; return d }(),
		"Trees":   func() verify.Deps { d := full; d.Trees = nil; return d }(),
		"Setup":   func() verify.Deps { d := full; d.Setup = nil; return d }(),
		"Sandbox": func() verify.Deps { d := full; d.Sandbox = nil; return d }(),
		"Now":     func() verify.Deps { d := full; d.Now = nil; return d }(),
	} {
		func() {
			defer func() {
				if got, want := recover(), "verify: Deps."+field+" is nil"; got != want {
					t.Errorf("without %s: panic %v, want %q", field, got, want)
				}
			}()
			_, _ = verify.Verify(context.Background(), d, verify.Request{})
		}()
	}
}
