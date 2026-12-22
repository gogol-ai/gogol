// Package engine schedules and runs workflows, owns the task state machine
// and recovers interrupted runs.
//
// Concurrency model: for each run exactly one coordinator goroutine (the
// caller of Run/Resume) reads and writes all task state. Worker goroutines
// only execute attempts and send their results back over a channel, so no
// shared mutable state needs locking. A result is persisted together with
// the task's new state in one transaction before the coordinator treats the
// task as finished: a task is Succeeded only once its result is stored.
package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/hook"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Executor runs a single attempt: an executor of a task's type, or the
// shell executor of checks. The deadline is carried by ctx; an executor
// distinguishes timeout from cancellation via ctx.Err().
type Executor interface {
	Execute(ctx context.Context, req executor.Request) (executor.Result, error)
}

// Engine runs workflows.
type Engine struct {
	store Store
	execs map[string]Executor
	// checks runs the shell commands gogol runs itself rather than as a
	// task: checks, done_if probes, lane checks and notify commands. nil
	// fails each of them as an infrastructure error.
	checks Executor
	// reviewer runs the independent reviews. nil fails each
	// review as an infrastructure error.
	reviewer Executor
	// lookupEnv reads gogol's own environment for a task's or setup's env
	// allowlist; environ is the whole of it, which notify commands inherit.
	lookupEnv func(string) (string, bool)
	environ   func() []string
	// repo is what the engine reads and changes of git and of working
	// trees (Repository).
	repo Repository
	// forges are the hosting services of a push's pull request, procs the
	// operating system's process groups, setupCmd what prepares a checkout
	// (Forges, Processes, SetupCommand); runners reads what the engine
	// needs of a frozen runner (Runners).
	forges   Forges
	procs    Processes
	setupCmd SetupCommand
	runners  Runners
	// sandbox tells whether a run's sandbox can be given (SandboxCheck),
	// at its start and resume.
	sandbox  SandboxCheck
	stateDir string
	log      *slog.Logger
	clock    Clock
	// owned, if set, is told the run's journal head when a command has
	// taken the run's ownership lock, and again just before it gives it up.
	owned func(runID, head string, end bool)
	// metersMade counts the agent attempts given the live spend stop's
	// figures, for tests: a run without the switch makes none.
	metersMade atomic.Int64
}

func (e *Engine) ownership(ctx context.Context, runID string, end bool) {
	if e.owned == nil {
		return
	}
	_, _, head, _ := e.store.JournalSummary(context.WithoutCancel(ctx), runID)
	if end {
		hook.AtMember("receipt:end")
	}
	e.owned(runID, head, end)
}

// Executors are what runs a run's work: the task executors by task type,
// Checks for the commands gogol runs itself rather than as a task (checks,
// done_if probes, lane checks and notify commands) and Reviewer for the
// independent reviews of tasks. Without Checks or Reviewer what
// needs it fails as an infrastructure error.
type Executors struct {
	ByType   map[string]Executor
	Checks   Executor
	Reviewer Executor
}

