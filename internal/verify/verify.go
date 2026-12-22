//go:build unix

package verify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Store is what verify reads from the state directory, and the one write
// it makes: the run.verified event.
type Store interface {
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	TaskRuns(ctx context.Context, runID string) ([]runmodel.TaskRecord, error)
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	Checks(ctx context.Context, attemptID int64) ([]runmodel.CheckRecord, error)
	Inputs(ctx context.Context, attemptID int64) ([]runmodel.InputRecord, error)
	Outputs(ctx context.Context, attemptID int64) ([]runmodel.OutputRecord, error)
	Assumptions(ctx context.Context, runID, taskID string) ([]runmodel.Assumption, error)
	ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error)
	Lanes(ctx context.Context, runID string) ([]runmodel.LaneRecord, error)
	AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error
}

// Request is what the operator asked for.
type Request struct {
	RunID string
	// Dir is the current directory: verify runs git in the checkout that
	// contains it.
	Dir        string
	Workflow   string // --workflow FILE
	ExpectHead string // --expect-head, lowercase
	At         string // --at COMMIT
	Task       string // --task T
	// NoSandbox (--no-sandbox) runs the re-run checks unconfined, as the
	// run ran them: the sandbox probe is not called, and the
	// header and the run.verified event name the operator's choice.
	NoSandbox bool
}

// Executor runs the re-run checks: the shell executor.
type Executor interface {
	Execute(ctx context.Context, req executor.Request) (executor.Result, error)
}

// Deps are verify's collaborators.
type Deps struct {
	Store    Store
	StateDir string // absolute
	// Shell runs the re-run checks (the shell executor).
	Shell Executor
	// Repo is what verify does with git, Trees hashes working directories,
	// Setup runs the trusted setup and Sandbox is the OS sandbox. Now is
	// the time of the run.verified event and of the name of verify's
	// directory. All five are required: Verify and Gate panic, naming the
	// field, if one is nil. Sandbox's Check is not called when the request
	// has NoSandbox.
	Repo    Repo
	Trees   Trees
	Setup   Setup
	Sandbox Sandbox
	Now     func() time.Time
	Version string
	// Hook, if set, is called at named stages ("check" with the task and
	// check before each re-run, "append" before the record is appended).
	// A test seam.
	Hook func(stage, task, check string)
}

// complete panics, naming the field, when d lacks a collaborator: which one
// to use is the caller's choice, never verify's.
func (d Deps) complete() {
	for _, f := range []struct {
		name string
		nil  bool
	}{
		{"Store", d.Store == nil}, {"Shell", d.Shell == nil}, {"Repo", d.Repo == nil},
		{"Trees", d.Trees == nil}, {"Setup", d.Setup == nil}, {"Sandbox", d.Sandbox == nil},
		{"Now", d.Now == nil},
	} {
		if f.nil {
			panic("verify: Deps." + f.name + " is nil")
		}
	}
}

// Error is a refusal or a precondition that failed before anything was
// recomputed or recorded: exit code 2.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func refusef(format string, a ...any) error { return &Error{Msg: fmt.Sprintf(format, a...)} }

// ErrInterrupted is returned when the context was cancelled while verify
// recomputed: the temporary worktree is removed and nothing is recorded.
var ErrInterrupted = errors.New("verify was interrupted; nothing was recorded")

// verifier holds one verification.
type verifier struct {
	d Deps
	// git is d's Repo: the only way verify reaches git. trees, setup and
	// sb are d's Trees, Setup and Sandbox.
	git   Repo
	trees Trees
	setup Setup
	sb    Sandbox
	req   Request
	p     *Plan
	rep   *Report
	run   runmodel.RunRecord
	dir   string // <state>/verify/<run>/<stamp>-<pid>

	trusted   *workflow.Workflow
	snap      *workflow.Workflow
	decisions []Decision
	source    map[string]any // the run.verified workflow_source

	top, subdir, stateRel string
	target, targetSource  string
	sandboxName, noSB     string // mechanism, or "none" and why
	sandboxDisabled       bool   // --no-sandbox
	journalOK             bool
	journalHead           string
	expectMatched         bool
	defsMatch             bool

	tree   string
	hashes map[string]*snapshot.Snapshot

	// snapshot is the snapshot of the run's uncommitted worktree that is
	// the target, nil if none; w1 the worktree's hash before it
	// was built. wtGone: the run's worktree no longer exists; wtErr: it
	// exists but is not the worktree of the run's branch.
	snapshot *snapshotInfo
	w1       *snapshot.Snapshot
	wtGone   bool
	wtErr    error

	// gate is set for the gate of a squash or merge landing.
	gate *gateInfo

	// prep is what the temporary worktree's current clean checkout has of
	// the trusted setup, and setups how many setups ran.
	prep   prepared
	setups int
}

// snapshotInfo is a built snapshot: the commit, its parent (the branch
// tip), its git tree and the paths it changes in the working directory.
type snapshotInfo struct {
	commit, parent, tree string
	paths                []string
}

