package cassette

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Comparison is the result of comparing a replayed run with the recording. It
// is printed, never journaled.
type Comparison struct {
	Cassette string // short id
	// Attempts and Reviews are the numbers compared.
	Attempts, Reviews int
	// Differences are one line each; empty when everything compared matches.
	Differences []string
	// Details are the lines printed below a difference, by its index in
	// Differences: for differing checks, each diverged check with its
	// command and the end of both outputs. They are not facts and are not
	// counted.
	Details map[int][]string
	// Drifts are the prompt drifts accepted; Unused the recordings never
	// asked for; CutOff says the recording continued after an operator
	// decision, from which nothing was compared.
	Drifts []string
	Unused []string
	CutOff string
	// Injections describes the faults injected into the cassette, one line
	// each; Edited says it was re-hashed after a hand edit; ExpectedDrifts
	// are the prompt drifts served after an injected fault; InjectionCutOff
	// says what an injected fault that ends its task left uncompared.
	Injections      []string
	Edited          bool
	ExpectedDrifts  []string
	InjectionCutOff []string
	Matches         bool
	// SnapshotEqual: the replay ran the cassette's workflow snapshot.
	SnapshotEqual bool
}

// Compare compares replayed run runID with c's expected facts. repo is a
// directory of the repository holding the replayed run's commits, which
// git reads; rp, if set, tells which recordings the replay used and which drifts it accepted.
func Compare(ctx context.Context, s CompareStore, c *Cassette, runID, repo string, git Commits, rp *Replayer) (*Comparison, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	k := &comparer{
		ctx: ctx, s: s, c: c, runID: runID, repo: repo, git: git, rp: rp,
		cmp: &Comparison{Cassette: c.Short(), SnapshotEqual: run.SHA256 == c.Manifest.SnapshotSHA256},
	}
	// view is where the replayed run's check logs are, when a replay ran.
	if rp != nil {
		k.view = &checkView{stateDir: rp.stateDir, ph: rp.ph}
	}
	if err := k.loadAttempts(run.Snapshot); err != nil {
		return nil, err
	}
	k.noteInjections()
	k.noteUncompared()
	k.compareAttempts()
	if err := k.compareTaskStates(); err != nil {
		return nil, err
	}
	k.reportUnrecordedAttempts()
	k.compareReviews()
	if !k.cut {
		k.reportUnrecordedReviews()
		if string(run.Status) != c.Manifest.Expected.Status && !k.ended {
			k.diff("run: status %s recorded, %s replayed", c.Manifest.Expected.Status, run.Status)
		}
	}
	k.noteRecordingUse()
	k.cmp.Matches = len(k.cmp.Differences) == 0
	return k.cmp, nil
}

// attemptKey names one attempt of a task in the replayed run.
type attemptKey struct {
	task string
	n    int
}

// comparer carries the state of one Compare between its steps.
type comparer struct {
	ctx   context.Context
	s     CompareStore
	c     *Cassette
	runID string
	repo  string
	git   Commits
	rp    *Replayer
	cmp   *Comparison
	view  *checkView

	// got are the replayed attempts, checks their checks, order the order
	// they were read in.
	got    map[attemptKey]runmodel.AttemptRecord
	checks map[attemptKey][]runmodel.CheckRecord
	order  []attemptKey
	// skipped are the recordings an injected fault that ends its task leaves
	// unreached: not compared, and not reported as never used.
	skipped map[Key]bool
	// affected are the tasks whose path an injected fault changed: only
	// their unrecorded attempts and reviews go unreported; other tasks stay
	// strict.
	affected map[string]bool
	// cut: the recording was resumed with an operator decision; ended: an
	// injected fault ends its task.
	cut, ended bool
	// expected and reviewed are the attempts and reviews the recording has.
	expected, reviewed map[attemptKey]bool
}

func (k *comparer) diff(format string, a ...any) {
	k.cmp.Differences = append(k.cmp.Differences, fmt.Sprintf(format, a...))
}

// same reports a fact that differs.
func (k *comparer) same(where, what, rec, rep string) {
	if rec != rep {
		k.diff("%s: %s %s recorded, %s replayed", where, what, nonEmpty(rec, "none"), nonEmpty(rep, "none"))
	}
}

