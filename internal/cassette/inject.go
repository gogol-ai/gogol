package cassette

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Fault kinds of "cassette inject".
const (
	FaultRateLimit        = "rate-limit"
	FaultRateLimitNoReset = "rate-limit-no-reset"
	FaultOverloaded       = "overloaded"
	FaultStall            = "stall"
	FaultCut              = "cut"
	FaultBadLine          = "bad-line"
	FaultNoVerdict        = "no-verdict"
)

// FaultKinds lists the fault kinds in the order the usage text gives them.
var FaultKinds = []string{FaultRateLimit, FaultRateLimitNoReset, FaultOverloaded, FaultStall, FaultCut, FaultBadLine, FaultNoVerdict}

// Modes of "cassette inject".
const (
	ModeInsert  = "insert"
	ModeReplace = "replace"
)

// rateLimitMargin is what the engine adds to a reported reset.
const rateLimitMargin = rules.RateLimitMargin

// defaultStallTimeout is the stall timeout an injected stall records for a
// task that sets none: the built-in runners' min_stall_timeout.
const defaultStallTimeout = 5 * time.Minute

// InjectOptions is one fault to inject.
type InjectOptions struct {
	Task    string
	Attempt int
	Mode    string
	Kind    string
	// ResetsIn is the reset of a rate-limit fault after the attempt's end;
	// Exit the exit code of a cut stream (nil: 1).
	ResetsIn time.Duration
	Exit     *int
}

// InjectResult is what Inject wrote.
type InjectResult struct {
	ID       string
	EndsTask bool
	// Renumbered is the number of the task's recorded attempts an insert
	// moved one up.
	Renumbered int
}

// derived reports whether a kind is made from the recorded attempt's own
// stream (it keeps the attempt's prompt, delta and review) rather than by
// gogol from a template.
func derived(kind string) bool {
	return kind == FaultCut || kind == FaultBadLine || kind == FaultNoVerdict
}

// Inject writes to dst a copy of src with one injected agent attempt. Every
// refusal is a *RefusedError, written before anything is.
func Inject(src *Cassette, dst string, o InjectOptions) (*InjectResult, error) {
	in, err := newInjection(src, dst, o)
	if err != nil {
		return nil, err
	}
	if err := in.reply(); err != nil {
		return nil, err
	}
	if err := in.fate(); err != nil {
		return nil, err
	}
	files, renumbered, err := in.files()
	if err != nil {
		return nil, err
	}
	m := in.manifest(files)
	id, err := Write(dst, &m, files)
	if err != nil {
		return nil, err
	}
	return &InjectResult{ID: id, EndsTask: in.ends, Renumbered: renumbered}, nil
}

// injection is one fault being injected into a cassette: what Inject read
// of the source, then what it decided.
type injection struct {
	src     *Cassette
	o       InjectOptions
	wf      *workflow.Workflow
	t       workflow.Task
	refs    []RecordingRef // the task's recorded agent attempts, no reviews
	base    RecordingRef   // the recorded attempt at o.Attempt
	baseRec *Recording
	exp     Expected
	baseExp ExpectedAttempt
	spec    *runner.Spec

	// The injected attempt's reply and end (reply).
	stdout []byte
	end    *End
	// What the fault does to its task (fate): it counts against
	// max_attempts, gogol waits for a reset, or it ends the task.
	counted, waits, ends bool
}