// Verify verifies a run. An *Error or ErrInterrupted means
// nothing was recorded; otherwise the report says what was found and
// whether the run.verified event was appended.
func Verify(ctx context.Context, d Deps, req Request) (*Report, error) {
	d.complete()
	run, err := getRun(ctx, d, req.RunID)
	if err != nil {
		return nil, err
	}
	release, err := rundir.Lock(d.StateDir, run.ID)
	if errors.Is(err, rundir.ErrOwned) {
		return nil, refusef("run %s is owned by a running gogol process; verify it when that process has ended", run.ID)
	}
	if err != nil {
		return nil, refusef("%v", err)
	}
	defer release()
	v, err := session(ctx, d, req, run)
	if err != nil {
		return nil, err
	}
	// 7. Recomputation in the temporary worktree.
	if v.target != "" {
		if err := v.recompute(ctx); err != nil {
			return nil, err
		}
	}
	// 8. The record.
	if err := v.record(ctx); err != nil {
		return nil, err
	}
	return v.rep, nil
}

func getRun(ctx context.Context, d Deps, id string) (runmodel.RunRecord, error) {
	run, err := d.Store.GetRun(ctx, id)
	if errors.Is(err, runmodel.ErrNotFound) {
		return run, refusef("run %q is not recorded", id)
	}
	if err != nil {
		return run, refusef("%v", err)
	}
	return run, nil
}

// session prepares a verification for a caller that holds the run's
// lock: everything is read first, then the journal, the trusted source,
// definitions, records and the target. Nothing is recorded.
func session(ctx context.Context, d Deps, req Request, run runmodel.RunRecord) (*verifier, error) {
	var err error
	v := &verifier{d: d, git: d.Repo, trees: d.Trees, setup: d.Setup, sb: d.Sandbox, req: req, run: run, hashes: map[string]*snapshot.Snapshot{},
		rep: &Report{RunID: run.ID, RunStatus: run.Status, Task: req.Task}}
	if m := run.Replay; m != nil {
		// What verify shows of a replayed run, first.
		v.rep.Replayed = true
		v.rep.Header = append(v.rep.Header, fmt.Sprintf("replayed from cassette %s (recorded run %s): agent work and reviews in this run are recordings; verify re-ran the checks on the replayed trees; nothing here shows that an agent did the work",
			m.Short(), m.SourceRun))
	}
	v.dir = filepath.Join(d.StateDir, "verify", run.ID, fmt.Sprintf("%s-%d", d.Now().UTC().Format("20060102T150405.000000000Z"), os.Getpid()))
	for _, sub := range []string{"logs", "notes", "inputs"} {
		if err := os.MkdirAll(filepath.Join(v.dir, sub), 0o700); err != nil {
			return nil, refusef("create %s: %v", v.dir, err)
		}
	}
	// 2. Read everything first.
	if v.p, err = load(ctx, d, run, v.dir); err != nil {
		return nil, refusef("read run %s: %v", run.ID, err)
	}
	v.decisions = Decisions(v.p.Events)
	v.snap = v.p.Snapshot
	if v.snap != nil {
		for _, t := range v.snap.Tasks {
			v.rep.Order = append(v.rep.Order, t.ID)
		}
	}
	if v.snap == nil {
		v.snap = &workflow.Workflow{}
		v.rep.Add(Item{What: "snapshot", Kind: KindMismatch, Detail: "the stored snapshot cannot be decoded: " + v.p.SnapshotErr,
			Contrib: Mismatch, Count: CountRecord})
	}
	// 3. The journal.
	v.checkJournal()
	// 4. The trusted source (and the repository it may come from).
	if err := v.resolveSource(ctx); err != nil {
		return nil, err
	}
	if req.Task != "" {
		_, inSnap := v.snap.Task(req.Task)
		_, inTrusted := v.trusted.Task(req.Task)
		if !inSnap && !inTrusted {
			return nil, refusef("task %q is not in the run's workflow", req.Task)
		}
	}
	// 5. Definitions and records, in memory.
	defs := CompareDefinitions(v.trusted, v.snap, req.Task)
	v.defsMatch = len(defs) == 0
	if v.defsMatch {
		v.rep.Header[len(v.rep.Header)-1] += ": snapshot matches"
	} else {
		v.rep.Header[len(v.rep.Header)-1] += fmt.Sprintf(": snapshot differs (%d)", len(defs))
	}
	v.rep.Add(defs...)
	v.rep.Add(CheckRecords(v.p, v.trusted, v.decisions, req.Task)...)
	v.rep.Add(LaneRecords(v.p, v.trusted, v.decisions, req.Task)...)
	for _, d := range v.decisions {
		if d.Adopted && v.p.States[d.Task] == runmodel.Succeeded && v.inTask(d.Task) {
			v.rep.Note("an adopted task rests on the answer its done_if probe gave during the resume: verify checks that the answer was recorded and chained, not that the effect exists")
			break
		}
	}
	// 6. Target.
	if err := v.prepareTarget(ctx); err != nil {
		return nil, err
	}
	return v, nil
}