// sameHash compares whole hashes; only the message shortens them.
func (k *comparer) sameHash(where, what, rec, rep string) {
	if rec != rep {
		k.diff("%s: %s %s recorded, %s replayed", where, what, nonEmpty(short(rec), "none"), nonEmpty(short(rep), "none"))
	}
}

// loadAttempts reads the replayed attempts and their checks of every task
// the recording or the replayed workflow names, in task id order.
func (k *comparer) loadAttempts(snapshot []byte) error {
	k.got = map[attemptKey]runmodel.AttemptRecord{}
	k.checks = map[attemptKey][]runmodel.CheckRecord{}
	tasks := map[string]bool{}
	for _, x := range k.c.Manifest.Expected.Attempts {
		tasks[x.Task] = true
	}
	var wf workflowTasks
	_ = wf.load(snapshot)
	for _, id := range wf.ids {
		tasks[id] = true
	}
	ids := make([]string, 0, len(tasks))
	for id := range tasks {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		atts, err := k.s.Attempts(k.ctx, k.runID, id)
		if err != nil {
			return err
		}
		for _, a := range atts {
			ak := attemptKey{id, a.N}
			k.got[ak] = a
			k.order = append(k.order, ak)
			if k.checks[ak], err = k.s.Checks(k.ctx, a.ID); err != nil {
				return err
			}
			if strings.Contains(a.Error, "replay: ") {
				k.diff("%s attempt %d: %s", id, a.N, replayError(a.Error))
			}
		}
	}
	return nil
}

// noteInjections describes the cassette's injected faults and what those
// that end their task leave uncompared.
func (k *comparer) noteInjections() {
	for _, in := range k.c.Manifest.Injections {
		k.cmp.Injections = append(k.cmp.Injections, injectionText(in))
		if in.EndsTask {
			k.cmp.InjectionCutOff = append(k.cmp.InjectionCutOff, fmt.Sprintf(
				"the injected fault at %s attempt %d ends the task; its later attempts, the facts of the tasks after it and the final status are not compared, only the task states it predicts", in.Task, in.Attempt))
		}
	}
	k.cmp.Edited = k.c.Manifest.Edited
}

// noteUncompared works out what the comparison leaves out: the recordings
// an injected fault left unreached, the tasks it affected, and everything
// after a recorded operator decision.
func (k *comparer) noteUncompared() {
	m := k.c.Manifest
	k.skipped = map[Key]bool{}
	for _, x := range m.Expected.Attempts {
		if x.AfterInjection {
			k.skipped[Key{x.Task, x.Attempt, false}] = true
		}
	}
	for _, x := range m.Expected.Reviews {
		if x.AfterInjection {
			k.skipped[Key{x.Task, x.Attempt, true}] = true
		}
	}
	k.cut = len(m.Decisions) > 0
	k.ended = len(k.cmp.InjectionCutOff) > 0
	k.affected = map[string]bool{}
	for _, x := range m.Expected.Tasks {
		k.affected[x.Task] = true
	}
	for sk := range k.skipped {
		k.affected[sk.Task] = true
	}
	if k.cut {
		d := m.Decisions[0]
		k.cmp.CutOff = fmt.Sprintf("the recorded run was resumed with an operator decision (%s %s); attempts started after it and the final status are not compared",
			strings.TrimPrefix(d.Kind, "operator_"), d.Task)
	}
}

// compareAttempts compares each recorded attempt the replay could reach
// with the replayed one.
func (k *comparer) compareAttempts() {
	k.expected = map[attemptKey]bool{}
	for _, x := range k.c.Manifest.Expected.Attempts {
		ak := attemptKey{x.Task, x.Attempt}
		k.expected[ak] = true
		if x.AfterDecision || x.AfterInjection {
			continue
		}
		a, ok := k.got[ak]
		if !ok {
			k.diff("%s attempt %d: recorded (%s), not run in the replay", x.Task, x.Attempt, nonEmpty(x.Outcome, "open"))
			continue
		}
		k.cmp.Attempts++
		where := fmt.Sprintf("%s attempt %d", x.Task, x.Attempt)
		k.compareDecision(where, x, a)
		if x.Injected != "" && x.Injected != FaultBadLine {
			// A fault gogol made is compared on what it decides and the
			// rollback before it: its checks, tree and commit
			// cannot be derived from the recording.
			continue
		}
		k.compareWork(where, x, a, k.checks[ak])
	}
}