// newInjection checks o against src and reads what the injection is made
// from.
func newInjection(src *Cassette, dst string, o InjectOptions) (*injection, error) {
	if err := checkInjectOptions(o); err != nil {
		return nil, err
	}
	if err := CheckTarget(dst); err != nil {
		return nil, refused("%v", err)
	}
	raw, err := src.Workflow()
	if err != nil {
		return nil, err
	}
	wf, err := decodeWorkflow(raw)
	if err != nil {
		return nil, refused("the cassette's workflow.json: %v", err)
	}
	ti := slices.IndexFunc(wf.Tasks, func(t workflow.Task) bool { return t.ID == o.Task })
	if ti < 0 {
		return nil, refused("the cassette's workflow has no task %s", o.Task)
	}
	in := &injection{src: src, o: o, wf: wf, t: wf.Tasks[ti], exp: src.Manifest.Expected}
	t := in.t
	if !t.Caps().Replay {
		return nil, refused("task %s is a %s task: only agent attempts can carry an injected fault", t.ID, t.Executor)
	}
	for _, r := range src.Manifest.Recordings {
		if r.Task == o.Task && !r.Review {
			in.refs = append(in.refs, r)
		}
	}
	if len(in.refs) == 0 {
		return nil, refused("the cassette records no agent attempt of task %s", o.Task)
	}
	base, ok := src.Ref(Key{Task: o.Task, Attempt: o.Attempt})
	if !ok {
		var r Replayer
		r.c = src
		return nil, refused("the cassette has no recording for task %s attempt %d; %s", o.Task, o.Attempt, r.records(Key{Task: o.Task, Attempt: o.Attempt}))
	}
	if !base.Replayable {
		return nil, refused("task %s attempt %d is not replayable (%s): a fault cannot be injected there", o.Task, o.Attempt, base.Reason)
	}
	if base.Injected != "" && o.Mode == ModeReplace {
		return nil, refused("task %s attempt %d is already an injected %s fault", o.Task, o.Attempt, base.Injected)
	}
	in.base = base
	if in.baseRec, err = src.Recording(base); err != nil {
		return nil, err
	}
	bi := slices.IndexFunc(in.exp.Attempts, func(x ExpectedAttempt) bool { return x.Task == o.Task && x.Attempt == o.Attempt })
	if bi < 0 {
		return nil, refused("the cassette records no expected facts for task %s attempt %d", o.Task, o.Attempt)
	}
	in.baseExp = in.exp.Attempts[bi]
	if in.baseExp.AfterDecision || in.baseExp.AfterInjection {
		return nil, refused("task %s attempt %d is not compared in a replay (it comes after an operator decision or an injected fault that ends the task): inject before it", o.Task, o.Attempt)
	}
	if in.spec, err = runner.SpecFromConfig(t.Config); err != nil {
		return nil, refused("task %s: the frozen runner: %v", t.ID, err)
	}
	return in, nil
}

// cutExit is the exit code of a cut stream: o.Exit, or 1.
func (in *injection) cutExit() int {
	if in.o.Exit != nil {
		return *in.o.Exit
	}
	return 1
}

// shift is the number in the new cassette of the task's recorded attempt
// n: one up from an inserted fault on.
func (in *injection) shift(n int) int {
	if in.o.Mode == ModeInsert && n >= in.o.Attempt {
		return n + 1
	}
	return n
}

// reply makes the reply and the end of the injected attempt (D3), checked
// with the task's own mapping (D4).
func (in *injection) reply() error {
	o, t, spec, baseRec := in.o, in.t, in.spec, in.baseRec
	session := fmt.Sprintf("injected-%s-%d", o.Task, o.Attempt)
	in.end = &End{Kind: EndExit, ExitCode: intPtr(1)}
	if derived(o.Kind) {
		recorded, err := in.src.Read(path.Join(in.base.Dir, stdoutName))
		if err != nil {
			return err
		}
		if in.stdout, err = deriveStream(o.Kind, spec, t, recorded); err != nil {
			return err
		}
		in.end = baseRec.End
		if o.Kind == FaultCut {
			code := in.cutExit()
			in.end = &End{Kind: EndExit, ExitCode: &code}
		}
	} else {
		if spec.Output.Format != runner.FormatJSONL && o.Kind != FaultStall {
			return refused("runner %s replies in format %s; the injected %s reply is a JSON-lines event stream", spec.Name, spec.Output.Format, o.Kind)
		}
		in.stdout = templateStream(o.Kind, session, baseRec.EndedAt.Add(o.ResetsIn))
		if o.Kind == FaultStall {
			st := t.StallTimeout
			if st <= 0 {
				st = defaultStallTimeout
			}
			in.end = &End{Kind: EndStalled, StallTimeout: st.Seconds(), Silence: st.Seconds()}
		}
	}
	return checkWithRunner(o, spec, in.stdout, baseRec.EndedAt)
}

