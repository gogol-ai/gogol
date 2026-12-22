package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Plan is the in-memory copy of a run that verify judges:
// everything is read from the state directory before the first check
// process starts, and nothing after, because a re-run check may be
// unconfined and could rewrite the database while verify runs.
type Plan struct {
	Run      runmodel.RunRecord
	Snapshot *workflow.Workflow
	// SnapshotErr is why the snapshot could not be decoded, "" if it was.
	SnapshotErr string
	States      map[string]runmodel.TaskState
	Attempts    map[string][]runmodel.AttemptRecord
	Checks      map[int64][]runmodel.CheckRecord
	Inputs      map[int64][]InputCopy
	// Assumptions are the stored assumptions of each task.
	Assumptions map[string][]runmodel.Assumption
	Entries     []journal.Entry
	Events      []Event
	// Manifests are the trees gogol saved for an attempt ("task.n"): the
	// anchor file of a NeedsHuman attempt or the review's tree.json.
	Manifests map[string][]*snapshot.Snapshot
	// Dirty lists the uncommitted paths of the run's worktree, read before
	// any check; DirtyKnown is false when the worktree is gone.
	Dirty      []string
	DirtyKnown bool
	// Lanes are the stored lanes of the run, every generation.
	Lanes []runmodel.LaneRecord
}

// InputCopy is an input a deciding attempt received: the stored copy of its
// producer's output, copied into verify's directory and hashed there.
type InputCopy struct {
	Name, Producer  string
	ProducerAttempt int
	Kind            string
	Recorded        string // the SHA-256 task_outputs records
	Now             string // of the copy as read; "" if it could not be read
	Path            string // verify's copy
	Size            int64
	Err             string
}

// attempt returns attempt n of task, if stored.
func (p *Plan) attempt(task string, n int) (runmodel.AttemptRecord, bool) {
	for _, a := range p.Attempts[task] {
		if a.N == n {
			return a, true
		}
	}
	return runmodel.AttemptRecord{}, false
}

// Anchor is the judged tree of an attempt: the tree an operator accepted,
// else its tree hash.
func Anchor(a runmodel.AttemptRecord) string {
	if a.ApprovedTreeSHA256 != "" {
		return a.ApprovedTreeSHA256
	}
	return a.TreeSHA256
}

// CheckRecords cross-checks the stored records: each Succeeded
// task's deciding attempt against its events and the trusted definitions,
// its review (D11) and inputs, the run's status against its tasks, and the
// snapshot against its digests. only restricts the per-task part to one
// task. Every disagreement is a mismatch.
func CheckRecords(p *Plan, trusted *workflow.Workflow, decisions []Decision, only string) []Item {
	var out []Item
	bad := func(task, what, recorded, now, detail string) {
		out = append(out, Item{Task: task, What: what, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
			Contrib: Mismatch, Count: CountRecord})
	}
	note := func(task, what, detail string) {
		out = append(out, Item{Task: task, What: what, Kind: KindNote, Detail: detail})
	}

	// The snapshot and its digests.
	sum := sha256.Sum256(p.Run.Snapshot)
	got := hex.EncodeToString(sum[:])
	created := ""
	for _, e := range p.Events {
		if e.Type == "run.created" {
			created = e.Str("sha256")
			break
		}
	}
	switch {
	case got != p.Run.SHA256:
		bad("", "snapshot", short12(p.Run.SHA256), short12(got), "the stored snapshot does not hash to its stored SHA-256: it was changed after the run was created")
	case created != got:
		bad("", "snapshot", short12(created), short12(got), "the stored snapshot does not hash to the SHA-256 in run.created: it was changed after the run was created")
	}

	// The replay marker: the run's record and run.created
	// must agree, present or absent.
	if item, ok := replayMarker(p); !ok {
		out = append(out, item)
	}

	byTask := map[string]Decision{}
	for _, d := range decisions {
		byTask[d.Task] = d
	}
	var ids []string
	if p.Snapshot != nil {
		for _, t := range p.Snapshot.Tasks {
			ids = append(ids, t.ID)
		}
	}
	if p.Run.Status == runmodel.RunSucceeded {
		for _, id := range ids {
			if st := p.States[id]; st != runmodel.Succeeded && (only == "" || only == id) {
				bad(id, "state", string(st), "succeeded run", "the run is recorded as succeeded with this task not Succeeded")
			}
		}
	}
	for _, id := range ids {
		if only != "" && id != only {
			continue
		}
		out = append(out, rollbacksVsEvents(p, id)...)
		out = append(out, interruptedRollbacks(p, id)...)
		out = append(out, judgementsVsEvents(p, id)...)
		if p.States[id] != runmodel.Succeeded {
			note(id, "state", fmt.Sprintf("%s: not recomputed", p.States[id]))
			continue
		}
		d, ok := byTask[id]
		if !ok {
			bad(id, "decision", "Succeeded", "no event", "the journal records no success or approval of this task")
			continue
		}
		a, ok := p.attempt(id, d.Attempt)
		if !ok {
			bad(id, fmt.Sprintf("attempt %d", d.Attempt), "absent", "decided", "the journal decides an attempt that is not stored")
			continue
		}
		var tt *workflow.Task
		if trusted != nil {
			if t, ok := trusted.Task(id); ok {
				tt = &t
			}
		}
		if d.Adopted {
			// No attempt finished: only what needs one is left out.
			out = append(out, adoptionVsRecord(p, d, a, tt)...)
		} else {
			out = append(out, attemptVsEvents(p, d, a)...)
			rows := p.Checks[a.ID]
			if tt != nil {
				out = append(out, checksVsTrusted(id, d, a, rows, *tt)...)
				out = append(out, reviewVsRecord(p, d, a, *tt)...)
				out = append(out, assumptionsVsJournal(p, d, *tt)...)
			}
		}
		// The stored inputs of the deciding attempt, adopted or not: its
		// command and its probe both received them.
		for _, in := range p.Inputs[a.ID] {
			switch {
			case in.Err != "":
				bad(id, "input "+in.Name, short12(in.Recorded), "unreadable", in.Err)
			case in.Now != in.Recorded:
				bad(id, "input "+in.Name, short12(in.Recorded), short12(in.Now),
					fmt.Sprintf("the stored copy of %s's output no longer matches its record", in.Producer))
			}
		}
	}
	return out
}

