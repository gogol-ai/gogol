//go:build unix

package verify_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Adopted tasks in verification.

// dying is a store that stops accepting transitions: the orchestrator
// "dies" with a task Running.
type dying struct {
	engine.Store
	dead atomic.Bool
}

func (d *dying) Transition(ctx context.Context, t runmodel.Transition) (int64, error) {
	if d.dead.Load() {
		return 0, errors.New("injected storage failure")
	}
	return d.Store.Transition(ctx, t)
}

// RecordJudgement fails too: a dead store judges nothing.
func (d *dying) RecordJudgement(ctx context.Context, runID, taskID string, n int, record string, detail map[string]any, at time.Time) error {
	if d.dead.Load() {
		return errors.New("injected storage failure")
	}
	return d.Store.RecordJudgement(ctx, runID, taskID, n, record, detail, at)
}

// dieAfter runs real commands and kills the store once the named task's
// command has ended.
type dieAfter struct {
	task  string
	store *dying
}

func (d dieAfter) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	res, err := (&shell.Executor{}).Execute(ctx, req)
	if req.TaskID == d.task {
		d.store.dead.Store(true)
	}
	return res, err
}

// interrupted runs y in a worktree, dies while "publish" runs and resumes
// once: the probe of publish decides how the run ends.
func (f *fixture) interrupted(y string) engine.Result {
	f.t.Helper()
	f.id = engine.NewRunID(time.Now())
	base := git(f.t, f.top, "rev-parse", "HEAD")
	root := filepath.Join(f.state, "worktrees", f.id)
	if err := worktree.Create(context.Background(), f.top, root, worktree.Branch(f.id), base); err != nil {
		f.t.Fatal(err)
	}
	f.wt = &runmodel.Worktree{Root: root, Branch: worktree.Branch(f.id), BaseCommit: base}
	f.workDir = root
	data, err := os.ReadFile(filepath.Join(f.top, "wf.yaml"))
	if err != nil {
		f.t.Fatal(err)
	}
	w, err := workflowfile.Parse(strings.NewReader(string(data)))
	if y != "" {
		w, err = workflowfile.Parse(strings.NewReader(wfHeader + y))
	}
	if err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	src := runmodel.WorkflowSource{File: "wf.yaml", SHA256: hex.EncodeToString(sum[:])}
	s := f.store()
	defer s.Close()
	d := &dying{Store: s}
	eng := newEngine(d, map[string]engine.Executor{workflow.ExecutorShell: dieAfter{task: "publish", store: d}}, f.state, nil)
	if _, err := eng.RunFrom(context.Background(), f.id, w, f.workDir, f.wt, src); err == nil {
		f.t.Fatal("expected orchestration error")
	}
	res, err := newEngine(s, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, f.state, nil).
		Resume(context.Background(), f.id, engine.Decisions{})
	if err != nil {
		f.t.Fatal(err)
	}
	f.headSave = f.head()
	return res
}

const buildTask = `
  - id: build
    executor: shell
    command: "printf 'b\n' > b.txt"
    writes: ["b.txt"]
    checks:
      - {name: has, command: "test -s b.txt"}
`

// publishTask leaves a marker in its notes directory; its probe looks for
// the marker and counts its own runs in a file outside everything.
func publishTask(f *fixture, deps, probe string) string {
	if probe == "" {
		probe = `echo probed >> ` + filepath.Join(f.ext, "probes") + `; test -f "$GOGOL_ARTIFACT_DIR/published"`
	}
	return `
  - id: publish
    executor: shell
    ` + deps + `
    command: 'touch "$GOGOL_ARTIFACT_DIR/published"'
    done_if: {command: '` + probe + `'}
`
}

// adopted is a succeeded run with an anchored success (build) and an
// adopted task (publish), verified from the committed workflow.
func adopted(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "", map[string]string{"README": "r\n"})
	write(t, f.top, "wf.yaml", wfHeader+buildTask+publishTask(f, "depends_on: [build]", ""))
	git(t, f.top, "commit", "-q", "-am", "workflow")
	if res := f.interrupted(""); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	return f
}

func TestAdoptedRunVerifies(t *testing.T) {
	t.Parallel()
	f := adopted(t)
	before := f.dump()
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "adopted by its done_if probe (attempt 1); records match the journal; probe not re-run",
		"verify: verified", "not that the effect exists")
	if strings.Contains(out, "no final anchor") || strings.Contains(out, "judged tree") {
		t.Errorf("a missing anchor is reported for the adopted task:\n%s", out)
	}
	// One probe ran, in the resume; verify started none.
	if b, _ := os.ReadFile(filepath.Join(f.ext, "probes")); string(b) != "probed\n" {
		t.Errorf("probe runs: %q", b)
	}
	if f.dump() != before {
		t.Error("verify changed the records")
	}
}

func TestAdoptionWithoutProbeRecord(t *testing.T) {
	t.Parallel()
	f := adopted(t)
	f.exec(`UPDATE task_attempts SET probe = NULL WHERE run_id = ? AND task_id = 'publish'`, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "publish", "the journal records an adoption and the attempt stores no probe record")
}