// fate decides whether the task goes on after the fault, and refuses an
// injection after which a recorded attempt would no longer run (D5).
func (in *injection) fate() error {
	o, t, refs := in.o, in.t, in.refs
	// A rate-limited attempt uses an attempt of max_attempts only when gogol
	// did not wait for its reset; the cassette says which.
	iterCounted, laterCounted, waited := 0, 0, false
	for _, r := range refs {
		rec, err := in.src.Recording(r)
		if err != nil {
			return err
		}
		x, _ := expectedAttempt(in.exp, r.Task, r.Attempt)
		w, err := rateLimitWaited(x)
		if err != nil {
			return err
		}
		if w {
			waited = true
			continue
		}
		if rec.Iteration != in.baseRec.Iteration {
			continue
		}
		if r.Attempt < o.Attempt {
			iterCounted++
		} else {
			laterCounted++
		}
	}
	maxA := max(t.MaxAttempts, 1)
	switch o.Kind {
	case FaultRateLimit:
		if waited {
			return refused("task %s already waited for a rate-limit reset in the recording; what is left of its max_rate_limit_wait cannot be derived from the cassette", t.ID)
		}
		w, beyond := rules.RateLimitWaits(t, 0, o.ResetsIn)
		switch {
		case beyond:
			in.ends = true
		case w:
			in.waits = true
		default:
			in.counted = true // max_rate_limit_wait 0s: the reset is ignored
		}
	case FaultRateLimitNoReset, FaultOverloaded, FaultStall:
		in.counted = true
	case FaultCut, FaultNoVerdict:
		in.ends = true
	}
	if in.counted && iterCounted+1 >= maxA {
		in.ends = true
	}
	switch {
	case o.Mode == ModeInsert && in.ends:
		return refused("the injected %s at task %s attempt %d ends the task (%s): use --replace", o.Kind, t.ID, o.Attempt, endsWhy(o, t, maxA))
	case o.Mode == ModeInsert && in.counted && iterCounted+1+laterCounted > maxA:
		return refused("with the injected %s, recorded attempt %d of task %s could never run: its iteration would need %d counted attempts and max_attempts is %d",
			o.Kind, refs[len(refs)-1].Attempt, t.ID, iterCounted+1+laterCounted, maxA)
	case o.Mode == ModeReplace && !in.ends && o.Kind != FaultBadLine:
		return refused("after the injected %s task %s would retry, and the cassette has no recording for that attempt: use --insert", o.Kind, t.ID)
	}
	if o.Mode == ModeInsert && in.wf.MaxAgentRuns > 0 {
		// The injected attempt reserves its runs when it starts and keeps
		// one unless gogol waits; it is never reviewed (it fails).
		kept := 1
		if in.waits {
			kept = 0
		}
		need, err := agentRunsNeeded(in.wf, in.exp, kept, rules.AttemptRuns(t)-kept)
		if err != nil {
			return err
		}
		if need > in.wf.MaxAgentRuns {
			return refused("with the injected %s an agent attempt of the run could need %d agent runs to start (a reviewed attempt reserves 2) and max_agent_runs is %d: a recorded attempt might never run", o.Kind, need, in.wf.MaxAgentRuns)
		}
	}
	if o.Mode == ModeReplace {
		return checkDroppedExcess(in.src, in.wf, o, in.baseRec, in.ends)
	}
	return nil
}