// New creates an engine, whole: nothing of it is named afterwards.
// stateDir is where run directories and logs live. c is what the engine
// reaches outside it through: New chooses none of it, and panics if a
// required part is missing.
func New(store Store, execs Executors, stateDir string, log *slog.Logger, c Collaborators) *Engine {
	if log == nil {
		log = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	c.mustBeComplete()
	return &Engine{store: store, execs: execs.ByType, checks: execs.Checks, reviewer: execs.Reviewer,
		lookupEnv: c.Environment.LookupEnv, environ: c.Environment.Environ, repo: c.Repository,
		forges: c.Forges, procs: c.Processes, setupCmd: c.Setup, runners: c.Runners, sandbox: c.Sandbox,
		owned: c.Ownership, stateDir: stateDir, log: log, clock: RealClock{}}
}

// Environment is gogol's own environment: LookupEnv serves a task's or a
// setup's env allowlist, and Environ is what notify commands inherit.
type Environment interface {
	LookupEnv(name string) (string, bool)
	Environ() []string
}

// Collaborators are what an engine reaches outside it through: git and
// working trees, the hosting services, the operating system's processes,
// a checkout's setup, the runners' definitions, the sandbox and the
// environment. Who makes the engine chooses them (the CLI names the ones
// that reach this machine, package adapters/local).
type Collaborators struct {
	Repository  Repository
	Forges      Forges
	Processes   Processes
	Setup       SetupCommand
	Runners     Runners
	Sandbox     SandboxCheck
	Environment Environment
	// Ownership, if set, is told a run's journal head at the two moments
	// only the owning command knows: when it holds the run's ownership
	// lock (for a new run, once the run exists), and just before it
	// releases it. A caller that started the command (a group) learns
	// from them what the command did to the run. It is the one part that
	// may be missing.
	Ownership func(runID, head string, end bool)
}

// mustBeComplete panics, naming the part, if c lacks one: an engine with a
// missing collaborator would fail far from the mistake.
func (c Collaborators) mustBeComplete() {
	for _, p := range []struct {
		name    string
		missing bool
	}{
		{"Repository", c.Repository == nil},
		{"Forges", c.Forges == nil},
		{"Processes", c.Processes == nil},
		{"Setup", c.Setup == nil},
		{"Runners", c.Runners == nil},
		{"Sandbox", c.Sandbox == nil},
		{"Environment", c.Environment == nil},
	} {
		if p.missing {
			panic("engine.New: Collaborators." + p.name + " is nil")
		}
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// Result summarizes a finished orchestration.
type Result struct {
	RunID    string
	Status   runmodel.RunStatus
	Awaiting []string // interrupted tasks waiting for an operator decision
	Waiting  []string // NeedsHuman tasks waiting for a person's judgement
	// Probes are the done_if probes of a resume, in the order they ended;
	// empty for a run.
	Probes []ProbeOutcome
	// PendingRollbacks are the rollbacks of interrupted attempts a resume
	// left pending, and why; empty for a run.
	PendingRollbacks []PendingRollback
	// Setup is set when the run ended in the setup of its own worktree
	// (execution.setup): no task started.
	Setup *SetupFailure
}

// NewRunID returns a fresh run identifier for a run created at now. The
// caller reads the clock: the id shows now in its own location.
func NewRunID(now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return now.Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// runIDForm is what NewRunID produces.
var runIDForm = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{6}$`)

// ValidRunIDForm reports whether id has the form of a generated run id, so
// that an id given from outside (gogol run --run-id) names a run, its
// branch and its directories like any other.
func ValidRunIDForm(id string) bool { return runIDForm.MatchString(id) }

func validRunID(id string) bool { return workflow.ValidID(id) }

func logPaths(runID, taskID string, attempt int) (stdout, stderr string) {
	base := filepath.Join("runs", runID, "logs", fmt.Sprintf("%s.%d", taskID, attempt))
	return base + ".stdout.log", base + ".stderr.log"
}

// Run creates run runID for wf and executes it to completion, cancellation
// or the first condition that needs an operator.
func (e *Engine) Run(ctx context.Context, runID string, wf *workflow.Workflow, workDir string) (Result, error) {
	return e.RunIn(ctx, runID, wf, workDir, nil)
}

// RunIn is Run for a run in a git worktree: workDir is inside wt.Root, and
// the run stores wt (nil: the run has no worktree).
func (e *Engine) RunIn(ctx context.Context, runID string, wf *workflow.Workflow, workDir string, wt *runmodel.Worktree) (Result, error) {
	return e.RunFrom(ctx, runID, wf, workDir, wt, runmodel.WorkflowSource{})
}

// RunFrom is RunIn that also records where the workflow was read from in
// the run.created event.
func (e *Engine) RunFrom(ctx context.Context, runID string, wf *workflow.Workflow, workDir string, wt *runmodel.Worktree, src runmodel.WorkflowSource) (Result, error) {
	return e.RunReplay(ctx, runID, wf, workDir, wt, src, nil)
}

// RunReplay is RunFrom for a run replayed from a cassette: replay
// marks it in its record and in run.created; nil makes a real run. The
// caller gives the agent executor the replayer that serves its attempts.
func (e *Engine) RunReplay(ctx context.Context, runID string, wf *workflow.Workflow, workDir string, wt *runmodel.Worktree, src runmodel.WorkflowSource, replay *runmodel.ReplayMarker) (Result, error) {
	if !validRunID(runID) {
		return Result{}, fmt.Errorf("invalid run id %q", runID)
	}
	if err := e.checkStart(ctx, wf, workDir, wt, replay); err != nil {
		return Result{}, err
	}
	dir := rundir.Dir(e.stateDir, runID)
	for _, d := range []string{"logs", "artifacts"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return Result{}, fmt.Errorf("create run directory: %w", err)
		}
	}
	release, err := rundir.Lock(e.stateDir, runID)
	if err != nil {
		return Result{}, err
	}
	defer release()

	snapshot, err := json.Marshal(wf)
	if err != nil {
		return Result{}, fmt.Errorf("snapshot workflow: %w", err)
	}
	sum := sha256.Sum256(snapshot)
	ids := make([]string, len(wf.Tasks))
	for i, t := range wf.Tasks {
		ids[i] = t.ID
	}
	if err := e.store.CreateRun(context.WithoutCancel(ctx), runmodel.NewRun{
		ID: runID, Name: wf.Name, WorkDir: workDir, Worktree: wt, Snapshot: snapshot,
		SHA256: hex.EncodeToString(sum[:]), TaskIDs: ids, At: e.clock.Now(),
		// Only runs created in a worktree by this binary commit.
		RunCommits:   wt != nil,
		WorkflowFile: src.File, WorkflowFileSHA256: src.SHA256,
		Replay: replay,
	}); err != nil {
		return Result{}, fmt.Errorf("create run: %w", err)
	}
	e.ownership(ctx, runID, false)
	defer e.ownership(ctx, runID, true) // before the lock is released
	// Notifications end before the ownership does: their events belong to
	// this command's part of the journal. A replayed run notifies nothing:
	// its notification command would reach the world outside the replay.
	if replay == nil {
		defer e.startNotifier(runID, workDir, wf)()
	}
	// The run's worktree is prepared before any task (execution.setup); a
	// setup that fails ends the run here, with every task pending.
	if wt != nil && wf.Setup != nil {
		run, err := e.store.GetRun(context.WithoutCancel(ctx), runID)
		if err != nil {
			return Result{RunID: runID}, fmt.Errorf("load run: %w", err)
		}
		if res, err := e.setups().prepareRun(ctx, run, wf, workDir); err != nil {
			return Result{RunID: runID}, err
		} else if res != nil {
			return *res, nil
		}
	}
	return e.orchestrate(ctx, runID, workDir, wf, nil, false, "")
}

type taskInfo struct {
	state runmodel.TaskState
	progress
	next time.Time
	// stored is the number of attempts stored, counted or not: the next
	// attempt's number is one more.
	stored int
	// waited is the task's cumulative rate-limit wait.
	waited time.Duration
}

type workerResult struct {
	task    string
	attempt int
	res     executor.Result
	v       verification
	// grantUnused: the attempt ran on a retry granted after a done_if probe
	// and was refused at its start, because the resume was cancelled.
	grantUnused bool
	// attemptID is the stored id of the attempt, 0 for one that never
	// started (its inputs could not be delivered).
	attemptID int64
}

// attemptRequest is the request of attempt n of task, as far as the task
// and the attempt's number determine it: where it runs, its environment
// policy, its directories and its logs (relative to the state directory).
// What only a starting attempt has (its stored id, a session, inputs, the
// process callback, a sandbox) is added by the caller. A done_if probe is
// given the same request for the attempt it probes.
func (q *requester) attemptRequest(runID, workDir string, task workflow.Task, n, iteration int, outRel, errRel string) executor.Request {
	artifactDir := filepath.Join(q.stateDir, artifactDirRel(runID, task.ID, n))
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		// Not fatal: the executor reports infra_error if it cannot write.
		q.log.Error("create artifact directory failed", "run", runID, "task", task.ID, "error", err)
	}
	notesDir := filepath.Join(q.stateDir, notesDirRel(runID, task.ID))
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		q.log.Error("create notes directory failed", "run", runID, "task", task.ID, "error", err)
		notesDir = ""
	}
	req := executor.Request{
		RunID: runID, TaskID: task.ID, Attempt: n, Iteration: iteration, WorkDir: workDir, Config: task.Config,
		StdoutPath: filepath.Join(q.stateDir, outRel), StderrPath: filepath.Join(q.stateDir, errRel),
		ArtifactDir: artifactDir,
		NotesDir:    notesDir,
		KillGrace:   task.KillGrace,
		Environ:     rules.ResolveEnv(task.Env, q.lookupEnv),
	}
	if agentPart(task) {
		// The work's attempt only: a reviewer has no stall detection.
		req.Agent = executor.AgentRequest{StallTimeout: task.StallTimeout, HomeDir: filepath.Join(q.stateDir, homeDirRel(runID, task.ID, roleWorker))}
	}
	return req
}

// agentPart reports whether the request of an attempt of task carries the
// agent part (executor.Request.Agent): only the attempt of a task with a
// runner does. A request is built for what will read it, so no executor
// is handed a part it would have to ignore.
func agentPart(task workflow.Task) bool { return task.Caps().Runner }

// execute runs one attempt under the task's deadline.
func (w *worker) execute(ctx context.Context, task workflow.Task, req executor.Request) executor.Result {
	ex, ok := w.execs[task.Executor]
	if !ok {
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: fmt.Sprintf("no executor %q registered", task.Executor)}
	}
	return w.runWith(ctx, ex, task.Timeout, req)
}

// runWith runs req with ex under a deadline. ex is nil only for a review
// without a reviewer (execute checks a task's executor itself): an
// infrastructure error.
func (w *worker) runWith(ctx context.Context, ex Executor, timeout time.Duration, req executor.Request) (res executor.Result) {
	defer func() {
		if r := recover(); r != nil {
			res = executor.Result{Outcome: executor.OutcomeInfraError, Error: fmt.Sprintf("executor panic: %v", r),
				StartedAt: w.clock.Now(), FinishedAt: w.clock.Now()}
		}
	}()
	if ex == nil {
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: "no executor registered for reviews"}
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := ex.Execute(tctx, req)
	if err != nil {
		res.Outcome, res.Error = executor.OutcomeInfraError, err.Error()
	}
	if res.Outcome == "" {
		res.Outcome, res.Error = executor.OutcomeInfraError, "executor returned no outcome"
	}
	return res
}

func (q *requester) logArtifacts(rels ...string) []runmodel.ArtifactRecord {
	var out []runmodel.ArtifactRecord
	for _, rel := range rels {
		a := runmodel.ArtifactRecord{Kind: "log", Path: rel}
		if st, err := os.Stat(filepath.Join(q.stateDir, rel)); err == nil {
			a.Size = st.Size()
		}
		out = append(out, a)
	}
	return out
}

// producedArtifacts records files an executor reported. Paths are stored
// relative to the state directory; anything outside it is not recorded.
func (q *requester) producedArtifacts(taskID string, arts []executor.Artifact) []runmodel.ArtifactRecord {
	var out []runmodel.ArtifactRecord
	for _, a := range arts {
		rel, err := filepath.Rel(q.stateDir, a.Path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			q.log.Error("artifact outside the state directory ignored", "task", taskID, "path", a.Path)
			continue
		}
		r := runmodel.ArtifactRecord{Kind: a.Kind, Path: rel}
		if st, err := os.Stat(a.Path); err == nil {
			r.Size = st.Size()
		}
		out = append(out, r)
	}
	return out
}

func artifactDirRel(runID, taskID string, attempt int) string {
	return filepath.Join("runs", runID, "artifacts", taskID, fmt.Sprint(attempt))
}

// The roles of a task's agent attempts, each with a home of its own.
const (
	roleWorker   = "worker"
	roleReviewer = "reviewer"
)

// homeDirRel is the home of a task's role in a run, for a program that
// keeps its state in a home of gogol's: shared by the role's attempts, by
// no other run, task or role.
func homeDirRel(runID, taskID, role string) string {
	return filepath.Join("runs", runID, "homes", taskID, role)
}

// notesDirRel is the directory shared by all attempts of a task, exposed as
// GOGOL_ARTIFACT_DIR; gogol never reads it.
func notesDirRel(runID, taskID string) string {
	return filepath.Join("runs", runID, "artifacts", taskID, "notes")
}

func anyIn(info map[string]*taskInfo, s runmodel.TaskState) bool {
	for _, ti := range info {
		if ti.state == s {
			return true
		}
	}
	return false
}

func earliestRetry(info map[string]*taskInfo) (time.Time, bool) {
	var best time.Time
	found := false
	for _, ti := range info {
		if ti.state == runmodel.RetryWaiting && (!found || ti.next.Before(best)) {
			best, found = ti.next, true
		}
	}
	return best, found
}

// finalStatus derives the run status from task states once nothing more can
// run. Precedence: interrupted (an operator must decide about unknown side
// effects) > needs_human (a person must judge a task) > cancelled > failed >
// succeeded. It also returns the interrupted and the NeedsHuman tasks.
func finalStatus(wf *workflow.Workflow, info map[string]*taskInfo) (runmodel.RunStatus, []string, []string) {
	var awaiting, waiting []string
	var cancelled, failed, open bool
	for _, t := range wf.Tasks {
		switch info[t.ID].state {
		case runmodel.Interrupted:
			awaiting = append(awaiting, t.ID)
		case runmodel.NeedsHuman:
			waiting = append(waiting, t.ID)
		case runmodel.Cancelled:
			cancelled = true
		case runmodel.Failed, runmodel.Blocked:
			failed = true
		case runmodel.Pending, runmodel.Running, runmodel.RetryWaiting:
			open = true
		}
	}
	switch {
	case len(awaiting) > 0:
		return runmodel.RunInterrupted, awaiting, waiting
	case len(waiting) > 0:
		return runmodel.RunNeedsHuman, nil, waiting
	case cancelled:
		return runmodel.RunCancelled, nil, nil
	case failed:
		return runmodel.RunFailed, nil, nil
	case open:
		return runmodel.RunInterrupted, nil, nil
	}
	return runmodel.RunSucceeded, nil, nil
}

// driftDetail is the event detail of a replayed prompt that drifted; expected
// marks drift after an injected fault.
func driftDetail(d *executor.PromptDrift) map[string]any {
	m := map[string]any{"recorded": d.Recorded, "actual": d.Actual}
	if d.Expected {
		m["expected"] = true
	}
	return m
}
