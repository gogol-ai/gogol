package verify

import (
	"fmt"
	"sort"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Kinds of a judged attempt, as the report names them.
const (
	JudgedCompleted   = "completed"
	JudgedInterrupted = "interrupted after its judgement"
	JudgedPending     = "pending completion"
	JudgedDecided     = "later decided by the operator"
)

// protocolMarker is the index of the run's run.protocol event naming
// judgements, -1 when the run has none: attempts started after it must be
// judged.
func protocolMarker(p *Plan) int {
	for _, e := range p.Events {
		if e.Type == runmodel.EventProtocol {
			if v, ok := e.Int("judgement"); ok && v >= 1 {
				return e.Index
			}
		}
	}
	return -1
}

// ends reports whether e ends attempt n of its task: a finishing
// transition, lane.ready or task.interrupted.
func (e Event) ends(n int) bool {
	if e.Type == "task.interrupted" {
		a, ok := e.Int("attempt")
		return ok && a == n
	}
	return e.finishes(n)
}

// judgementsVsEvents compares each attempt's stored judgement with its
// task.judged event and with the event that ended the attempt, both ways, and
// reports the kind of each judged attempt. The
// judgement's evidence is compared with the ending event, not with the
// attempt row, which later decisions change.
func judgementsVsEvents(p *Plan, task string) []Item {
	c := &judgementCheck{p: p, task: task, marker: protocolMarker(p)}
	c.readJournal()
	c.unknownAttempts()
	for _, a := range p.Attempts[task] {
		c.attemptVsJournal(a)
	}
	return c.out
}

// judgementCheck is one task's comparison of its judgements with the
// journal: what the journal records of them, and the items reported so far.
type judgementCheck struct {
	p      *Plan
	task   string
	marker int // index of the run.protocol event naming judgements, -1 when none

	judged map[int]Event // attempt -> its task.judged
	starts map[int]int   // attempt -> index of its task.running

	out []Item
}

func (c *judgementCheck) bad(what, recorded, now, detail string) {
	c.out = append(c.out, Item{Task: c.task, What: what, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
		Contrib: Mismatch, Count: CountRecord})
}

// readJournal reads each attempt's start and task.judged, reporting an
// attempt judged more than once.
func (c *judgementCheck) readJournal() {
	c.judged = map[int]Event{}
	c.starts = map[int]int{}
	k := 0
	for _, e := range c.p.Events {
		if e.Task != c.task {
			continue
		}
		switch e.Type {
		case "task.running":
			k++
			c.starts[k] = e.Index
		case runmodel.EventJudged:
			if n, ok := e.Int("attempt"); ok {
				if _, dup := c.judged[n]; dup {
					c.bad(fmt.Sprintf("attempt %d judgement", n), "one task.judged", "several", "the journal judges the attempt more than once")
				}
				c.judged[n] = e
			}
		}
	}
}

// unknownAttempts reports, in order, each judged attempt the run does not
// have.
func (c *judgementCheck) unknownAttempts() {
	stored := map[int]bool{}
	for _, a := range c.p.Attempts[c.task] {
		stored[a.N] = true
	}
	for _, n := range sortedKeys(c.judged) {
		if !stored[n] {
			c.bad(fmt.Sprintf("attempt %d judgement", n), "an attempt", "none", "the journal judges an attempt the run does not have")
		}
	}
}

// attemptVsJournal compares one attempt's stored judgement with the
// journal.
func (c *judgementCheck) attemptVsJournal(a runmodel.AttemptRecord) {
	what := fmt.Sprintf("attempt %d judgement", a.N)
	ev, hasEv := c.judged[a.N]
	// The first event after the start (or the judgement) that ends it.
	from := c.starts[a.N]
	if hasEv {
		from = ev.Index
	}
	end := -1
	for _, e := range c.p.Events[from+1:] {
		if e.Task == c.task && e.ends(a.N) {
			end = e.Index
			break
		}
	}
	if !hasEv {
		c.unjudged(a, what, end)
		return
	}
	c.judgedAttempt(a, what, ev, end)
}

// unjudged checks an attempt the journal does not judge: it has no stored
// judgement, and needed none.
func (c *judgementCheck) unjudged(a runmodel.AttemptRecord, what string, end int) {
	if a.Judgement != "" {
		c.bad(what, "absent", "stored", "the attempt has a stored judgement the journal does not record")
		return
	}
	// Must it have one? Only if it started after the marker and its
	// worker returned: ended by a finishing transition.
	if c.marker < 0 || c.starts[a.N] < c.marker || end < 0 {
		return
	}
	fin := c.p.Events[end]
	// Interrupted, or never started (no program ran, so there was
	// no result to judge), or its judgement could not be stored.
	if fin.Type == "task.interrupted" || (fin.Str("reason") == "not_started" && a.NotStarted) || fin.Str("judgement") == "not_recorded" {
		return
	}
	c.bad(what, "absent", fin.Type, "the attempt started after the run recorded judgements and ended without one")
}

// judgedAttempt checks an attempt the journal judges: its stored
// judgement against its task.judged, then against the event ending it.
func (c *judgementCheck) judgedAttempt(a runmodel.AttemptRecord, what string, ev Event, end int) {
	j, ok := c.storedJudgement(a, what, ev)
	if !ok {
		return
	}
	if t := ev.Str("tree_sha256"); t != j.Anchor.Tree {
		c.bad(what+" tree", short12(t), short12(j.Anchor.Tree), "task.judged names another tree than the judgement")
	}
	if j.Anchor.Publishes() && (ev.Str("commit") != j.Anchor.Commit || ev.Str("parent") != j.Anchor.Parent) {
		c.bad(what+" commit", short12(ev.Str("commit")), short12(j.Anchor.Commit), "task.judged names another commit than the judgement")
	}
	if end < 0 {
		if a.Outcome != "" {
			c.bad(what, "an ending event", "none", "the attempt is finished but the journal records no event ending it after its judgement")
			return
		}
		c.out = append(c.out, Item{Task: c.task, What: what, Kind: KindCannotVerify, Contrib: Unverifiable,
			Detail: JudgedPending + ": gogol stopped after the judgement; a resume completes it"})
		return
	}
	c.ending(a, what, j, ev.Str("record_sha256"), end)
}

// storedJudgement reads the attempt's stored judgement, checking it is
// the one its task.judged records and is of this attempt; ok is false
// when it is not, which is reported.
func (c *judgementCheck) storedJudgement(a runmodel.AttemptRecord, what string, ev Event) (rules.Judgement, bool) {
	sum := ev.Str("record_sha256")
	if a.Judgement == "" {
		c.bad(what, short12(sum), "absent", "the journal records a judgement of the attempt that is not stored")
		return rules.Judgement{}, false
	}
	if got := rules.RecordSHA256(a.Judgement); got != sum {
		c.bad(what, short12(sum), short12(got), "the stored judgement does not hash to the record_sha256 of its task.judged: it was changed after it was judged")
		return rules.Judgement{}, false
	}
	j, err := rules.ParseJudgement(a.Judgement)
	if err != nil {
		c.bad(what, short12(sum), "unreadable", err.Error())
		return rules.Judgement{}, false
	}
	if j.Task != c.task || j.Attempt != a.N {
		c.bad(what, fmt.Sprintf("%s attempt %d", c.task, a.N), fmt.Sprintf("%s attempt %d", j.Task, j.Attempt), "the judgement is of another attempt")
		return rules.Judgement{}, false
	}
	return j, true
}

// ending compares a judged attempt with the event that ended it, and
// reports the kind of the judged attempt.
func (c *judgementCheck) ending(a runmodel.AttemptRecord, what string, j rules.Judgement, sum string, end int) {
	fin := c.p.Events[end]
	if fin.Str("record_sha256") != sum {
		c.bad(what+" "+fin.Type, short12(sum), short12(fin.Str("record_sha256")), "the event ending the attempt names another judgement")
		return
	}
	kind := JudgedCompleted
	if fin.Type == "task.interrupted" {
		kind = JudgedInterrupted
		switch r := fin.Str("reason"); executor.ErrorClass(r) {
		case executor.ClassBranchMoved, executor.ClassCommitMissing:
		default:
			c.bad(what+" interruption", "branch_moved or commit_missing", r, "a judged attempt was interrupted for another reason")
		}
		if a.CommitSHA != "" {
			c.bad(what+" commit", "none", short12(a.CommitSHA), "an attempt interrupted after its judgement records a commit")
		}
		c.out = append(c.out, evidenceVsEnding(c.task, what, j, fin)...)
	} else {
		c.out = append(c.out, evidenceVsEnding(c.task, what, j, fin)...)
		if fin.Has("drift_paths") {
			c.out = append(c.out, driftHalt(c.p, c.task, what, j, end)...)
		}
		if fin.Type == "task.needs_human" && (a.ApprovedTreeSHA256 != "" || a.CommitSHA != "") {
			kind = JudgedDecided
		}
	}
	detail := kind
	if fin.Has("recovered") {
		detail += ", completed by resume"
		if tc := fin.Str("tree_check"); tc != "" {
			detail += ", tree_check " + tc
		}
	}
	c.out = append(c.out, Item{Task: c.task, What: what, Kind: KindNote, Detail: detail})
}

// evidenceVsEnding compares the judgement's immutable evidence with the
// event that ended the attempt. The finish copies them without change, so
// each field must be equal, absent on both sides counting as equal:
// outcome and error_class are the judged result's, except for an
// interruption after the judgement (infra_error with its reason as
// class); verdict is the judged verdict; tree_sha256 the judged tree (the
// review's tree when no tree was anchored); commit the prepared commit.
func evidenceVsEnding(task, what string, j rules.Judgement, fin Event) []Item {
	var out []Item
	bad := func(field, recorded, now string) {
		out = append(out, Item{Task: task, What: what + " " + field, Recorded: recorded, Now: now, Kind: KindMismatch,
			Detail: "the judgement disagrees with the event ending the attempt (" + fin.Type + ")", Contrib: Mismatch, Count: CountRecord})
	}
	or := func(s string) string {
		if s == "" {
			return "absent"
		}
		return s
	}
	outcome, class := string(j.Result.Outcome), string(j.Result.ErrorClass)
	if fin.Type == "task.interrupted" {
		outcome, class = string(executor.OutcomeInfraError), fin.Str("reason")
	}
	if o := fin.Str("outcome"); o != outcome {
		bad("outcome", or(outcome), or(o))
	}
	if c := fin.Str("error_class"); c != class {
		bad("error_class", or(class), or(c))
	}
	if v := fin.Str("verdict"); v != string(j.Evidence.Verdict) {
		bad("verdict", or(string(j.Evidence.Verdict)), or(v))
	}
	tree := j.Anchor.Tree
	if tree == "" && j.Evidence.Review != nil {
		tree = j.Evidence.Review.TreeSHA256
	}
	if t := fin.Str("tree_sha256"); t != tree {
		bad("tree", or(short12(tree)), or(short12(t)))
	}
	if c := fin.Str("commit"); c != j.Anchor.Commit {
		bad("commit", or(short12(j.Anchor.Commit)), or(short12(c)))
	}
	if fin.Has("unrecorded_commit") {
		bad("commit", "recorded", "unrecorded_commit")
	}
	return out
}

// driftHalt checks the halt a recovered completion recorded for a changed
// run tree: run.tree_expected naming the judged tree and
// run.halted for the task follow the finishing event at once, written in
// its transaction. No run.halted follows when a halt already stood.
func driftHalt(p *Plan, task, what string, j rules.Judgement, end int) []Item {
	var out []Item
	bad := func(recorded, now, detail string) {
		out = append(out, Item{Task: task, What: what + " drift halt", Recorded: recorded, Now: now, Kind: KindMismatch,
			Detail: detail, Contrib: Mismatch, Count: CountRecord})
	}
	at := func(i int) (Event, bool) {
		if i < len(p.Events) {
			return p.Events[i], true
		}
		return Event{}, false
	}
	te, ok := at(end + 1)
	if !ok || te.Type != runmodel.EventTreeExpected {
		bad(runmodel.EventTreeExpected, te.Type, "the completion reports a changed tree but the expected tree was not recorded with it")
		return out
	}
	if te.Str("tree_sha256") != j.Anchor.Tree {
		bad(short12(j.Anchor.Tree), short12(te.Str("tree_sha256")), "the expected tree recorded with the completion is not its judged tree")
	}
	h, ok := at(end + 2)
	if ok && h.Type == runmodel.EventHalted {
		if h.Task != task || h.Str("reason") != runmodel.HaltRunTreeChanged {
			bad(runmodel.HaltRunTreeChanged+" ("+task+")", h.Str("reason")+" ("+h.Task+")", "the halt recorded with the completion names another cause")
		}
		return out
	}
	if !haltStanding(p, end) {
		bad(runmodel.EventHalted, h.Type, "the completion reports a changed tree but no halt was recorded with it")
	}
	return out
}

// haltStanding reports whether a halt recorded before event i was not
// cleared by then.
func haltStanding(p *Plan, i int) bool {
	standing := false
	for _, e := range p.Events[:i] {
		switch e.Type {
		case runmodel.EventHalted:
			standing = true
		case runmodel.EventHaltCleared:
			standing = false
		}
	}
	return standing
}

// sortedKeys are the attempt numbers of m in order.
func sortedKeys(m map[int]Event) []int {
	out := make([]int, 0, len(m))
	for n := range m {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}