// files are the new cassette's files (D2): the source's, with the task's
// later attempts moved one up for an insert or the replaced attempt's
// dropped, and the injected attempt's. renumbered is how many attempts
// moved.
func (in *injection) files() (files map[string][]byte, renumbered int, err error) {
	o, baseRec := in.o, in.baseRec
	files = map[string][]byte{}
	for name := range in.src.Manifest.Files {
		b, err := in.src.Read(name)
		if err != nil {
			return nil, 0, err
		}
		files[name] = b
	}
	if o.Mode == ModeInsert {
		var ns []int
		for _, r := range in.refs {
			if r.Attempt >= o.Attempt {
				ns = append(ns, r.Attempt)
			}
		}
		sort.Sort(sort.Reverse(sort.IntSlice(ns)))
		for _, n := range ns {
			if err := moveAttempt(files, o.Task, n, n+1); err != nil {
				return nil, 0, err
			}
		}
		renumbered = len(ns)
		// Check output moves with the attempt it belongs to; the injected
		// attempt has none.
		moveChecks(files, o.Task, o.Attempt)
	}
	dir := recordingDir(o.Task, o.Attempt, false)
	if o.Mode == ModeReplace {
		// The injected attempt holds check output for the checks its
		// expected facts hold: those of the replaced attempt for a bad
		// line, none for any other fault (injectedExpected).
		if o.Kind != FaultBadLine {
			dropChecks(files, o.Task, o.Attempt)
		}
		for name := range files {
			if !strings.HasPrefix(name, dir+"/") {
				continue
			}
			// A fault made from the attempt's own stream keeps its prompt,
			// delta and review; one gogol made keeps nothing.
			keep := derived(o.Kind) && (strings.HasPrefix(name, path.Join(dir, reviewDir)+"/") ||
				name == path.Join(dir, promptName) || name == path.Join(dir, deltaName) || name == path.Join(dir, stderrName))
			if !keep {
				delete(files, name)
			}
		}
	}
	rec := Recording{Task: o.Task, Attempt: o.Attempt, Iteration: baseRec.Iteration, Replayable: true, End: in.end,
		EndedAt: baseRec.EndedAt, Injected: o.Kind}
	if derived(o.Kind) {
		rec.PromptSHA256, rec.DeltaPaths, rec.DeltaSource = baseRec.PromptSHA256, baseRec.DeltaPaths, baseRec.DeltaSource
	} else {
		zero := 0
		rec.DeltaPaths = &zero
		files[path.Join(dir, deltaName)] = []byte("[]")
		files[path.Join(dir, stderrName)] = nil
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	files[path.Join(dir, recordingName)] = b
	files[path.Join(dir, stdoutName)] = in.stdout
	return files, renumbered, nil
}

// manifest is the new cassette's manifest (D6), for its files.
func (in *injection) manifest(files map[string][]byte) Manifest {
	o := in.o
	m := in.src.Manifest
	m.Files = nil
	m.Recordings = in.recordings()
	attempts, reviews := in.expected()
	m.Expected = Expected{Attempts: attempts, Reviews: reviews, Status: in.exp.Status, Tasks: slices.Clone(in.exp.Tasks)}
	if in.ends {
		m.Expected.Tasks = expectedTasks(in.wf, m.Expected, o)
	}
	inj := Injection{Task: o.Task, Attempt: o.Attempt, Kind: o.Kind, Mode: o.Mode, EndsTask: in.ends, From: in.src.ID}
	if o.Kind == FaultRateLimit {
		inj.ResetsIn = o.ResetsIn.String()
	}
	if o.Kind == FaultCut {
		code := in.cutExit()
		inj.Exit = &code
	}
	// Injection.Attempt is the attempt's number in this cassette, which the
	// replay reads (D7): an insertion before an earlier fault moves it too.
	earlier := slices.Clone(in.src.Manifest.Injections)
	for i := range earlier {
		if earlier[i].Task == o.Task {
			earlier[i].Attempt = in.shift(earlier[i].Attempt)
		}
	}
	m.Injections = append(earlier, inj)
	m.Decisions = slices.Clone(in.src.Manifest.Decisions)
	// Metering data stays with the recorded attempts that keep it; the
	// format says whether any remains.
	metered := false
	for _, r := range m.Recordings {
		var rec Recording
		if json.Unmarshal(files[path.Join(r.Dir, recordingName)], &rec) == nil && rec.End.metered() {
			metered = true
		}
	}
	m.Format = formatOf(true, metered)
	return m
}

// recordings are the new manifest's recordings: the task's renumbered or
// the replaced one dropped (a derived fault keeps its review), and the
// injected one, in order.
func (in *injection) recordings() []RecordingRef {
	o := in.o
	var out []RecordingRef
	dir := recordingDir(o.Task, o.Attempt, false)
	for _, r := range in.src.Manifest.Recordings {
		if r.Task == o.Task {
			if o.Mode == ModeReplace && r.Attempt == o.Attempt {
				if r.Review && derived(o.Kind) {
					out = append(out, r)
				}
				continue
			}
			r.Attempt = in.shift(r.Attempt)
			r.Dir = recordingDir(r.Task, r.Attempt, r.Review)
		}
		out = append(out, r)
	}
	out = append(out, RecordingRef{Task: o.Task, Attempt: o.Attempt, Dir: dir, Replayable: true, Injected: o.Kind})
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Task != b.Task {
			return a.Task < b.Task
		}
		if a.Attempt != b.Attempt {
			return a.Attempt < b.Attempt
		}
		return !a.Review && b.Review
	})
	return out
}

// expected are the new manifest's expected attempts and reviews: the
// injected attempt's in its place, the task's renumbered, and, when the
// fault ends its task, what comes after it marked as not compared.
func (in *injection) expected() ([]ExpectedAttempt, []ExpectedReview) {
	o, t := in.o, in.t
	inj := injectedExpected(o, in.baseExp, in.waits)
	var attempts []ExpectedAttempt
	for _, x := range in.exp.Attempts {
		if x.Task == o.Task && x.Attempt == o.Attempt {
			// The injected attempt takes the recorded attempt's place in
			// the list, before it when inserted.
			attempts = append(attempts, inj)
		}
		if x.Task == o.Task {
			switch {
			case x.Attempt == o.Attempt && o.Mode == ModeReplace:
				continue
			case x.Attempt == o.Attempt:
				// The recorded attempt, now after the fault: it starts with
				// a rollback from the fault in a task that rolls back, and
				// the fault took over its own rollback.
				x.Attempt = o.Attempt + 1
				if t.RollsBack() {
					if x.RollbackFrom != 0 {
						x.RollbackBefore = x.RollbackAfter
					} else {
						x.RollbackTreesUnknown = true
					}
					x.RollbackFrom = o.Attempt
				}
			default:
				x.Attempt = in.shift(x.Attempt)
				if x.RollbackFrom != 0 {
					x.RollbackFrom = in.shift(x.RollbackFrom)
				}
			}
		}
		attempts = append(attempts, x)
	}
	var reviews []ExpectedReview
	for _, x := range in.exp.Reviews {
		if x.Task == o.Task {
			if x.Attempt == o.Attempt && o.Mode == ModeReplace && !derived(o.Kind) {
				continue
			}
			x.Attempt = in.shift(x.Attempt)
		}
		reviews = append(reviews, x)
	}
	if in.ends {
		after := downstream(in.wf, o.Task)
		for i := range attempts {
			x := &attempts[i]
			if after[x.Task] || x.Task == o.Task && x.Attempt > o.Attempt {
				x.AfterInjection = true
			}
		}
		for i := range reviews {
			x := &reviews[i]
			if after[x.Task] || x.Task == o.Task && x.Attempt >= o.Attempt {
				x.AfterInjection = true
			}
		}
	}
	return attempts, reviews
}