// rollbacksVsEvents compares each stored rollback record of a task's
// attempts with its task.rolled_back event: the attempts,
// the tree hashes and the counts. A completed rollback without its event,
// or an event without a stored record of a finished attempt, is a mismatch
// too. A rollback that failed has no event. It adds a neutral note naming
// the attempts that started with a rollback. The restore itself is not
// judged again.
func rollbacksVsEvents(p *Plan, task string) []Item {
	var out []Item
	bad := func(what, recorded, now, detail string) {
		out = append(out, Item{Task: task, What: what, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
			Contrib: Mismatch, Count: CountRecord})
	}
	events := map[int]Event{}
	for _, e := range p.Events {
		if e.Type != runmodel.EventRolledBack || e.Task != task || e.Str("cause") == runmodel.RollbackCauseInterrupted {
			continue // an interrupted attempt's rollback: interruptedRollbacks
		}
		if n, ok := e.Int("attempt"); ok {
			events[n] = e
		}
	}
	const vs = "the stored rollback record disagrees with its journal event"
	var rolled []string
	for _, a := range p.Attempts[task] {
		ev, hasEv := events[a.N]
		r := a.Rollback
		what := fmt.Sprintf("attempt %d rollback", a.N)
		switch {
		case r == nil && !hasEv:
			continue
		case r == nil:
			if a.Outcome != "" {
				bad(what, "recorded", "absent", "the journal records a rollback the attempt's record does not")
			}
			continue
		case len(r.Errors) > 0 || r.TreeAfter == "" || r.TreeAfter != r.BaseTreeSHA256:
			if hasEv {
				bad(what, "completed", "failed", "the journal records a completed rollback the attempt's record says failed")
			}
			continue
		case !hasEv:
			bad(what, "absent", "completed", "the attempt's record names a completed rollback the journal does not record")
			continue
		}
		rolled = append(rolled, fmt.Sprint(a.N))
		if a.RollbackFrom != r.RolledBackAttempt {
			bad(what+" from", fmt.Sprint(r.RolledBackAttempt), fmt.Sprint(a.RollbackFrom), "the attempt started rolling back another attempt than its record names")
		}
		for _, f := range []struct{ key, now string }{
			{"tree_before", r.TreeBefore}, {"tree_after", r.TreeAfter}, {"base_tree_sha256", r.BaseTreeSHA256},
			{"rolled_back_attempt", fmt.Sprint(r.RolledBackAttempt)}, {"base_attempt", fmt.Sprint(r.BaseAttempt)},
			{"restored", fmt.Sprint(r.Restored)}, {"removed", fmt.Sprint(r.Removed)},
		} {
			rec := ev.Str(f.key)
			if n, ok := ev.Int(f.key); ok {
				rec = fmt.Sprint(n)
			}
			if rec != f.now {
				bad(what+" "+f.key, rec, f.now, vs)
			}
		}
	}
	if len(rolled) > 0 {
		out = append(out, Item{Task: task, What: "rollback", Kind: KindNote,
			Detail: "rolled back before attempts " + strings.Join(rolled, ", ")})
	}
	return out
}

