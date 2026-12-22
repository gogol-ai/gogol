package cassette

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Store is what export and the comparison read from the state.
type Store interface {
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	Checks(ctx context.Context, attemptID int64) ([]runmodel.CheckRecord, error)
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
}

// CompareStore is what Compare reads: a Store that also serves the task
// states of a run.
type CompareStore interface {
	Store
	TaskRuns(ctx context.Context, runID string) ([]runmodel.TaskRecord, error)
}

// ExportOptions are the inputs of an export.
type ExportOptions struct {
	StateDir string // absolute
	RunID    string
	Dir      string // the cassette to write
	// Repository reads git and the run's trees; the caller names it.
	Repository Repository
	// Repo is a directory of the repository whose objects hold the run's
	// commits (the current directory); Home the operator's home directory.
	Repo, Home      string
	AllowIncomplete bool
	// Scrub are literal values replaced by PhScrubbed in the stored
	// prompts, stdout and stderr (after the run's placeholders, so the
	// prompt hashes do not depend on them).
	Scrub []string
}

// ExportResult describes a written cassette.
type ExportResult struct {
	ID         string
	Recordings int
	Reviews    int
	Blobs      int
	Bytes      int64
	// Incomplete lists the attempts and reviews written as not replayable.
	Incomplete []string
	// Scrubbed is the number of --scrub values; Remaining lists the
	// cassette files (cassette.json among them) where one still occurs.
	Scrubbed  int
	Remaining []string
	// CheckOutputs is the number of check output files written;
	// CheckLogsMissing lists the check streams whose log was gone, which
	// are exported without output.
	CheckOutputs     int
	CheckLogsMissing []string
}

// RefusedError is an export refused before anything was written (exit
// code 2). Incomplete lists the attempts that made it refuse, if any.
type RefusedError struct {
	Msg        string
	Incomplete []string
}

func (e *RefusedError) Error() string { return e.Msg }

func refused(format string, a ...any) error { return &RefusedError{Msg: fmt.Sprintf(format, a...)} }

// journal is what export reads from a run's events.
type journal struct {
	running   map[Key]int64          // seq of each attempt's task.running event
	completed map[Key]map[string]any // each attempt's completion event payload
	order     []Key                  // completion events in journal order
	doneSeq   map[Key]int64
	decisions []Decision
	firstDec  int64 // seq of the first operator decision, 0 for none
}

func readJournal(evs []runmodel.EventRecord) *journal {
	j := &journal{running: map[Key]int64{}, completed: map[Key]map[string]any{}, doneSeq: map[Key]int64{}}
	for _, ev := range evs {
		if ev.TaskID == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(ev.Payload), &m) != nil {
			continue
		}
		if r, _ := m["reason"].(string); strings.HasPrefix(r, "operator_") {
			j.decisions = append(j.decisions, Decision{Task: ev.TaskID, Kind: r})
			if j.firstDec == 0 {
				j.firstDec = ev.Seq
			}
		}
		n, ok := m["attempt"].(float64)
		if !ok {
			continue
		}
		k := Key{Task: ev.TaskID, Attempt: int(n)}
		switch {
		case ev.Type == "task.running":
			j.running[k] = ev.Seq
		case m["outcome"] != nil && ev.Type != runmodel.EventRolledBack:
			if _, seen := j.completed[k]; !seen {
				j.order = append(j.order, k)
			}
			j.completed[k] = m
			j.doneSeq[k] = ev.Seq
		}
	}
	return j
}

// afterDecision reports whether attempt k started after the first decision.
func (j *journal) afterDecision(k Key) bool {
	return j.firstDec != 0 && j.running[k] > j.firstDec
}

// previous is the attempt whose completion event is the last before k's
// task.running event.
func (j *journal) previous(k Key) (Key, bool) {
	start := j.running[k]
	var best Key
	var bestSeq int64
	for _, o := range j.order {
		if s := j.doneSeq[o]; s < start && s > bestSeq {
			best, bestSeq = o, s
		}
	}
	return best, bestSeq > 0
}