// checkDroppedExcess refuses a replacement that drops a measured excess of
// the live spend stop when the recorded run has a task that never started:
// the recorded check before a start may have refused it for that excess,
// and a replay without the excess could start it and ask the cassette for
// an attempt it does not hold. A task whose fate an injected fault that
// ends its task decides is not started by the replay either way.
func checkDroppedExcess(src *Cassette, wf *workflow.Workflow, o InjectOptions, baseRec *Recording, ends bool) error {
	excess := 0.0
	dropped := baseRec.End
	if derived(o.Kind) && o.Kind != FaultCut {
		dropped = nil // bad-line and no-verdict keep the recorded end
	}
	if dropped != nil && dropped.LiveMeter != nil {
		excess += dropped.LiveMeter.ExcessUSD
	}
	if !derived(o.Kind) {
		// A fault gogol made drops the attempt's review as well.
		if ref, ok := src.Ref(Key{Task: o.Task, Attempt: o.Attempt, Review: true}); ok {
			if rec, err := src.Recording(ref); err == nil && rec.End != nil && rec.End.LiveMeter != nil {
				excess += rec.End.LiveMeter.ExcessUSD
			}
		}
	}
	if excess <= 0 {
		return nil
	}
	started := map[string]bool{}
	for _, x := range src.Manifest.Expected.Attempts {
		started[x.Task] = true
	}
	var after map[string]bool
	if ends {
		after = downstream(wf, o.Task)
	}
	for _, t := range wf.Tasks {
		if started[t.ID] || after[t.ID] {
			continue
		}
		return refused("task %s attempt %d recorded a measured excess of %s above its cap, which the recorded run counted before every later start, and task %s never started: without that excess a replay could start %s, and the cassette has no attempt of it",
			o.Task, o.Attempt, executor.MicrosUSD(int64(math.Ceil(excess*1e6))), t.ID, t.ID)
	}
	return nil
}

// checkInjectOptions refuses a kind, mode or parameter that does not fit.
func checkInjectOptions(o InjectOptions) error {
	switch {
	case !slices.Contains(FaultKinds, o.Kind):
		return refused("unknown fault kind %q; the kinds are %s", o.Kind, strings.Join(FaultKinds, ", "))
	case o.Mode != ModeInsert && o.Mode != ModeReplace:
		return refused("give exactly one of --insert and --replace")
	case !validName(o.Task) || o.Attempt < 1:
		return refused("--at must be TASK:N with N at least 1")
	case o.Kind == FaultRateLimit && o.ResetsIn <= 0:
		return refused("--fault rate-limit needs --resets-in with a positive duration")
	case o.Kind != FaultRateLimit && o.ResetsIn != 0:
		return refused("--resets-in is only for --fault rate-limit")
	case o.Kind != FaultCut && o.Exit != nil:
		return refused("--exit is only for --fault cut")
	case o.Exit != nil && (*o.Exit < 0 || *o.Exit > 255):
		return refused("--exit must be between 0 and 255")
	case (o.Kind == FaultBadLine || o.Kind == FaultNoVerdict) && o.Mode != ModeReplace:
		return refused("--fault %s changes the recorded attempt's own reply: use --replace", o.Kind)
	}
	return nil
}

// endsWhy says why a fault ends its task.
func endsWhy(o InjectOptions, t workflow.Task, maxA int) string {
	switch o.Kind {
	case FaultCut:
		return "a stream without its result line has class unknown, which is not retried"
	case FaultNoVerdict:
		return "a missing verdict puts the task in needs_human"
	case FaultRateLimit:
		if _, beyond := rules.RateLimitWaits(t, 0, o.ResetsIn); beyond {
			return fmt.Sprintf("the wait of %s exceeds max_rate_limit_wait %s, so the task fails without waiting", o.ResetsIn+rateLimitMargin, t.MaxRateLimitWait)
		}
	}
	return fmt.Sprintf("it is not retried: no attempt left under max_attempts %d", maxA)
}

func expectedAttempt(exp Expected, task string, n int) (ExpectedAttempt, bool) {
	for _, x := range exp.Attempts {
		if x.Task == task && x.Attempt == n {
			return x, true
		}
	}
	return ExpectedAttempt{}, false
}