// compareDecision compares what an attempt decided and the rollback before
// it.
func (k *comparer) compareDecision(where string, x ExpectedAttempt, a runmodel.AttemptRecord) {
	k.same(where, "outcome", x.Outcome, string(a.Outcome))
	k.same(where, "class", x.Class, string(a.ErrorClass))
	k.same(where, "verdict", x.Verdict, string(a.Verdict))
	if x.WaitSeconds > 0 {
		sameWait(where, x.WaitSeconds, a, k.diff)
	}
	if x.RateLimitWaited != nil {
		k.same(where, "rate-limit wait", waitedText(*x.RateLimitWaited), waitedText(a.Waited()))
	}
	// The rollback before an attempt, injected or not: an injected
	// attempt takes over the recorded attempt's.
	k.same(where, "rollback from attempt", itoa(x.RollbackFrom), itoa(a.RollbackFrom))
	var before, after string
	if r := a.Rollback; r != nil {
		before, after = r.TreeBefore, r.TreeAfter
	}
	if !x.RollbackTreesUnknown {
		k.sameHash(where, "rollback tree before", x.RollbackBefore, before)
		k.sameHash(where, "rollback tree after", x.RollbackAfter, after)
	}
}

// compareWork compares what an attempt produced: its checks, write
// violations, tree and run commit.
func (k *comparer) compareWork(where string, x ExpectedAttempt, a runmodel.AttemptRecord, checks []runmodel.CheckRecord) {
	rc := ""
	if a.ResultCheck != nil {
		rc = a.ResultCheck.Kind
	}
	k.same(where, "result check", x.ResultCheck, rc)
	if rec, rep := checksText(x.Checks), checksText(expectChecks(checks)); rec != rep {
		k.same(where, "checks", rec, rep)
		if k.cmp.Details == nil {
			k.cmp.Details = map[int][]string{}
		}
		k.cmp.Details[len(k.cmp.Differences)-1] = checkDetail(k.c, x, checks, k.view)
	}
	var vs []string
	for _, v := range a.Violations {
		vs = append(vs, v.Path)
	}
	k.same(where, "write violations", strings.Join(x.Violations, ", "), strings.Join(vs, ", "))
	if x.Tree != a.TreeSHA256 {
		k.diff("%s: tree %s recorded, %s replayed", where, nonEmpty(short(x.Tree), "none"), nonEmpty(short(a.TreeSHA256), "none"))
	}
	switch {
	case x.CommitTree == "unknown":
	case x.CommitTree == "" && a.CommitSHA == "":
	case a.CommitSHA == "":
		k.diff("%s: run commit with tree %s recorded, none replayed", where, short(x.CommitTree))
	default:
		tree := commitTree(k.ctx, k.git, k.repo, a.CommitSHA)
		k.sameHash(where, "run commit tree", x.CommitTree, tree)
	}
}

// compareTaskStates compares the task states an injected fault predicts: the
// faulted task's own, and its dependents' as the trigger
// rules decide.
func (k *comparer) compareTaskStates() error {
	if len(k.c.Manifest.Expected.Tasks) == 0 {
		return nil
	}
	trs, err := k.s.TaskRuns(k.ctx, k.runID)
	if err != nil {
		return err
	}
	states := map[string]runmodel.TaskState{}
	for _, tr := range trs {
		states[tr.TaskID] = tr.State
	}
	ran := map[string]bool{}
	for ak := range k.got {
		ran[ak.task] = true
	}
	for _, x := range k.c.Manifest.Expected.Tasks {
		st := states[x.Task]
		switch x.State {
		case TaskNotPredicted:
		case TaskStarts:
			if !ran[x.Task] || st == runmodel.Blocked || st == runmodel.Pending {
				k.diff("%s: starts after the injected fault (trigger rule), %s in the replay", x.Task, nonEmpty(string(st), "absent"))
			}
		default:
			if string(st) != x.State {
				k.diff("%s: state %s expected after the injected fault, %s replayed", x.Task, x.State, nonEmpty(string(st), "absent"))
			}
		}
	}
	return nil
}