func TestAdoptionRecordChanged(t *testing.T) {
	t.Parallel()
	f := adopted(t)
	f.exec(`UPDATE task_attempts SET probe = replace(probe, '"exit_code":0', '"exit_code":3') WHERE run_id = ? AND task_id = 'publish'`, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "an adopted attempt stores a probe that did not answer done", "the stored probe record disagrees with the adoption event")

	f = adopted(t)
	f.exec(`UPDATE task_attempts SET tree_sha256 = 'abc' WHERE run_id = ? AND task_id = 'publish'`, f.id)
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "an adoption carries no anchor, and the attempt's record names a tree")
}

// The probe's stored result and the task's state were edited; the journal
// has no adoption.
func TestProbeRecordEditedWithoutAdoption(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", map[string]string{"README": "r\n"})
	write(t, f.top, "wf.yaml", wfHeader+buildTask+publishTask(f, "depends_on: [build]", "exit 1"))
	git(t, f.top, "commit", "-q", "-am", "workflow")
	if res := f.interrupted(""); res.Status != runmodel.RunInterrupted {
		t.Fatalf("resume: %+v", res)
	}
	f.exec(`UPDATE task_attempts SET probe = replace(probe, 'not_done', 'done') WHERE run_id = ? AND task_id = 'publish'`, f.id)
	f.exec(`UPDATE task_runs SET state = 'succeeded' WHERE run_id = ? AND task_id = 'publish'`, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "publish", "the journal records no success or approval of this task")
}

func TestAdoptedProbeVsTrustedDefinitions(t *testing.T) {
	t.Parallel()
	t.Run("command differs", func(t *testing.T) {
		f := newFixture(t, "", map[string]string{"README": "r\n"})
		write(t, f.top, "wf.yaml", wfHeader+buildTask+publishTask(f, "depends_on: [build]", `test -f "$GOGOL_ARTIFACT_DIR/receipt"`))
		git(t, f.top, "commit", "-q", "-am", "workflow")
		ran := `test -f "$GOGOL_ARTIFACT_DIR/published"`
		if res := f.interrupted(buildTask + publishTask(f, "depends_on: [build]", ran)); res.Status != runmodel.RunSucceeded {
			t.Fatalf("resume: %+v", res)
		}
		rep, out := f.verify(verify.Request{})
		wantExit(t, rep, out, 1, "publish", "the adoption recorded another probe command than the trusted one",
			`GOGOL_ARTIFACT_DIR/published`, `GOGOL_ARTIFACT_DIR/receipt`, "definition done_if")
	})
	t.Run("no probe in the definitions", func(t *testing.T) {
		f := newFixture(t, "", map[string]string{"README": "r\n"})
		plain := "\n  - {id: publish, executor: shell, depends_on: [build], command: 'touch \"$GOGOL_ARTIFACT_DIR/published\"'}\n"
		write(t, f.top, "wf.yaml", wfHeader+buildTask+plain)
		git(t, f.top, "commit", "-q", "-am", "workflow")
		if res := f.interrupted(buildTask + publishTask(f, "depends_on: [build]", "")); res.Status != runmodel.RunSucceeded {
			t.Fatalf("resume: %+v", res)
		}
		rep, out := f.verify(verify.Request{})
		wantExit(t, rep, out, 1, "publish", "the trusted workflow gives this task no probe")
	})
}

// A run decided only by adoptions has no anchor: its records are checked,
// its tree is not covered.
func TestRunDecidedOnlyByAdoptions(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", map[string]string{"README": "r\n"})
	write(t, f.top, "wf.yaml", wfHeader+publishTask(f, "", ""))
	git(t, f.top, "commit", "-q", "-am", "workflow")
	if res := f.interrupted(""); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 2, "adopted by its done_if probe (attempt 1); records match the journal; probe not re-run",
		"the run recorded no final anchor: its only decisions are adoptions by done_if probes, which carry no anchor")
	if rep.Result() != runmodel.VerifyUnverifiable {
		t.Errorf("result %s", rep.Result())
	}
}

// The stored inputs of an adopted task are checked like those of any
// deciding attempt: its command and its probe received them.
func TestAdoptedTaskInputsChecked(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", map[string]string{"README": "r\n"})
	y := `
  - id: build
    executor: shell
    command: "printf 'v1\n' > version.txt"
    writes: ["version.txt"]
    outputs:
      files: {version: version.txt}
  - id: publish
    executor: shell
    depends_on: [build]
    inputs:
      version: build.files.version
    command: 'touch "$GOGOL_ARTIFACT_DIR/published"'
    done_if: {command: 'test -s "$GOGOL_INPUT_VERSION" && test -f "$GOGOL_ARTIFACT_DIR/published"'}
`
	write(t, f.top, "wf.yaml", wfHeader+y)
	git(t, f.top, "commit", "-q", "-am", "workflow")
	if res := f.interrupted(""); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "adopted by its done_if probe (attempt 1)", "verify: verified")
	t.Cleanup(func() {
		filepath.WalkDir(f.state, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0o755)
			}
			return nil
		})
	})
	var stored string
	if err := f.sqlDB().QueryRow(`SELECT path FROM task_outputs WHERE name = 'version'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(stored) {
		stored = filepath.Join(f.state, stored)
	}
	os.Chmod(filepath.Dir(stored), 0o755)
	os.Chmod(stored, 0o644)
	if err := os.WriteFile(stored, []byte("forged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "publish", "input version", "no longer matches its record")
}