// rateLimitWaited says whether gogol waited for the reset of a recorded
// attempt; an attempt that is not rate-limited did not wait.
func rateLimitWaited(x ExpectedAttempt) (bool, error) {
	if x.Class != string(executor.ClassRateLimited) {
		return false, nil
	}
	if x.RateLimitWaited == nil {
		return false, refused("task %s attempt %d was rate-limited, and the cassette does not say whether gogol waited for the reset (it was exported before that was recorded): export the run again", x.Task, x.Attempt)
	}
	return *x.RateLimitWaited, nil
}

// agentRunsNeeded is a bound on the agent runs the busiest moment of the
// run asks max_agent_runs for once an attempt that keeps extra runs is
// added: what the run keeps in all, plus the most any attempt reserves
// when it starts beyond what it keeps (a reviewed
// attempt reserves 2 and gives the review's back when no review ran; an
// attempt after which gogol waited gives its own back). Taking every
// attempt as starting last errs on the side of refusing.
func agentRunsNeeded(wf *workflow.Workflow, exp Expected, extra, extraSlack int) (int, error) {
	tasks := map[string]workflow.Task{}
	for _, t := range wf.Tasks {
		tasks[t.ID] = t
	}
	reviewed := map[string]bool{}
	for _, x := range exp.Reviews {
		reviewed[fmt.Sprintf("%s.%d", x.Task, x.Attempt)] = true
	}
	kept, slack := extra, extraSlack
	for _, x := range exp.Attempts {
		if !x.Agent {
			continue
		}
		w, err := rateLimitWaited(x)
		if err != nil {
			return 0, err
		}
		k := 0
		if !w {
			k++
		}
		if reviewed[fmt.Sprintf("%s.%d", x.Task, x.Attempt)] {
			k++
		}
		kept += k
		slack = max(slack, rules.AttemptRuns(tasks[x.Task])-k)
	}
	return kept + slack, nil
}

// injectedExpected is what the replay expects of the injected attempt.
func injectedExpected(o InjectOptions, base ExpectedAttempt, waits bool) ExpectedAttempt {
	if o.Kind == FaultBadLine {
		base.Injected = o.Kind
		return base
	}
	x := ExpectedAttempt{Task: o.Task, Attempt: o.Attempt, Agent: true, Injected: o.Kind,
		RollbackFrom: base.RollbackFrom, RollbackBefore: base.RollbackBefore, RollbackAfter: base.RollbackAfter,
		RollbackTreesUnknown: base.RollbackTreesUnknown}
	switch o.Kind {
	case FaultRateLimit, FaultRateLimitNoReset:
		x.Outcome, x.Class = string(executor.OutcomeFailed), string(executor.ClassRateLimited)
	case FaultOverloaded:
		x.Outcome, x.Class = string(executor.OutcomeFailed), string(executor.ClassTransient)
	case FaultStall:
		x.Outcome, x.Class = string(executor.OutcomeTimeout), string(executor.ClassStalled)
	case FaultCut:
		x.Outcome, x.Class = string(executor.OutcomeFailed), string(executor.ClassUnknown)
	case FaultNoVerdict:
		x.Outcome, x.Verdict = string(executor.OutcomeSucceeded), string(runmodel.VerdictMissing)
	}
	if waits {
		x.WaitSeconds = (o.ResetsIn + rateLimitMargin).Seconds()
	}
	if x.Class == string(executor.ClassRateLimited) {
		x.RateLimitWaited = &waits
	}
	return x
}

// Task states of ExpectedTask beyond engine's: the dependent starts (its
// result is not compared), or its fate is not predicted.
const (
	TaskStarts       = string(rules.Starts)
	TaskNotPredicted = "not_predicted"
)

