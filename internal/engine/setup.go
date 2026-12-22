package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/hook"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// SetupRecord is one setup of a run as its journal records it.
type SetupRecord struct {
	// ID is the sequence number of the setup's EventSetupStarted.
	ID int64     `json:"id"`
	At time.Time `json:"at"`
	// For is the kind of checkout (workflow.SetupFor*); LaneTask,
	// Generation and Candidate complete its identity.
	For        string `json:"for"`
	LaneTask   string `json:"lane_task,omitempty"`
	Generation int    `json:"lane_generation,omitempty"`
	Candidate  string `json:"candidate,omitempty"`
	// BaseTree is the hash of the checkout as made, BaseCommit the commit
	// it was made from and Manifest the file listing that tree, relative
	// to the state directory ("" for a temporary checkout).
	BaseTree   string `json:"base_tree,omitempty"`
	BaseCommit string `json:"base_commit,omitempty"`
	Manifest   string `json:"manifest,omitempty"`
	// Checkout is the top of the checkout.
	Checkout string `json:"checkout,omitempty"`
	// Stdout and Stderr are the command's logs, relative to the state
	// directory.
	Stdout string `json:"stdout,omitempty"`
	Stderr string `json:"stderr,omitempty"`
	// The command's process group, once recorded.
	PGID      int    `json:"pgid,omitempty"`
	ProcStart string `json:"-"`
	Marker    string `json:"-"`
	// Finished: the journal holds the setup's end; the fields below are
	// its.
	Finished   bool         `json:"finished"`
	Result     SetupOutcome `json:"result,omitempty"`
	ExitCode   *int         `json:"exit_code,omitempty"`
	DurationMS int64        `json:"duration_ms,omitempty"`
	Tree       string       `json:"tree,omitempty"`
	Changed    []string     `json:"changed,omitempty"`
	Refused    []string     `json:"refused,omitempty"`
	Error      string       `json:"error,omitempty"`
}

// OK reports whether the setup finished and prepared its checkout.
func (s SetupRecord) OK() bool { return s.Finished && s.Result == SetupOK }

// Duration is how long the setup took.
func (s SetupRecord) Duration() time.Duration { return time.Duration(s.DurationMS) * time.Millisecond }

// sameCheckout reports whether s and o are setups of one checkout.
func (s SetupRecord) sameCheckout(o SetupRecord) bool {
	return s.For == o.For && s.LaneTask == o.LaneTask && s.Generation == o.Generation && s.Candidate == o.Candidate
}

// Setups reads the setups of a run from its journal, in order.
func Setups(evs []runmodel.EventRecord) []SetupRecord {
	var out []SetupRecord
	at := map[int64]int{}
	for _, ev := range evs {
		switch ev.Type {
		case runmodel.EventSetupStarted:
			var r SetupRecord
			_ = json.Unmarshal([]byte(ev.Payload), &r)
			r.ID, r.At, r.Finished = ev.Seq, ev.At, false
			at[ev.Seq] = len(out)
			out = append(out, r)
		case runmodel.EventSetupProcess:
			var p struct {
				SetupID   int64  `json:"setup_id"`
				PGID      int    `json:"pgid"`
				StartTime string `json:"start_time"`
				Marker    string `json:"marker"`
			}
			_ = json.Unmarshal([]byte(ev.Payload), &p)
			if i, ok := at[p.SetupID]; ok {
				out[i].PGID, out[i].ProcStart, out[i].Marker = p.PGID, p.StartTime, p.Marker
			}
		case runmodel.EventSetupFinished:
			var f struct {
				SetupID    int64        `json:"setup_id"`
				Result     SetupOutcome `json:"result"`
				ExitCode   *int         `json:"exit_code"`
				DurationMS int64        `json:"duration_ms"`
				Tree       string       `json:"tree"`
				Changed    []string     `json:"changed"`
				Refused    []string     `json:"refused"`
				Error      string       `json:"error"`
			}
			_ = json.Unmarshal([]byte(ev.Payload), &f)
			if i, ok := at[f.SetupID]; ok {
				r := &out[i]
				r.Finished, r.Result, r.ExitCode, r.DurationMS = true, f.Result, f.ExitCode, f.DurationMS
				r.Tree, r.Changed, r.Refused, r.Error = f.Tree, f.Changed, f.Refused, f.Error
			}
		}
	}
	return out
}