// reportUnrecordedAttempts reports the replayed attempts the recording does
// not have.
func (k *comparer) reportUnrecordedAttempts() {
	for _, ak := range k.order {
		// After a recorded decision the recording itself goes on with
		// attempts a replay cannot reach the same way: none is compared.
		if !k.expected[ak] && !k.cut && !k.affected[ak.task] {
			k.diff("%s attempt %d: not in the recording, run in the replay (%s)", ak.task, ak.n, nonEmpty(string(k.got[ak].Outcome), "open"))
		}
	}
}

// compareReviews compares each recorded review the replay could reach with
// the replayed one.
func (k *comparer) compareReviews() {
	k.reviewed = map[attemptKey]bool{}
	for _, x := range k.c.Manifest.Expected.Reviews {
		ak := attemptKey{x.Task, x.Attempt}
		k.reviewed[ak] = true
		if x.AfterDecision || x.AfterInjection {
			continue
		}
		a, ok := k.got[ak]
		where := fmt.Sprintf("%s attempt %d review", x.Task, x.Attempt)
		if !ok || a.Review == nil {
			k.diff("%s: recorded (%s), not run in the replay", where, nonEmpty(x.Verdict, x.Outcome))
			continue
		}
		k.cmp.Reviews++
		k.compareReview(where, x, a.Review)
	}
}

func (k *comparer) compareReview(where string, x ExpectedReview, r *runmodel.ReviewRecord) {
	if x.Outcome != string(r.Outcome) {
		k.diff("%s: outcome %s recorded, %s replayed", where, x.Outcome, r.Outcome)
	}
	if x.Class != string(r.ErrorClass) {
		k.diff("%s: class %s recorded, %s replayed", where, nonEmpty(x.Class, "none"), nonEmpty(string(r.ErrorClass), "none"))
	}
	if x.Verdict != string(r.Verdict) {
		k.diff("%s: verdict %s recorded, %s replayed", where, nonEmpty(x.Verdict, "none"), nonEmpty(string(r.Verdict), "none"))
	}
	if x.Tree != r.TreeSHA256 {
		k.diff("%s: tree %s recorded, %s replayed", where, nonEmpty(short(x.Tree), "none"), nonEmpty(short(r.TreeSHA256), "none"))
	}
	if x.ChangedPaths != r.ChangedPaths {
		k.diff("%s: %d changed paths recorded, %d replayed", where, x.ChangedPaths, r.ChangedPaths)
	}
}

// reportUnrecordedReviews reports the replayed reviews the recording does
// not have.
func (k *comparer) reportUnrecordedReviews() {
	for _, ak := range k.order {
		if a := k.got[ak]; a.Review != nil && !k.reviewed[ak] && !k.affected[ak.task] {
			k.diff("%s attempt %d review: not in the recording, run in the replay", ak.task, ak.n)
		}
	}
}

// noteRecordingUse records the drifts the replay accepted and the
// recordings it never asked for.
func (k *comparer) noteRecordingUse() {
	if k.rp == nil {
		return
	}
	k.cmp.Drifts = k.rp.Drifts()
	k.cmp.ExpectedDrifts = k.rp.ExpectedDrifts()
	for _, ref := range k.c.Manifest.Recordings {
		if !k.rp.Used(ref.key()) && !k.skipped[ref.key()] {
			k.cmp.Unused = append(k.cmp.Unused, ref.key().String())
		}
	}
}

// replayError is the "replay: ..." part of an error.
func replayError(e string) string {
	if i := strings.Index(e, "replay: "); i >= 0 {
		return e[i:]
	}
	return e
}

func expectChecks(cs []runmodel.CheckRecord) []ExpectedCheck {
	var out []ExpectedCheck
	for _, c := range cs {
		out = append(out, ExpectedCheck{Name: c.Name, Outcome: string(c.Outcome), ExitCode: c.ExitCode})
	}
	return out
}

func checksText(cs []ExpectedCheck) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = c.Name + " " + c.Outcome
		if c.ExitCode != nil {
			parts[i] += fmt.Sprintf(" (exit %d)", *c.ExitCode)
		}
	}
	return strings.Join(parts, ", ")
}