// expectedTasks adds to exp's task states those an injected fault that
// ends task o.Task predicts: the task's own (failed, or needs_human after a
// missing verdict) and its dependents', from the trigger rules
// applied by the engine's own rules. A dependent whose fate depends on a
// result that is not predicted is listed as not predicted, so that the
// comparison still knows it is affected.
func expectedTasks(wf *workflow.Workflow, exp Expected, o InjectOptions) []ExpectedTask {
	state := runmodel.Failed
	if o.Kind == FaultNoVerdict {
		state = runmodel.NeedsHuman
	}
	known := map[string]runmodel.TaskState{}
	for _, t := range exp.Tasks {
		if t.State != TaskStarts && t.State != TaskNotPredicted {
			known[t.Task] = runmodel.TaskState(t.State)
		}
	}
	// A task the fault does not touch keeps its recorded end when that end
	// is known to be a success: its last attempt passed, and so did its
	// review if it had one.
	last := map[string]ExpectedAttempt{}
	for _, x := range exp.Attempts {
		if x.Attempt > last[x.Task].Attempt {
			last[x.Task] = x
		}
	}
	reviewOf := map[string]ExpectedReview{}
	for _, r := range exp.Reviews {
		reviewOf[fmt.Sprintf("%s.%d", r.Task, r.Attempt)] = r
	}
	for id, x := range last {
		if _, ok := known[id]; ok || x.AfterDecision || x.AfterInjection {
			continue
		}
		r, reviewed := reviewOf[fmt.Sprintf("%s.%d", id, x.Attempt)]
		if x.Outcome == string(executor.OutcomeSucceeded) && x.Verdict == string(runmodel.VerdictPass) && (!reviewed || r.Verdict == string(runmodel.VerdictPass)) {
			known[id] = runmodel.Succeeded
		}
	}
	pred := rules.PredictDownstream(wf.Tasks, o.Task, state, known)
	pred[o.Task] = state
	for id := range downstream(wf, o.Task) {
		if _, ok := pred[id]; !ok {
			pred[id] = TaskNotPredicted
		}
	}
	out := slices.DeleteFunc(slices.Clone(exp.Tasks), func(t ExpectedTask) bool {
		_, ok := pred[t.Task]
		return ok
	})
	for id, st := range pred {
		out = append(out, ExpectedTask{Task: id, State: string(st)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Task < out[j].Task })
	return out
}

// downstream is the set of tasks that depend on task, directly or not.
func downstream(wf *workflow.Workflow, task string) map[string]bool {
	out := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, t := range wf.Tasks {
			if out[t.ID] {
				continue
			}
			for _, d := range t.DependsOn {
				if d == task || out[d] {
					out[t.ID], changed = true, true
					break
				}
			}
		}
	}
	return out
}

// moveAttempt moves the files of attempt from of task, its review included,
// to attempt to, and renumbers their recordings.
func moveAttempt(files map[string][]byte, task string, from, to int) error {
	src, dst := recordingDir(task, from, false)+"/", recordingDir(task, to, false)+"/"
	var names []string
	for name := range files {
		if strings.HasPrefix(name, src) {
			names = append(names, name)
		}
	}
	for _, name := range names {
		b := files[name]
		delete(files, name)
		if path.Base(name) == recordingName {
			var rec Recording
			if err := json.Unmarshal(b, &rec); err != nil {
				return invalid("%s: %v", name, err)
			}
			rec.Attempt = to
			b, _ = json.MarshalIndent(rec, "", "  ")
		}
		files[dst+strings.TrimPrefix(name, src)] = b
	}
	return nil
}

// templateStream is the reply gogol makes for a fault kind: claude's
// stream-json shape (internal/runner/testdata), with reset the time a
// rate-limit fault reports.
func templateStream(kind, session string, reset time.Time) []byte {
	line := func(v map[string]any) string {
		b, _ := json.Marshal(v)
		return string(b) + "\n"
	}
	result := func(status int) string {
		return line(map[string]any{"type": "result", "subtype": "success", "is_error": true, "api_error_status": status,
			"result": fmt.Sprintf("API Error: %d (injected by gogol cassette inject)", status), "session_id": session,
			"total_cost_usd": 0, "num_turns": 1, "permission_denials": []any{},
			"usage": map[string]any{"input_tokens": 0, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0, "output_tokens": 0}})
	}
	s := line(map[string]any{"type": "system", "subtype": "init", "session_id": session, "model": "injected", "gogol_injected": kind})
	switch kind {
	case FaultRateLimit:
		s += line(map[string]any{"type": "rate_limit_event", "session_id": session,
			"rate_limit_info": map[string]any{"status": "rejected", "resetsAt": reset.Unix(), "rateLimitType": "five_hour"}})
		s += result(429)
	case FaultRateLimitNoReset:
		s += result(429)
	case FaultOverloaded:
		s += result(529)
	}
	return []byte(s)
}