// RunSetup returns the last setup of the run's own worktree (or of a
// replay's), which gogol status shows; ok is false when there is none.
func RunSetup(recs []SetupRecord) (SetupRecord, bool) {
	for i := len(recs) - 1; i >= 0; i-- {
		if r := recs[i]; r.For == workflow.SetupForRun || r.For == workflow.SetupForReplay {
			return r, true
		}
	}
	return SetupRecord{}, false
}

// setupTarget is one checkout to prepare.
type setupTarget struct {
	kind       string // workflow.SetupFor*
	task       string // the lane task; "" for the run's worktree
	generation int
	candidate  string
	checkout   SetupCheckout
	// commit is the commit the checkout was made from.
	commit string
	// persistent: the checkout outlives the setup (the run's worktree, a
	// lane), so its base is recorded and a successful setup is not
	// repeated. A temporary one is made clean each time.
	persistent bool
}

func (t setupTarget) record() SetupRecord {
	return SetupRecord{For: t.kind, LaneTask: t.task, Generation: t.generation, Candidate: t.candidate}
}

// name is the target's name in file names: "run", "lane-api", ...
func (t setupTarget) name() string {
	if t.task != "" {
		return t.kind + "-" + t.task
	}
	return t.kind
}

// setupOutcome is what a caller learns of a setup.
type setupOutcome struct {
	// skipped: the checkout is prepared already; nothing ran.
	skipped bool
	res     SetupResult
	rec     SetupRecord
}

func (o setupOutcome) ok() bool { return o.skipped || o.res.Succeeded() }

// message is the failure for a person: what happened and where the logs are.
func (o setupOutcome) message(stateDir string) string {
	msg := "setup: " + o.res.Error
	if o.rec.Stdout != "" && !o.res.NotStarted {
		msg += fmt.Sprintf(" (logs: %s, %s)", filepath.Join(stateDir, o.rec.Stdout), filepath.Join(stateDir, o.rec.Stderr))
	}
	return msg
}

// setupRunner prepares checkouts (execution.setup): the run's worktree
// before its first task and each lane before its task, and on resume it
// finds and closes the setups an orchestrator left unfinished. It holds
// only what it uses of the engine; e.setups() builds it.
type setupRunner struct {
	store     setupStore
	stateDir  string
	log       *slog.Logger
	clock     Clock
	lookupEnv func(string) (string, bool)
	// cmd prepares a checkout; procs says what a crashed orchestrator's
	// setup left running, and stops it.
	cmd   SetupCommand
	procs Processes
}

// setupStore is what setups read and record: the journal, with its setup
// events, and the status of a run whose own setup failed.
type setupStore interface {
	Journal
	SetRunStatus(ctx context.Context, runID string, status runmodel.RunStatus, at time.Time) error
}

func (e *Engine) setups() *setupRunner {
	return &setupRunner{store: e.store, stateDir: e.stateDir, log: e.log, clock: e.clock, lookupEnv: e.lookupEnv,
		cmd: e.setupCmd, procs: e.procs}
}