func itoa(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprint(n)
}

// Lines renders the comparison as printed after a replay.
func (cmp *Comparison) Lines() []string {
	var out []string
	if cmp.SnapshotEqual {
		out = append(out, "Replay: the replay ran the recorded workflow snapshot")
	} else {
		out = append(out, "Replay: the replay ran another workflow snapshot than the recording")
	}
	if cmp.Edited {
		out = append(out, "Replay: the cassette was edited by hand (gogol cassette rehash); its recorded facts were not updated by gogol")
	}
	for _, in := range cmp.Injections {
		out = append(out, "Replay: injected fault: "+in)
	}
	if cmp.CutOff != "" {
		out = append(out, "Replay: "+cmp.CutOff)
	}
	for _, l := range cmp.InjectionCutOff {
		out = append(out, "Replay: "+l)
	}
	for _, d := range cmp.Drifts {
		out = append(out, "Replay: prompt drift accepted: "+d)
	}
	for _, d := range cmp.ExpectedDrifts {
		out = append(out, "Replay: expected prompt drift after the injected fault: "+d)
	}
	if len(cmp.Unused) > 0 {
		out = append(out, "Replay: recordings never used: "+strings.Join(cmp.Unused, "; "))
	}
	if cmp.Matches {
		out = append(out, fmt.Sprintf("Replay: %s and %s match the recording (cassette %s)",
			plural(cmp.Attempts, "attempt"), plural(cmp.Reviews, "review"), cmp.Cassette))
		return out
	}
	verb := "differ"
	if len(cmp.Differences) == 1 {
		verb = "differs"
	}
	out = append(out, fmt.Sprintf("Replay: %s %s from the recording (cassette %s):", plural(len(cmp.Differences), "fact"), verb, cmp.Cassette))
	for i, d := range cmp.Differences {
		out = append(out, "  "+d)
		for _, l := range cmp.Details[i] {
			out = append(out, "    "+l)
		}
	}
	return out
}

func plural(n int, w string) string {
	if n == 1 {
		return "1 " + w
	}
	return fmt.Sprintf("%d %ss", n, w)
}

// workflowTasks reads the task ids of a snapshot.
type workflowTasks struct{ ids []string }

func (w *workflowTasks) load(snapshot []byte) error {
	wf, err := decodeWorkflow(snapshot)
	if err != nil {
		return err
	}
	for _, t := range wf.Tasks {
		w.ids = append(w.ids, t.ID)
	}
	return nil
}

func decodeWorkflow(b []byte) (*workflow.Workflow, error) {
	var wf workflow.Workflow
	if err := json.Unmarshal(b, &wf); err != nil {
		return nil, err
	}
	return &wf, nil
}

// waitTolerance is how far a replayed rate-limit wait may be from the one
// an injection expects: the replay's end is not the recording's.
const waitTolerance = 5 * time.Second

// sameWait compares the wait a replayed attempt scheduled with the one its
// injection expects.
func sameWait(where string, want float64, a runmodel.AttemptRecord, diff func(string, ...any)) {
	w := time.Duration(want * float64(time.Second))
	if a.WaitUntil == nil || a.FinishedAt == nil {
		diff("%s: a rate-limit wait of %s expected, none replayed", where, w.Round(time.Second))
		return
	}
	got := a.WaitUntil.Sub(*a.FinishedAt)
	if d := got - w; d > waitTolerance || d < -waitTolerance {
		diff("%s: a rate-limit wait of %s expected, %s replayed", where, w.Round(time.Second), got.Round(time.Second))
	}
}

// injectionText describes an injection as the replay prints it.
func injectionText(in Injection) string {
	s := fmt.Sprintf("%s at %s attempt %d (%s", in.Kind, in.Task, in.Attempt, in.Mode)
	if in.ResetsIn != "" {
		s += ", resets in " + in.ResetsIn
	}
	if in.Exit != nil {
		s += fmt.Sprintf(", exit %d", *in.Exit)
	}
	return s + ", into cassette " + short(in.From) + ")"
}

func waitedText(w bool) string {
	if w {
		return "waited"
	}
	return "not waited"
}