// Export writes a cassette of a finished worktree run. It holds the run's
// ownership lock while it reads, writes nothing
// into the state directory and reads git objects only.
func Export(ctx context.Context, s Store, o ExportOptions) (ExportResult, error) {
	var res ExportResult
	if o.Repository == nil {
		return res, errors.New("cassette export: no repository given")
	}
	scrub, err := CheckScrub(o.Scrub)
	if err != nil {
		return res, refused("%v", err)
	}
	run, err := exportableRun(ctx, s, o.RunID)
	if err != nil {
		return res, err
	}
	release, err := lockExport(o.StateDir, run.ID)
	if err != nil {
		return res, err
	}
	defer release()
	if err := CheckTarget(o.Dir); err != nil {
		return res, refused("%v; export writes a new directory", err)
	}
	e, err := newExporter(ctx, s, o, run, scrub)
	if err != nil {
		return res, err
	}
	if err := e.readAttempts(); err != nil {
		return e.res, err
	}
	if err := e.exportAttempts(); err != nil {
		return e.res, err
	}
	e.m.Format = formatOf(false, e.metered)
	if err := e.refuseIncomplete(); err != nil {
		return e.res, err
	}
	e.res.Incomplete = e.incomplete
	for h, b := range e.blobs {
		e.files[path.Join(blobsDir, h)] = b
	}
	e.res.Blobs = len(e.blobs)
	e.scrubFiles()
	id, err := Write(o.Dir, e.m, e.files)
	if err != nil {
		return e.res, err
	}
	e.res.ID = id
	for _, b := range e.files {
		e.res.Bytes += int64(len(b))
	}
	return e.res, nil
}

// exportableRun reads run id and refuses one that cannot be exported: one
// that ran outside a worktree or is still running.
func exportableRun(ctx context.Context, s Store, id string) (runmodel.RunRecord, error) {
	run, err := s.GetRun(ctx, id)
	if errors.Is(err, runmodel.ErrNotFound) {
		return run, refused("unknown run %s", id)
	}
	if err != nil {
		return run, err
	}
	if run.Worktree == nil {
		return run, refused("run %s ran in the operator's checkout, not in a worktree of its own: only worktree runs record a base commit, which a replay starts from", run.ID)
	}
	if run.Status == runmodel.RunRunning {
		return run, refused("run %s is running; export a finished run", run.ID)
	}
	return run, nil
}

// lockExport takes the run's ownership lock, refusing a run another gogol
// process executes.
func lockExport(stateDir, runID string) (func(), error) {
	release, err := rundir.Lock(stateDir, runID)
	if errors.Is(err, rundir.ErrOwned) {
		return nil, refused("run %s is being executed by another gogol process", runID)
	}
	return release, err
}

// exporter carries the state of one Export between its steps.
type exporter struct {
	ctx   context.Context
	s     Store
	o     ExportOptions
	run   runmodel.RunRecord
	wf    *workflow.Workflow
	scrub []string
	ph    *Placeholders
	j     *journal
	// pruned is the run's prune event, if it was pruned; prunedNote is what
	// an attempt that needed a removed copy adds to its reason.
	pruned     *runmodel.EventRecord
	prunedNote string
	rf         *runFiles
	atts       map[string][]runmodel.AttemptRecord

	// What is written: the manifest, the other files and the blobs.
	m     *Manifest
	files map[string][]byte
	blobs map[string][]byte

	res        ExportResult
	incomplete []string
	metered    bool
}