// prepareCheckout runs the run's setup in one checkout, journaled: the
// start is committed before the command starts, the process group before
// it is released, and the end after the checkout was compared. A
// persistent checkout that a recorded setup prepared is skipped; one with
// a recorded base must still have it. The error is fatal: the journal
// could not be read or written.
func (su *setupRunner) prepareCheckout(ctx context.Context, runID string, st *workflow.Setup, t setupTarget) (setupOutcome, error) {
	pctx := context.WithoutCancel(ctx)
	ss := su.store
	evs, err := su.store.Events(pctx, runID)
	if err != nil {
		return setupOutcome{}, fmt.Errorf("load the journal for the setup: %w", err)
	}
	me := t.record()
	var base *SetupBase
	n := 1
	for _, r := range Setups(evs) {
		if r.For == t.kind && r.LaneTask == t.task {
			n++
		}
		if !t.persistent || !r.sameCheckout(me) {
			continue
		}
		if r.OK() {
			return setupOutcome{skipped: true, rec: r}, nil
		}
		if base == nil && r.BaseTree != "" {
			b := SetupBase{Tree: r.BaseTree, Commit: r.BaseCommit}
			if r.Manifest != "" {
				b.Manifest = filepath.Join(su.stateDir, r.Manifest)
			}
			base = &b
		}
	}
	dir := filepath.Join("runs", runID, "setup")
	manifestRel := ""
	if t.persistent {
		manifestRel = filepath.Join(dir, t.name()+baseSuffix(t)+".base.json")
	}
	logBase := filepath.Join(dir, fmt.Sprintf("%s.%d", t.name(), n))
	rec := me
	rec.Checkout, rec.Stdout, rec.Stderr = t.checkout.Root, logBase+".stdout.log", logBase+".stderr.log"

	manifest := ""
	if manifestRel != "" {
		manifest = filepath.Join(su.stateDir, manifestRel)
	}
	start, berr := su.cmd.Begin(pctx, t.checkout, base, t.commit, manifest)
	if berr == nil {
		rec.BaseTree, rec.BaseCommit = start.Base.Tree, start.Base.Commit
		if start.Base.Manifest != "" {
			if rel, err := filepath.Rel(su.stateDir, start.Base.Manifest); err == nil {
				rec.Manifest = rel
			}
		}
	} else if base != nil {
		rec.BaseTree, rec.BaseCommit = base.Tree, base.Commit
	}
	detail := map[string]any{"for": rec.For, "checkout": rec.Checkout, "stdout": rec.Stdout, "stderr": rec.Stderr}
	for k, v := range map[string]string{"lane_task": rec.LaneTask, "candidate": rec.Candidate,
		"base_tree": rec.BaseTree, "base_commit": rec.BaseCommit, "manifest": rec.Manifest} {
		if v != "" {
			detail[k] = v
		}
	}
	if rec.Generation > 0 {
		detail["lane_generation"] = rec.Generation
	}
	// Committed before the command starts: no setup ever ran in a checkout
	// whose base is not recorded.
	id, err := ss.RecordSetup(pctx, runID, t.task, runmodel.EventSetupStarted, detail, su.clock.Now())
	if err != nil {
		return setupOutcome{}, fmt.Errorf("journal %s: %w", runmodel.EventSetupStarted, err)
	}
	rec.ID = id
	hook.At("setup:started:" + t.kind)

	var res SetupResult
	if berr != nil {
		now := su.clock.Now()
		res = SetupResult{Outcome: SetupError, Error: berr.Error(), Started: now, Finished: now, NotStarted: true}
	} else {
		res = su.cmd.Run(ctx, SetupRequest{
			Setup: st, Checkout: t.checkout, RunID: runID, For: t.kind, LaneTask: t.task,
			Environ:    rules.ResolveEnv(st.Env, su.lookupEnv),
			StdoutPath: filepath.Join(su.stateDir, rec.Stdout), StderrPath: filepath.Join(su.stateDir, rec.Stderr),
			Started: func(p executor.Process) error {
				marker := ""
				if p.Marker != "" {
					if rel, err := filepath.Rel(su.stateDir, p.Marker); err == nil {
						marker = rel
					}
				}
				// A process that could not be recorded would be
				// undetectable after a crash: the command does not run.
				_, err := ss.RecordSetup(pctx, runID, t.task, runmodel.EventSetupProcess,
					map[string]any{"setup_id": id, "pgid": p.PGID, "start_time": p.StartTime, "marker": marker}, su.clock.Now())
				return err
			},
			OnOutput: func() { hook.At("setup:running:" + t.kind) },
			Now:      su.clock.Now,
		}, start)
	}
	fin := map[string]any{"setup_id": id, "result": string(res.Outcome), "duration_ms": res.Duration().Milliseconds()}
	if res.ExitCode != nil {
		fin["exit_code"] = *res.ExitCode
	}
	switch {
	case res.Outcome == SetupRefused:
		fin["refused"] = start.RefusedPaths
	case res.ChangedTotal > 0:
		fin["changed"] = res.ChangedPaths
	case res.Tree != "":
		fin["tree"] = res.Tree
	}
	if !res.Succeeded() {
		fin["error"] = res.Error
		fin["error_class"] = string(executor.ClassSetupFailed)
	}
	if _, err := ss.RecordSetup(pctx, runID, t.task, runmodel.EventSetupFinished, fin, su.clock.Now()); err != nil {
		return setupOutcome{}, fmt.Errorf("journal %s: %w", runmodel.EventSetupFinished, err)
	}
	hook.At("setup:finished:" + t.kind)
	rec.Finished, rec.Result, rec.ExitCode, rec.DurationMS = true, res.Outcome, res.ExitCode, res.Duration().Milliseconds()
	rec.Tree, rec.Changed, rec.Error = res.Tree, res.ChangedPaths, res.Error
	if res.Outcome == SetupRefused {
		rec.Refused = start.RefusedPaths
	}
	if res.Succeeded() {
		su.log.Info("setup finished", "run", runID, "for", t.kind, "lane_task", t.task, "duration", res.Duration().Round(time.Millisecond))
	} else {
		su.log.Warn("setup did not succeed", "run", runID, "for", t.kind, "lane_task", t.task, "result", string(res.Outcome), "error", res.Error)
	}
	return setupOutcome{res: res, rec: rec}, nil
}