// deriveStream makes the reply of a fault from the recorded attempt's own
// stream: the lines the runner reads its reply text from are its result.
func deriveStream(kind string, spec *runner.Spec, t workflow.Task, recorded []byte) ([]byte, error) {
	o := spec.Output
	if o.Format != runner.FormatJSONL || o.Text == nil || len(o.Text.Where) == 0 {
		return nil, refused("runner %s does not read its reply from selected lines of a JSON-lines stream, so a %s fault cannot be made from the recorded stream", spec.Name, kind)
	}
	if kind == FaultNoVerdict && t.Verdict != workflow.VerdictRequired {
		return nil, refused("task %s takes no verdict, so a missing one changes nothing", t.ID)
	}
	lines := bytes.SplitAfter(recorded, []byte("\n"))
	isResult := func(ln []byte) (map[string]any, bool) {
		var m map[string]any
		if json.Unmarshal(bytes.TrimSpace(ln), &m) != nil {
			return nil, false
		}
		return m, lineMatches(m, o.Text.Where)
	}
	var out bytes.Buffer
	changed := false
	switch kind {
	case FaultCut:
		for _, ln := range lines {
			if _, ok := isResult(ln); ok {
				changed = true
				continue
			}
			out.Write(ln)
		}
		if !changed {
			return nil, refused("the recorded stream has no line the runner reads its reply from; nothing to cut")
		}
	case FaultBadLine:
		for _, ln := range lines {
			if m, ok := isResult(ln); !changed && m != nil && !ok {
				out.WriteString("{\"gogol_injected\": unparsable line\n")
				changed = true
				continue
			}
			out.Write(ln)
		}
		if !changed {
			return nil, refused("the recorded stream has no JSON line other than its result to make unparsable")
		}
	case FaultNoVerdict:
		last := -1
		for i, ln := range lines {
			if _, ok := isResult(ln); ok {
				last = i
			}
		}
		if last < 0 {
			return nil, refused("the recorded stream has no line the runner reads its reply from")
		}
		m, _ := isResult(lines[last])
		text, ok := walkPath(m, o.Text.Path)
		s, isString := text.(string)
		if !ok || !isString {
			return nil, refused("the recorded reply has no text at %q", o.Text.Path)
		}
		trimmed := dropVerdictLine(s)
		if trimmed == s {
			return nil, refused("the recorded reply has no verdict line to remove")
		}
		setPath(m, o.Text.Path, trimmed)
		b, _ := json.Marshal(m)
		for i, ln := range lines {
			if i == last {
				out.Write(b)
				out.WriteString("\n")
				continue
			}
			out.Write(ln)
		}
	}
	return out.Bytes(), nil
}

// checkWithRunner refuses a fault the task's runner mapping does not read
// as its kind says.
func checkWithRunner(o InjectOptions, spec *runner.Spec, stdout []byte, ended time.Time) error {
	if o.Kind == FaultStall {
		return nil // decided by the process end, not the reply
	}
	resp, perr := runner.ParseResponse(spec.Output, stdout)
	want := map[string]executor.ErrorClass{FaultRateLimit: executor.ClassRateLimited, FaultRateLimitNoReset: executor.ClassRateLimited,
		FaultOverloaded: executor.ClassTransient}
	switch o.Kind {
	case FaultRateLimit, FaultRateLimitNoReset, FaultOverloaded:
		if executor.ErrorClass(resp.Class) != want[o.Kind] {
			return refused("runner %s maps no class %s for the injected %s reply (it gives %q); inject needs a runner whose output.classes classify it (a project can shadow the runner)",
				spec.Name, want[o.Kind], o.Kind, resp.Class)
		}
		if o.Kind == FaultRateLimit {
			if at, _ := resp.ResetTime(ended); at == nil {
				return refused("runner %s reads no reset time from the injected rate-limit reply; inject needs an output.reset_at mapping", spec.Name)
			}
		}
	case FaultCut:
		if perr == nil {
			return refused("runner %s still reads a reply from the stream without its result line", spec.Name)
		}
	case FaultBadLine:
		if perr != nil || resp.SkippedLines == 0 {
			return refused("runner %s does not read the stream with the unparsable line as the recorded reply", spec.Name)
		}
	case FaultNoVerdict:
		if v, _ := runmodel.ParseVerdict(resp.Text); perr != nil || v != runmodel.VerdictMissing {
			return refused("runner %s still reads a verdict from the reply without its verdict line", spec.Name)
		}
	}
	return nil
}

// dropVerdictLine removes the last non-empty line of a reply when it is a
// JSON object (a verdict line).
func dropVerdictLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "{") {
			return strings.TrimRight(strings.Join(lines[:i], "\n"), "\n")
		}
		return s
	}
	return s
}

// lineMatches reports whether a decoded line has every value of where, at
// dotted paths, as a runner's where does.
func lineMatches(m map[string]any, where map[string]string) bool {
	for k, want := range where {
		v, ok := walkPath(m, k)
		if !ok || fmt.Sprint(v) != want {
			return false
		}
	}
	return true
}

func walkPath(m map[string]any, p string) (any, bool) {
	var cur any = m
	for _, part := range strings.Split(p, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = mm[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func setPath(m map[string]any, p string, v any) {
	parts := strings.Split(p, ".")
	cur := m
	for _, part := range parts[:len(parts)-1] {
		next, _ := cur[part].(map[string]any)
		if next == nil {
			return
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = v
}

func intPtr(n int) *int { return &n }