// newExporter checks what a cassette is built from (the workflow snapshot,
// the base commit, the working directory, the placeholders) and reads the
// run's journal.
func newExporter(ctx context.Context, s Store, o ExportOptions, run runmodel.RunRecord, scrub []string) (*exporter, error) {
	wf, err := snapshotWorkflow(run)
	if err != nil {
		return nil, err
	}
	baseTree, prefix, err := exportBase(ctx, o.Repository, o.Repo, run)
	if err != nil {
		return nil, err
	}
	ph, err := exportPlaceholders(ctx, o, run)
	if err != nil {
		return nil, err
	}
	evs, err := s.Events(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	j := readJournal(evs)
	e := &exporter{ctx: ctx, s: s, o: o, run: run, wf: wf, scrub: scrub, ph: ph, j: j}
	// A pruned run is exported from the sources that remain;
	// an attempt that needed a removed copy names the prune.
	for i := range evs {
		if evs[i].Type == runmodel.EventPruned {
			e.pruned = &evs[i]
		}
	}
	if e.pruned != nil {
		e.prunedNote = fmt.Sprintf("; the run's guard copies were pruned %s (gogol prune)", fmtTime(e.pruned.At))
	}
	e.files = map[string][]byte{WorkflowName: run.Snapshot}
	e.blobs = map[string][]byte{}
	e.m = &Manifest{Format: Format, SourceRun: run.ID, Workflow: run.Name, BaseCommit: run.Worktree.BaseCommit,
		BaseTree: baseTree, Prefix: prefix, SnapshotSHA256: run.SHA256, MaxParallel: wf.MaxParallel,
		Expected:  Expected{Attempts: []ExpectedAttempt{}, Reviews: []ExpectedReview{}, Status: string(run.Status)},
		Decisions: j.decisions, Placeholders: AllPlaceholders}
	e.rf = &runFiles{git: o.Repository, stateDir: o.StateDir, runID: run.ID, repo: o.Repo, workDir: run.WorkDir, prefix: prefix}
	return e, nil
}

// snapshotWorkflow decodes the run's workflow snapshot after checking its
// hash, refusing a workflow with a lane task.
func snapshotWorkflow(run runmodel.RunRecord) (*workflow.Workflow, error) {
	if sum := sha256.Sum256(run.Snapshot); hex.EncodeToString(sum[:]) != run.SHA256 {
		return nil, refused("run %s: workflow snapshot does not match its hash; the state database was changed outside gogol", run.ID)
	}
	var wf workflow.Workflow
	if err := json.Unmarshal(run.Snapshot, &wf); err != nil {
		return nil, refused("run %s: decode workflow snapshot: %v", run.ID, err)
	}
	if t, ok := LaneTask(&wf); ok {
		return nil, refused("run %s has a lane task (%s, isolation: %s): runs with lanes cannot be exported, lanes are not replayed", run.ID, t, workflow.IsolationWorktree)
	}
	return &wf, nil
}

// exportBase is the tree of the run's base commit and the run's working
// directory relative to its worktree, in slash form ("" for its root).
func exportBase(ctx context.Context, git Commits, repo string, run runmodel.RunRecord) (baseTree, prefix string, err error) {
	baseTree, err = git.RevParse(ctx, repo, run.Worktree.BaseCommit+"^{tree}")
	if err != nil {
		return "", "", refused("the run's base commit %s is not in the repository of the current directory (%v); export from a clone that has it", run.Worktree.BaseCommit, err)
	}
	prefix, err = filepath.Rel(run.Worktree.Root, run.WorkDir)
	if err != nil || !filepath.IsLocal(prefix) && prefix != "." {
		return "", "", refused("run %s: its working directory %s is not inside its worktree %s", run.ID, run.WorkDir, run.Worktree.Root)
	}
	if prefix == "." {
		prefix = ""
	}
	return baseTree, filepath.ToSlash(prefix), nil
}

// exportPlaceholders are the placeholders of the run's local paths and id.
func exportPlaceholders(ctx context.Context, o ExportOptions, run runmodel.RunRecord) (*Placeholders, error) {
	repoTop, err := o.Repository.TopLevel(ctx, o.Repo)
	if err != nil {
		return nil, refused("the current directory is not in a git work tree: %v", err)
	}
	vals := Values{Worktree: run.Worktree.Root, State: o.StateDir, Repo: repoTop, Home: o.Home, Run: run.ID}
	if filepath.Base(filepath.Dir(run.Worktree.Root)) == "worktrees" {
		// Where the state directory was when the run was recorded, for a
		// state directory copied or moved since.
		if recorded := filepath.Dir(filepath.Dir(run.Worktree.Root)); recorded != o.StateDir {
			vals.MoreState = append(vals.MoreState, recorded)
		}
	}
	ph, err := NewPlaceholders(vals)
	if err != nil {
		return nil, refused("%v", err)
	}
	return ph, nil
}

// readAttempts reads the attempts of every task of the workflow.
func (e *exporter) readAttempts() error {
	e.atts = map[string][]runmodel.AttemptRecord{}
	for _, t := range e.wf.Tasks {
		var err error
		if e.atts[t.ID], err = e.s.Attempts(e.ctx, e.run.ID, t.ID); err != nil {
			return err
		}
	}
	return nil
}

// anchorOf is the anchor tree of attempt k.
func (e *exporter) anchorOf(k Key) string {
	for _, a := range e.atts[k.Task] {
		if a.N == k.Attempt {
			return a.TreeSHA256
		}
	}
	return ""
}

// exportAttempts adds every attempt's facts, check logs and recordings, in
// workflow task order.
func (e *exporter) exportAttempts() error {
	for _, t := range e.wf.Tasks {
		for _, a := range e.atts[t.ID] {
			if err := e.exportAttempt(t, a); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *exporter) exportAttempt(t workflow.Task, a runmodel.AttemptRecord) error {
	k := Key{Task: t.ID, Attempt: a.N}
	checks, err := e.s.Checks(e.ctx, a.ID)
	if err != nil {
		return err
	}
	e.m.Expected.Attempts = append(e.m.Expected.Attempts, expectAttempt(e.ctx, e.o.Repository, e.o.Repo, t, a, checks, e.j.afterDecision(k)))
	e.exportCheckLogs(t, a, checks, len(e.m.Expected.Attempts)-1)
	if t.Caps().Replay {
		e.exportRecording(t, a)
	}
	if a.Review != nil {
		e.exportReview(t, a, k)
	}
	return nil
}

// exportCheckLogs adds the command and the logs of each check of an
// attempt, its facts at index ai (never compared: shown when the check
// diverges in a replay).
func (e *exporter) exportCheckLogs(t workflow.Task, a runmodel.AttemptRecord, checks []runmodel.CheckRecord, ai int) {
	for ci, c := range checks {
		e.m.Expected.Attempts[ai].Checks[ci].Command = string(ScrubValues(e.ph.Scrub([]byte(c.Command)), e.scrub))
		for _, st := range []struct{ stream, rel string }{{streamStdout, c.StdoutPath}, {streamStderr, c.StderrPath}} {
			b, err := readLog(e.o.StateDir, st.rel)
			if err != nil {
				e.res.CheckLogsMissing = append(e.res.CheckLogsMissing, fmt.Sprintf("%s attempt %d: check %s: its %s log is missing", t.ID, a.N, c.Name, st.stream))
				continue
			}
			// Every replacement, then the size limit (it holds for
			// the file as written), then a copy: the whole log, up
			// to 10 MiB, is not kept for the rest of the export.
			kept, cut := tailOutput(ScrubValues(e.ph.Scrub(b), e.scrub))
			e.files[checkFile(t.ID, a.N, c.Name, st.stream)] = bytes.Clone(kept)
			e.res.CheckOutputs++
			if x := &e.m.Expected.Attempts[ai].Checks[ci]; st.stream == streamStdout {
				x.StdoutCut = cut
			} else {
				x.StderrCut = cut
			}
		}
	}
}

// exportRecording adds the recording of an agent attempt, if it has one.
func (e *exporter) exportRecording(t workflow.Task, a runmodel.AttemptRecord) {
	ref, rec, recFiles, reason := recordAttempt(e.ctx, e.rf, e.ph, t, a, e.j, e.wf, e.anchorOf, e.blobs)
	if ref != nil && reason != "" && e.prunedNote != "" {
		reason += e.prunedNote
		ref.Reason, rec.Reason = reason, reason
	}
	if ref == nil {
		return
	}
	e.addRecording(ref, rec, recFiles)
	e.res.Recordings++
	if reason != "" {
		e.incomplete = append(e.incomplete, fmt.Sprintf("%s attempt %d: %s", t.ID, a.N, reason))
	}
}

// exportReview adds the facts and the recording of an attempt's review.
func (e *exporter) exportReview(t workflow.Task, a runmodel.AttemptRecord, k Key) {
	r := a.Review
	e.m.Expected.Reviews = append(e.m.Expected.Reviews, ExpectedReview{Task: t.ID, Attempt: a.N, AfterDecision: e.j.afterDecision(k),
		Outcome: string(r.Outcome), Class: string(r.ErrorClass), Verdict: string(r.Verdict), Tree: r.TreeSHA256, ChangedPaths: r.ChangedPaths})
	ref, rec, recFiles, reason := recordReview(e.rf, e.ph, t, a, e.j)
	e.addRecording(ref, rec, recFiles)
	e.res.Reviews++
	if reason != "" {
		e.incomplete = append(e.incomplete, fmt.Sprintf("%s attempt %d (review): %s", t.ID, a.N, reason))
	}
}

// addRecording adds a recording and its files to the cassette.
func (e *exporter) addRecording(ref *RecordingRef, rec *Recording, recFiles map[string][]byte) {
	scrubEnd(rec.End, e.ph, e.scrub)
	e.metered = e.metered || rec.End.metered()
	e.m.Recordings = append(e.m.Recordings, *ref)
	b, _ := json.MarshalIndent(rec, "", "  ")
	e.files[path.Join(ref.Dir, recordingName)] = append(b, '\n')
	for name, data := range recFiles {
		e.files[path.Join(ref.Dir, name)] = data
	}
}

// refuseIncomplete refuses to write a cassette with attempts that cannot
// be replayed, unless they are allowed.
func (e *exporter) refuseIncomplete() error {
	if len(e.incomplete) == 0 || e.o.AllowIncomplete {
		return nil
	}
	if e.pruned != nil {
		return &RefusedError{Msg: fmt.Sprintf("run %s was pruned %s: %d attempt(s) cannot be rebuilt from what remains; export a run before pruning it, or use --allow-incomplete",
			e.run.ID, fmtTime(e.pruned.At), len(e.incomplete)), Incomplete: e.incomplete}
	}
	return &RefusedError{Msg: fmt.Sprintf("run %s has %d attempt(s) that cannot be replayed; nothing was written (export them as not replayable with --allow-incomplete)", e.run.ID, len(e.incomplete)),
		Incomplete: e.incomplete}
}

// scrubFiles replaces each --scrub value in the stored prompts, stdout and
// stderr, and lists the files where one still occurs.
func (e *exporter) scrubFiles() {
	if len(e.scrub) == 0 {
		return
	}
	for name, b := range e.files {
		if strings.HasPrefix(name, checksDir+"/") {
			continue // done when the log was read
		}
		switch path.Base(name) {
		case promptName, stdoutName, stderrName:
			e.files[name] = ScrubValues(b, e.scrub)
		}
	}
	e.m.Scrubbed = len(e.scrub)
	e.res.Scrubbed = len(e.scrub)
	e.res.Remaining = remaining(*e.m, e.files, e.scrub)
}

// expectAttempt are the compared facts of an attempt (D14).
func expectAttempt(ctx context.Context, git Commits, repo string, t workflow.Task, a runmodel.AttemptRecord, checks []runmodel.CheckRecord, after bool) ExpectedAttempt {
	x := ExpectedAttempt{Task: t.ID, Attempt: a.N, Agent: t.Caps().Replay, AfterDecision: after,
		Outcome: string(a.Outcome), Class: string(a.ErrorClass), Verdict: string(a.Verdict), Tree: a.TreeSHA256,
		RollbackFrom: a.RollbackFrom}
	if a.ResultCheck != nil {
		x.ResultCheck = a.ResultCheck.Kind
	}
	for _, c := range checks {
		x.Checks = append(x.Checks, ExpectedCheck{Name: c.Name, Outcome: string(c.Outcome), ExitCode: c.ExitCode})
	}
	for _, v := range a.Violations {
		x.Violations = append(x.Violations, v.Path)
	}
	if a.CommitSHA != "" {
		x.CommitTree = commitTree(ctx, git, repo, a.CommitSHA)
	}
	if r := a.Rollback; r != nil {
		x.RollbackBefore, x.RollbackAfter = r.TreeBefore, r.TreeAfter
	}
	if a.ErrorClass == executor.ClassRateLimited {
		waited := a.Waited()
		x.RateLimitWaited = &waited
	}
	return x
}

// commitTree is the git tree id of commit, or "unknown".
func commitTree(ctx context.Context, git Commits, repo, commit string) string {
	tree, err := git.RevParse(ctx, repo, commit+"^{tree}")
	if err != nil {
		return "unknown"
	}
	return tree
}

// scrubEnd treats an end's message, which may quote the agent's output
// (the reason of a forbidden_tool end) or name local paths (a start
// failure), as the logs are treated: the run's paths and id become
// placeholders, and each --scrub value is replaced.
func scrubEnd(e *End, ph *Placeholders, scrub []string) {
	if e == nil || e.Message == "" {
		return
	}
	e.Message = string(ScrubValues(ph.Scrub([]byte(e.Message)), scrub))
}

// processEnd is the process-level end of an attempt from its stored
// record: the exit code when the program exited (whatever gogol made of
// the attempt afterwards), else a timeout, a stall, a start failure, a
// spend stop (stop, from the completion event) or a forbidden tool: an attempt
// failed as fatal without an exit code, which only gogol's stop for a
// forbidden tool gives (one that raced a timeout or a cancellation
// included, since the forbidden tool decides).
func processEnd(outcome executor.Outcome, exit *int, class executor.ErrorClass, errText string, ev map[string]any,
	stop *runmodel.SpendStopDetail) (*End, string) {
	switch {
	case stop != nil && exit == nil && outcome == executor.OutcomeFailed:
		return &End{Kind: EndSpendStop, SpendStop: stop}, ""
	case exit == nil && outcome == executor.OutcomeFailed && class == executor.ClassFatal:
		if errText == "" {
			return nil, "stopped for a forbidden tool, but its reason is not recorded"
		}
		return &End{Kind: EndForbiddenTool, Message: errText}, ""
	case exit != nil:
		c := *exit
		return &End{Kind: EndExit, ExitCode: &c}, ""
	case outcome == executor.OutcomeTimeout && class == executor.ClassStalled:
		e := &End{Kind: EndStalled}
		e.StallTimeout, _ = ev["stall_timeout"].(float64)
		e.Silence, _ = ev["silence"].(float64)
		if e.StallTimeout == 0 {
			return nil, "stalled, but its stall timeout is not in the journal"
		}
		return e, ""
	case outcome == executor.OutcomeTimeout:
		return &End{Kind: EndTimeout}, ""
	case outcome == executor.OutcomeInfraError:
		return &End{Kind: EndStartFailure, Message: errText}, ""
	case outcome == executor.OutcomeCancelled:
		return nil, "cancelled"
	case outcome == executor.OutcomeUnknown || outcome == "":
		return nil, "interrupted (its outcome is unknown)"
	}
	return nil, fmt.Sprintf("outcome %s without an exit code", outcome)
}

func fmtTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") }

// readLog reads a log of the run, refusing one that is missing.
func readLog(stateDir, rel string) ([]byte, error) {
	if rel == "" {
		return nil, os.ErrNotExist
	}
	return os.ReadFile(filepath.Join(stateDir, rel))
}

// recordAttempt builds the recording of an agent attempt: nil when its work
// never reached the agent executor (an infrastructure error before its
// prompt was written: inputs, snapshot or rollback), which a replay
// reproduces without a recording. reason is set for an attempt that is not
// replayable.
func recordAttempt(ctx context.Context, rf *runFiles, ph *Placeholders, t workflow.Task, a runmodel.AttemptRecord, j *journal,
	wf *workflow.Workflow, anchorOf func(Key) string, blobs map[string][]byte) (*RecordingRef, *Recording, map[string][]byte, string) {
	k := Key{Task: t.ID, Attempt: a.N}
	dir := recordingDir(t.ID, a.N, false)
	promptPath := filepath.Join(rf.runDir(), "artifacts", t.ID, fmt.Sprint(a.N), "prompt.md")
	prompt, perr := os.ReadFile(promptPath)
	if perr != nil && a.Outcome == executor.OutcomeInfraError && a.ExitCode == nil {
		return nil, nil, nil, ""
	}
	rec := &Recording{Task: t.ID, Attempt: a.N, Iteration: max(a.Iteration, 1), Replayable: true}
	if a.FinishedAt != nil {
		rec.EndedAt = *a.FinishedAt
	}
	files := map[string][]byte{}
	fail := func(reason string) (*RecordingRef, *Recording, map[string][]byte, string) {
		rec.Replayable, rec.Reason = false, reason
		return &RecordingRef{Task: t.ID, Attempt: a.N, Dir: dir, Replayable: false, Reason: reason}, rec, files, reason
	}
	ms := runmodel.MetersOf(j.completed[k])
	end, why := processEnd(a.Outcome, a.ExitCode, a.ErrorClass, a.Error, j.completed[k], ms.SpendStop)
	if end == nil {
		return fail(why)
	}
	end.LiveMeter = ms.LiveMeter
	rec.End = end
	if perr != nil {
		return fail("its prompt is missing (" + promptPath + ")")
	}
	stdout, err := readLog(rf.stateDir, a.StdoutPath)
	if err != nil {
		return fail("its stdout log is missing")
	}
	stderr, err := readLog(rf.stateDir, a.StderrPath)
	if err != nil {
		return fail("its stderr log is missing")
	}
	if a.Truncated && int64(len(stdout)) >= procrun.DefaultMaxLogBytes {
		return fail("its stdout log was cut at the size limit, so the middle of the stream is lost")
	}
	norm := ph.NormalizePrompt(string(prompt))
	rec.PromptSHA256 = PromptSHA256(norm)
	files[promptName] = []byte(norm)
	files[stdoutName] = ph.Scrub(stdout)
	files[stderrName] = ph.Scrub(stderr)
	if len(a.Violations) > 0 {
		return fail(fmt.Sprintf("it recorded write violations (%s), which are in no recorded tree", violationPaths(a.Violations)))
	}
	var entries []DeltaEntry
	var reason string
	if t.Exclusive() {
		entries, rec.DeltaSource, reason = exclusiveDelta(ctx, rf, t, a, blobs)
	} else {
		entries, rec.DeltaSource, reason = sharedDelta(rf, a, k, j, wf, anchorOf)
	}
	if reason != "" {
		return fail(reason)
	}
	n := len(entries)
	rec.DeltaPaths = &n
	b, _ := json.MarshalIndent(entries, "", "  ")
	files[deltaName] = append(b, '\n')
	return &RecordingRef{Task: t.ID, Attempt: a.N, Dir: dir, Replayable: true}, rec, files, ""
}

// exclusiveDelta is the tree delta of an attempt of an exclusive task,
// from the tree its guard recorded to the tree it left, and the source the
// latter was rebuilt from; reason is set when it cannot be known. The
// blobs it needs are added to blobs.
func exclusiveDelta(ctx context.Context, rf *runFiles, t workflow.Task, a runmodel.AttemptRecord, blobs map[string][]byte) (entries []DeltaEntry, source, reason string) {
	start, err := rf.git.LoadSnapshotDir(rf.guardDir(t.ID, a.N))
	if err != nil {
		return nil, "", "no record of the tree it started from (" + err.Error() + ")"
	}
	target := rf.target(t.ID, a.N, a.TreeSHA256)
	if target == "" {
		return nil, "", "no record of the tree it left (failed, not reviewed, not rolled back, no run commit, worktree changed since)"
	}
	// The blobs of a source that turns out to lack a copy are not
	// kept: each source is read into its own map first.
	var got map[string][]byte
	unreadable := false
	r, tried := rf.rebuild(ctx, t.ID, a.N, a.CommitSHA, target, func(r *rebuilt) error {
		got = map[string][]byte{}
		e, err := delta(start, r, blobs, got)
		if err != nil {
			unreadable = true
			return fmt.Errorf("its tree delta could not be read: %v", err)
		}
		entries = e
		return nil
	})
	if r == nil {
		why := "no record of the tree it left (failed, not reviewed, not rolled back, no run commit, worktree changed since)"
		if unreadable {
			// A source records the tree, but a copy it needs is gone
			// (deleted by hand, or pruned).
			why = "no source could supply every file of the tree it left"
		}
		if len(tried) > 0 {
			why += ": " + strings.Join(tried, "; ")
		}
		return nil, "", why
	}
	for h, b := range got {
		blobs[h] = b
	}
	return entries, r.source, ""
}

// sharedDelta is the tree delta of attempt k of a task that is not
// exclusive. With no start tree it is replayable only as a
// proved empty delta in a run that ran one task at a time (D2); reason is
// set otherwise.
func sharedDelta(rf *runFiles, a runmodel.AttemptRecord, k Key, j *journal, wf *workflow.Workflow, anchorOf func(Key) string) (entries []DeltaEntry, source, reason string) {
	prev, ok := j.previous(k)
	switch {
	case wf.MaxParallel != 1:
		return nil, "", fmt.Sprintf("its task is not exclusive and the run had max_parallel %d, so the tree it left is unknown", wf.MaxParallel)
	case a.TreeSHA256 == "":
		return nil, "", "its task is not exclusive and it recorded no anchor, so the tree it left is unknown"
	case !ok:
		return nil, "", "its task is not exclusive and no attempt ended before it started, so its start tree is unknown"
	}
	if pt := rf.target(prev.Task, prev.Attempt, anchorOf(prev)); pt != a.TreeSHA256 {
		return nil, "", fmt.Sprintf("its task is not exclusive and its anchor %s is not the tree %s left (%s), so what it changed is unknown",
			short(a.TreeSHA256), prev, nonEmpty(short(pt), "unknown"))
	}
	return []DeltaEntry{}, "empty: the tree it started on is the one it was anchored on", ""
}

// recordReview builds the recording of an attempt's review.
func recordReview(rf *runFiles, ph *Placeholders, t workflow.Task, a runmodel.AttemptRecord, j *journal) (*RecordingRef, *Recording, map[string][]byte, string) {
	r := a.Review
	dir := recordingDir(t.ID, a.N, true)
	rec := &Recording{Task: t.ID, Attempt: a.N, Review: true, Iteration: max(a.Iteration, 1), Replayable: true, EndedAt: r.FinishedAt}
	files := map[string][]byte{}
	fail := func(reason string) (*RecordingRef, *Recording, map[string][]byte, string) {
		rec.Replayable, rec.Reason = false, reason
		return &RecordingRef{Task: t.ID, Attempt: a.N, Review: true, Dir: dir, Replayable: false, Reason: reason}, rec, files, reason
	}
	ms := runmodel.MetersOf(j.completed[Key{Task: t.ID, Attempt: a.N}])
	end, why := processEnd(r.Outcome, r.ExitCode, r.ErrorClass, r.Error, nil, ms.ReviewSpendStop)
	if end == nil {
		return fail(why)
	}
	end.LiveMeter = ms.ReviewLiveMeter
	rec.End = end
	if rec.EndedAt.IsZero() {
		return fail("it was recorded by recovery, with no end")
	}
	if len(r.Violations) > 0 {
		return fail(fmt.Sprintf("the reviewer changed the tree (%s); gogol reverted it, so it is in no recorded tree", violationPaths(r.Violations)))
	}
	if path.Base(filepath.ToSlash(r.PromptPath)) != promptName {
		return fail("its prompt is missing")
	}
	prompt, err := os.ReadFile(filepath.Join(rf.stateDir, r.PromptPath))
	if err != nil {
		return fail("its prompt is missing")
	}
	stdout, err := readLog(rf.stateDir, r.StdoutPath)
	if err != nil {
		return fail("its stdout log is missing")
	}
	stderr, err := readLog(rf.stateDir, r.StderrPath)
	if err != nil {
		return fail("its stderr log is missing")
	}
	if int64(len(stdout)) >= procrun.DefaultMaxLogBytes {
		return fail("its stdout log was cut at the size limit, so the middle of the stream is lost")
	}
	norm := ph.NormalizePrompt(string(prompt))
	rec.PromptSHA256 = PromptSHA256(norm)
	files[promptName] = []byte(norm)
	files[stdoutName] = ph.Scrub(stdout)
	files[stderrName] = ph.Scrub(stderr)
	return &RecordingRef{Task: t.ID, Attempt: a.N, Review: true, Dir: dir, Replayable: true}, rec, files, ""
}

func violationPaths(vs []snapshot.Violation) string {
	var ps []string
	for _, v := range vs {
		ps = append(ps, v.Path)
	}
	sort.Strings(ps)
	if len(ps) > 5 {
		ps = append(ps[:5], fmt.Sprintf("and %d more", len(ps)-5))
	}
	return strings.Join(ps, ", ")
}

func nonEmpty(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

// remaining lists the cassette files, cassette.json included, where one of
// the scrubbed values still occurs: blobs and workflow.json are not
// scrubbed (it would change the recorded trees and the snapshot hash).
func remaining(m Manifest, files map[string][]byte, values []string) []string {
	var out []string
	has := func(b []byte) bool {
		for _, v := range values {
			if bytes.Contains(b, []byte(v)) {
				return true
			}
		}
		return false
	}
	if b, err := json.Marshal(m); err == nil && has(b) {
		out = append(out, ManifestName)
	}
	for name, b := range files {
		if has(b) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