// baseSuffix tells the base manifests of a lane task's generations apart.
func baseSuffix(t setupTarget) string {
	if t.generation > 0 {
		return fmt.Sprintf(".g%d", t.generation)
	}
	return ""
}

// SetupFailure is a run that failed, or was cancelled, in the setup of its
// own worktree: no task started.
type SetupFailure struct {
	// For is the kind of checkout: workflow.SetupForRun or SetupForReplay.
	For string
	// Result is the setup's result (SetupFailed, SetupRefused, ...) and
	// Error what happened.
	Result SetupOutcome
	Error  string
	// Stdout and Stderr are the command's logs; empty when it never
	// started.
	Stdout, Stderr string
	// Worktree is the checkout it ran in, kept as the setup left it.
	Worktree string
}

// setupKind is the kind of the run's own checkout.
func setupKind(run runmodel.RunRecord) string {
	if run.Replay != nil {
		return workflow.SetupForReplay
	}
	return workflow.SetupForRun
}

// runSetupPending reports whether the run's own worktree still needs its
// setup: the workflow has one, the run has a worktree, and the journal
// holds no successful setup of it.
func runSetupPending(run runmodel.RunRecord, wf *workflow.Workflow, evs []runmodel.EventRecord) bool {
	if wf == nil || wf.Setup == nil || run.Worktree == nil {
		return false
	}
	kind := setupKind(run)
	for _, r := range Setups(evs) {
		if r.For == kind && r.OK() {
			return false
		}
	}
	return true
}

// prepareRun prepares the run's own worktree before any task.
// It returns nil when the worktree is prepared, now or before, or needs no
// setup. Otherwise the run was ended, failed or cancelled with the setup,
// and the result says why; no task has started.
func (su *setupRunner) prepareRun(ctx context.Context, run runmodel.RunRecord, wf *workflow.Workflow, workDir string) (*Result, error) {
	if wf.Setup == nil || run.Worktree == nil {
		return nil, nil
	}
	pctx := context.WithoutCancel(ctx)
	wt := run.Worktree
	out, err := su.prepareCheckout(ctx, run.ID, wf.Setup, setupTarget{
		kind:       setupKind(run),
		checkout:   SetupCheckout{Root: wt.Root, Dir: workDir, StateDir: su.stateDir},
		commit:     wt.BaseCommit,
		persistent: true,
	})
	if err != nil {
		return nil, err
	}
	if out.ok() {
		return nil, nil
	}
	status := runmodel.RunFailed
	if out.res.Outcome == SetupCancelled {
		status = runmodel.RunCancelled
	}
	if err := su.store.SetRunStatus(pctx, run.ID, status, su.clock.Now()); err != nil {
		return nil, fmt.Errorf("persist run status: %w", err)
	}
	f := &SetupFailure{For: out.rec.For, Result: out.res.Outcome, Error: out.res.Error, Worktree: wt.Root}
	if !out.res.NotStarted {
		f.Stdout, f.Stderr = filepath.Join(su.stateDir, out.rec.Stdout), filepath.Join(su.stateDir, out.rec.Stderr)
	}
	return &Result{RunID: run.ID, Status: status, Setup: f}, nil
}

// lanePrepared reports whether the journal holds a successful setup of the
// lane of task in generation gen.
func lanePrepared(setups []SetupRecord, task string, gen int) bool {
	for _, r := range setups {
		if r.For == workflow.SetupForLane && r.LaneTask == task && r.Generation == gen && r.OK() {
			return true
		}
	}
	return false
}

// prepareLane prepares the lane an attempt of task is about to work in. It
// reports failed with the attempt's result when the lane is not prepared:
// the attempt ends before its program starts, with class setup_failed
// however the setup ended (failed, cancelled), and is neither counted nor
// retried by gogol.
func (su *setupRunner) prepareLane(ctx context.Context, runID string, st *workflow.Setup, task workflow.Task, ls laneStart) (executor.Result, bool) {
	out, err := su.prepareCheckout(ctx, runID, st, setupTarget{
		kind: workflow.SetupForLane, task: task.ID, generation: ls.lane.Generation,
		checkout:   SetupCheckout{Root: ls.lane.Path, Dir: ls.workDir, StateDir: su.stateDir},
		commit:     ls.lane.Base,
		persistent: true,
	})
	if err != nil {
		now := su.clock.Now()
		return executor.Result{Outcome: executor.OutcomeInfraError, StartedAt: now, FinishedAt: now, NotStarted: true,
			Error: "the lane's setup could not be recorded, so the task did not run: " + err.Error()}, true
	}
	if out.ok() {
		return executor.Result{}, false
	}
	res := executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassSetupFailed, NotStarted: true,
		StartedAt: out.res.Started, FinishedAt: out.res.Finished, Error: out.message(su.stateDir)}
	if out.res.Outcome == SetupCancelled {
		// Cancelled, and still an attempt that ended in its setup: the
		// class says so, and with it that no agent ran.
		res.Outcome = executor.OutcomeCancelled
	}
	return res, true
}