// attemptVsEvents compares the attempt row with its finishing event (and,
// for an approval, the approval event).
func attemptVsEvents(p *Plan, d Decision, a runmodel.AttemptRecord) []Item {
	var out []Item
	bad := func(what, recorded, now, detail string) {
		out = append(out, Item{Task: d.Task, What: what, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
			Contrib: Mismatch, Count: CountRecord})
	}
	if d.Finish < 0 {
		bad(fmt.Sprintf("attempt %d", a.N), "finished", "no event", "the journal records no end of the deciding attempt")
		return out
	}
	ev := p.Events[d.Finish]
	const vs = "the stored attempt disagrees with its journal event"
	if string(a.Outcome) != ev.Str("outcome") {
		bad("record outcome", ev.Str("outcome"), string(a.Outcome), vs)
	}
	if string(a.Verdict) != ev.Str("verdict") {
		bad("record verdict", ev.Str("verdict"), string(a.Verdict), vs)
	}
	if a.TreeSHA256 != ev.Str("tree_sha256") {
		bad("record tree", short12(ev.Str("tree_sha256")), short12(a.TreeSHA256), vs)
	}
	evChecks := ev.Checks()
	rows := p.Checks[a.ID]
	for i := 0; i < max(len(rows), len(evChecks)); i++ {
		switch {
		case i >= len(rows):
			bad("record check "+evChecks[i].Name, checkText(evChecks[i].Outcome, evChecks[i].Exit), "absent", "the journal records a check that is not stored")
		case i >= len(evChecks):
			bad("record check "+rows[i].Name, "absent", checkText(string(rows[i].Outcome), rows[i].ExitCode), "a stored check is not in the journal")
		case rows[i].Name != evChecks[i].Name || string(rows[i].Outcome) != evChecks[i].Outcome || !sameExit(rows[i].ExitCode, evChecks[i].Exit):
			bad("record check "+rows[i].Name, evChecks[i].Name+" "+checkText(evChecks[i].Outcome, evChecks[i].Exit),
				checkText(string(rows[i].Outcome), rows[i].ExitCode), vs)
		}
	}
	if d.Approved {
		ap := p.Events[d.Event]
		if a.CommitSHA != ap.Str("commit") {
			bad("record commit", short12(ap.Str("commit")), short12(a.CommitSHA), "the stored commit disagrees with the approval event")
		}
		accepted := ""
		if b, _ := ap.P["accepted_changes"].(bool); b {
			accepted = ap.Str("current_tree_sha256")
		}
		if a.ApprovedTreeSHA256 != accepted {
			bad("record accepted tree", short12(accepted), short12(a.ApprovedTreeSHA256), "the stored accepted tree disagrees with the approval event")
		}
	} else if a.ApprovedTreeSHA256 != "" {
		// Only an approval accepts another tree than the one judged: a
		// stored one would replace the attempt's anchor with nothing in
		// the journal behind it.
		bad("record accepted tree", "none", short12(a.ApprovedTreeSHA256), "the attempt was not approved, and its record names an accepted tree")
	}
	if d.Approved {
	} else if d.Accepted {
		// The wait made no commit; the acceptance did.
		if ac := p.Events[d.Event]; a.CommitSHA != ac.Str("commit") {
			bad("record commit", short12(ac.Str("commit")), short12(a.CommitSHA), "the stored commit disagrees with the event that accepted the assumptions")
		}
	} else if a.CommitSHA != ev.Str("commit") {
		bad("record commit", short12(ev.Str("commit")), short12(a.CommitSHA), vs)
	}
	return out
}