// SetupOrphan is a process group a setup left when its orchestrator ended.
type SetupOrphan struct {
	SetupID  int64
	For      string
	LaneTask string
	PGID     int
}

// SetupOrphanError is returned by Resume when processes of an interrupted
// setup are still running and cannot be verified as the setup's own, so
// gogol will not stop them. Nothing has been changed when it is returned.
type SetupOrphanError struct {
	Orphans []SetupOrphan
}

func (e *SetupOrphanError) Unwrap() error { return ErrBadDecision }

func (e *SetupOrphanError) Error() string {
	var parts []string
	for _, o := range e.Orphans {
		what := "the " + o.For + " setup"
		if o.LaneTask != "" {
			what += " of task " + o.LaneTask
		}
		parts = append(parts, fmt.Sprintf("%s (process group %d)", what, o.PGID))
	}
	return "processes of a setup the previous orchestrator started may still be running: " + strings.Join(parts, ", ") +
		"; their identity cannot be verified, so gogol will not stop them: stop them manually, then resume again"
}

// openSetups returns the setups of the run whose end is not journaled: an
// orchestrator ended while they ran.
func (su *setupRunner) openSetups(ctx context.Context, runID string) ([]SetupRecord, error) {
	evs, err := su.store.Events(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("load the journal for the setups: %w", err)
	}
	var open []SetupRecord
	for _, r := range Setups(evs) {
		if !r.Finished {
			open = append(open, r)
		}
	}
	return open, nil
}

func (su *setupRunner) classifySetup(r SetupRecord) ProcessStatus {
	if r.PGID == 0 {
		// Its process was never recorded, so its command was never
		// released from the start gate.
		return ProcessGone
	}
	marker := ""
	if r.Marker != "" {
		marker = filepath.Join(su.stateDir, r.Marker)
	}
	return su.procs.Classify(r.PGID, r.ProcStart, marker)
}

// checkSetupOrphans refuses a resume while a process of an interrupted
// setup may still run and is not verified as the setup's.
func (su *setupRunner) checkSetupOrphans(open []SetupRecord) error {
	var bad []SetupOrphan
	for _, r := range open {
		if su.classifySetup(r) == ProcessUnverified {
			bad = append(bad, SetupOrphan{SetupID: r.ID, For: r.For, LaneTask: r.LaneTask, PGID: r.PGID})
		}
	}
	if len(bad) > 0 {
		return &SetupOrphanError{Orphans: bad}
	}
	return nil
}

// closeSetups stops what the interrupted setups left running, verified as
// their own, and journals their end as interrupted. A setup is repeated
// from the start, so nothing its processes still do can count; unlike a
// task's, they are stopped without --kill-orphans.
func (su *setupRunner) closeSetups(ctx context.Context, runID string, open []SetupRecord) error {
	ss := su.store
	for _, r := range open {
		detail := map[string]any{"setup_id": r.ID, "result": string(SetupInterrupted),
			"error": "the orchestrator ended while the setup ran", "error_class": string(executor.ClassSetupFailed)}
		switch su.classifySetup(r) {
		case ProcessUnverified:
			return &SetupOrphanError{Orphans: []SetupOrphan{{SetupID: r.ID, For: r.For, LaneTask: r.LaneTask, PGID: r.PGID}}}
		case ProcessOurs:
			su.log.Warn("stopping the processes of an interrupted setup", "run", runID, "for", r.For, "lane_task", r.LaneTask, "pgid", r.PGID)
			if err := su.procs.KillGroup(r.PGID, 10*time.Second); err != nil {
				return fmt.Errorf("stop the %s setup's processes (process group %d): %w", r.For, r.PGID, err)
			}
			detail["killed_pgid"] = r.PGID
		}
		if _, err := ss.RecordSetup(ctx, runID, r.LaneTask, runmodel.EventSetupFinished, detail, su.clock.Now()); err != nil {
			return fmt.Errorf("journal %s: %w", runmodel.EventSetupFinished, err)
		}
	}
	return nil
}