// adoptionVsRecord cross-checks an adopted task: the attempt as
// stored against the task.adopted event and against the probe of the
// trusted definitions. The attempt was interrupted and stays so (outcome
// unknown); it stores the probe's record, which answered done with exit
// status 0 and equals the event's; the probe's command is the trusted one;
// and the attempt has no tree hash and no commit, because an adoption
// anchors nothing. The probe is not run again: it looks outside the tree,
// where verify does not reach. t is nil when the trusted workflow does not
// define the task.
func adoptionVsRecord(p *Plan, d Decision, a runmodel.AttemptRecord, t *workflow.Task) []Item {
	var out []Item
	bad := func(what, recorded, now, detail string) {
		out = append(out, Item{Task: d.Task, What: what, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
			Contrib: Mismatch, Count: CountRecord})
	}
	ev := p.Events[d.Event]
	if d.Finish < 0 {
		bad(fmt.Sprintf("attempt %d", a.N), "interrupted", "no event", "the journal records no end of the adopted attempt")
	} else if fin := p.Events[d.Finish]; fin.Str("outcome") != string(a.Outcome) {
		bad("record outcome", fin.Str("outcome"), string(a.Outcome), "the stored attempt disagrees with its journal event")
	}
	if a.Outcome != executor.OutcomeUnknown {
		bad("adopted attempt", string(executor.OutcomeUnknown), string(a.Outcome),
			"only an interrupted attempt, whose outcome is unknown, can be adopted")
	}
	if a.TreeSHA256 != "" || a.ApprovedTreeSHA256 != "" {
		bad("record tree", "none", short12(Anchor(a)), "an adoption carries no anchor, and the attempt's record names a tree")
	}
	if a.CommitSHA != "" {
		bad("record commit", "none", short12(a.CommitSHA), "an adoption commits nothing, and the attempt's record names a commit")
	}
	evProbe, _ := ev.P["probe"].(map[string]any)
	evCommand, _ := evProbe["command"].(string)
	switch pr := a.Probe; {
	case pr == nil:
		bad("probe record", "done", "absent", "the journal records an adoption and the attempt stores no probe record")
	default:
		if pr.Result != runmodel.ProbeDone || pr.ExitCode == nil || *pr.ExitCode != 0 {
			exit := "no exit status"
			if pr.ExitCode != nil {
				exit = fmt.Sprintf("exit %d", *pr.ExitCode)
			}
			bad("probe record", "done, exit 0", pr.Result+", "+exit, "an adopted attempt stores a probe that did not answer done")
		}
		var stored map[string]any
		if b, err := json.Marshal(pr.Payload()); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
		if !reflect.DeepEqual(stored, evProbe) {
			bad("probe record", probeText(evProbe), probeText(stored), "the stored probe record disagrees with the adoption event")
		}
	}
	switch {
	case t == nil:
	case t.DoneIf == nil:
		bad("probe", evCommand, "no done_if", "the trusted workflow gives this task no probe, and the journal records its adoption by one")
	case t.DoneIf.Command != evCommand:
		bad("probe command", evCommand, t.DoneIf.Command, "the adoption recorded another probe command than the trusted one")
	}
	if len(out) == 0 {
		out = append(out, Item{Task: d.Task, What: "adopted", Recorded: "done", Kind: KindOK,
			Detail: fmt.Sprintf("adopted by its done_if probe (attempt %d); records match the journal; probe not re-run", a.N)})
	} else {
		out = append(out, Item{Task: d.Task, What: "adopted", Kind: KindNote,
			Detail: fmt.Sprintf("adopted by its done_if probe (attempt %d); probe not re-run", a.N)})
	}
	return out
}

// probeText is a probe record for a report line: its id, result and exit
// status.
func probeText(m map[string]any) string {
	if m == nil {
		return "absent"
	}
	id, _ := m["id"].(string)
	res, _ := m["result"].(string)
	s := fmt.Sprintf("%s %s", short12(id), res)
	if f, ok := m["exit_code"].(float64); ok {
		s += fmt.Sprintf(" exit %d", int(f))
	}
	return s
}

// checksVsTrusted requires a decided attempt to have recorded every trusted
// check, with its command, as passed.
func checksVsTrusted(task string, d Decision, a runmodel.AttemptRecord, rows []runmodel.CheckRecord, t workflow.Task) []Item {
	var out []Item
	if d.Approved && len(rows) == 0 {
		if len(t.Checks) > 0 {
			out = append(out, Item{Task: task, What: "checks", Kind: KindNote, Detail: "approved by the operator; checks not run in the attempt"})
		}
		return out
	}
	if len(t.Checks) == 0 {
		detail := "no checks"
		if t.Caps().Verdict && t.Verdict == workflow.VerdictNone {
			detail = "no checks; relies on the agent's word"
		}
		return append(out, Item{Task: task, What: "checks", Kind: KindNote, Detail: detail})
	}
	byName := map[string]runmodel.CheckRecord{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	for _, c := range t.Checks {
		r, ok := byName[c.Name]
		switch {
		case !ok:
			out = append(out, Item{Task: task, What: "record check " + c.Name, Recorded: "absent", Now: "defined", Kind: KindNotRecorded,
				Detail: "the trusted workflow defines this check and the attempt did not record it", Contrib: Mismatch, Count: CountRecord})
		case r.Command != c.Command:
			out = append(out, Item{Task: task, What: "record check " + c.Name, Recorded: r.Command, Now: c.Command, Kind: KindMismatch,
				Detail: "the attempt recorded another command than the trusted one", Contrib: Mismatch, Count: CountRecord})
		case !r.Passed():
			out = append(out, Item{Task: task, What: "record check " + c.Name, Recorded: checkText(string(r.Outcome), r.ExitCode), Now: "Succeeded",
				Kind: KindMismatch, Detail: "a passed attempt recorded a check that did not pass", Contrib: Mismatch, Count: CountRecord})
		}
	}
	return out
}

// reviewVsRecord checks a reviewed task's review against its attempt and
// the journal. The reviewer is not run again.
func reviewVsRecord(p *Plan, d Decision, a runmodel.AttemptRecord, t workflow.Task) []Item {
	if t.Review == nil || d.Approved || d.Finish < 0 {
		return nil
	}
	bad := func(recorded, now, detail string) []Item {
		return []Item{{Task: d.Task, What: "review", Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
			Contrib: Mismatch, Count: CountRecord}}
	}
	r := a.Review
	ev := p.Events[d.Finish]
	switch {
	case r == nil:
		return bad("absent", "reviewed", "the task is reviewed and its attempt records no review")
	case r.Verdict != runmodel.VerdictPass:
		return bad(string(r.Verdict), "pass", "a passed reviewed attempt records no review pass")
	case r.TreeSHA256 != a.TreeSHA256:
		return bad("tree "+short12(r.TreeSHA256), "anchor "+short12(a.TreeSHA256), "the review record names another tree than its attempt's anchor")
	case ev.Str("review_verdict") == "":
		return bad("pass", "no review", "the journal does not record the review")
	case ev.Str("review_verdict") != "pass" || ev.Str("tree_sha256") != r.TreeSHA256:
		return bad("pass", ev.Str("review_verdict"), "the journal records another review than the stored one")
	}
	return []Item{{Task: d.Task, What: "review", Recorded: "pass", Kind: KindOK, Detail: "tree matches anchor; journal records pass"}}
}

func checkText(outcome string, exit *int) string {
	s := "fail"
	if outcome == "succeeded" {
		s = "pass"
	} else if outcome != "failed" && outcome != "" {
		s = outcome
	}
	if exit != nil {
		s += fmt.Sprintf(" %d", *exit)
	}
	return s
}

func sameExit(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// DecodeSnapshot reads a stored snapshot.
func DecodeSnapshot(b []byte) (*workflow.Workflow, error) {
	var w workflow.Workflow
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, err
	}
	return &w, nil
}

// replayMarker compares the run's replay marker with the "replay" object of
// run.created; ok is false, with the mismatch, when they disagree.
func replayMarker(p *Plan) (Item, bool) {
	text := func(m *runmodel.ReplayMarker) string {
		if m == nil {
			return "none"
		}
		return fmt.Sprintf("cassette %s, recorded run %s, prompt drift allowed %t", short12(m.Cassette), m.SourceRun, m.AllowPromptDrift)
	}
	var created *runmodel.ReplayMarker
	for _, e := range p.Events {
		if e.Type != "run.created" {
			continue
		}
		if raw, ok := e.P["replay"]; ok {
			created = &runmodel.ReplayMarker{}
			if obj, ok := raw.(map[string]any); ok {
				created.Cassette, _ = obj["cassette"].(string)
				created.SourceRun, _ = obj["source_run"].(string)
				created.AllowPromptDrift, _ = obj["allow_prompt_drift"].(bool)
			}
		}
		break
	}
	rec := p.Run.Replay
	if (rec == nil) == (created == nil) && (rec == nil || *rec == *created) {
		return Item{}, true
	}
	return Item{What: "replay", Recorded: text(created), Now: text(rec), Kind: KindMismatch, Contrib: Mismatch, Count: CountRecord,
		Detail: "the run's replay marker disagrees with run.created: the record says " + text(rec) + ", the journal " + text(created)}, false
}
