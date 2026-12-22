// Package verify is `gogol verify`: it distrusts the records a
// run left in the state directory, recomputes the evidence from sources
// the operator trusts (a workflow file or the run's base commit, git
// objects, a fresh execution of the checks in a temporary worktree) and
// reports every place where the record and the recomputation disagree.
//
// The comparisons (definitions, records, result kinds, the write boundary,
// the report) are pure functions over an in-memory copy of the run; the
// driver, Verify, reads that copy once, before any check runs, and does the
// git work and the re-execution.
package verify

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Event is one journal event as verify reads it: from the raw chain rows,
// so that what is judged is the journal that was verified.
type Event struct {
	Index int // position in the journal, 0-based
	Seq   int64
	Task  string
	Type  string
	P     map[string]any // the payload
	Raw   string
}

// EventsOf parses the stored rows of a journal.
func EventsOf(es []journal.Entry) []Event {
	out := make([]Event, len(es))
	for i, e := range es {
		ev := Event{Index: i, Seq: e.Seq, Type: e.Type, Raw: string(e.Payload)}
		if e.TaskID != nil {
			ev.Task = *e.TaskID
		}
		_ = json.Unmarshal(e.Payload, &ev.P)
		if ev.P == nil {
			ev.P = map[string]any{}
		}
		out[i] = ev
	}
	return out
}

// Records turns events into runmodel.EventRecord for the engine's shared
// rules (AnchorEvents, FinalAnchorOf).
func Records(evs []Event) []runmodel.EventRecord {
	out := make([]runmodel.EventRecord, len(evs))
	for i, e := range evs {
		out[i] = runmodel.EventRecord{Seq: e.Seq, TaskID: e.Task, Type: e.Type, Payload: e.Raw}
	}
	return out
}

// Str is a string value of the payload, "" when absent.
func (e Event) Str(k string) string {
	s, _ := e.P[k].(string)
	return s
}

// Int is a number of the payload; ok is false when absent.
func (e Event) Int(k string) (int, bool) {
	f, ok := e.P[k].(float64)
	return int(f), ok
}

// Has reports whether the payload has key k.
func (e Event) Has(k string) bool {
	_, ok := e.P[k]
	return ok
}

// finishes reports whether e records the end of attempt n of its task.
func (e Event) finishes(n int) bool {
	a, ok := e.Int("attempt")
	return ok && a == n && e.Has("outcome") && (strings.HasPrefix(e.Type, "task.") || e.Type == runmodel.EventLaneReady)
}

// isRunStatus reports whether e marks a gogol process boundary or a run
// level decision: a run.* event other than run.created and the expected
// tree gogol records while lanes run.
func (e Event) isRunStatus() bool {
	return strings.HasPrefix(e.Type, "run.") && e.Type != "run.created" && e.Type != runmodel.EventTreeExpected
}

// EventCheck is one check as the finishing event records it.
type EventCheck struct {
	Name    string
	Outcome string
	Exit    *int
}

// Checks are the checks the event records, in order.
func (e Event) Checks() []EventCheck {
	raw, _ := e.P["checks"].([]any)
	var out []EventCheck
	for _, r := range raw {
		m, _ := r.(map[string]any)
		c := EventCheck{}
		c.Name, _ = m["name"].(string)
		c.Outcome, _ = m["outcome"].(string)
		if f, ok := m["exit_code"].(float64); ok {
			n := int(f)
			c.Exit = &n
		}
		out = append(out, c)
	}
	return out
}

// Decision is how a Succeeded task earned its state: its last
// task.succeeded, the task.approved that decided its last attempt, the
// task.assumptions_accepted that ended its wait, or the
// task.adopted that took the answer of its done_if probe.
type Decision struct {
	Task    string
	Attempt int
	// Event is the index of the deciding event; Finish that of the
	// attempt's finishing event (Event for a success), -1 if none. Finish
	// holds the evidence of the attempt; the run commit is the deciding
	// event's when the two differ (Commit).
	Event, Finish int
	// Approved: an operator approved the task (task.approved). Its checks
	// and review may not have passed.
	Approved bool
	// Accepted: the task earned its success and the operator accepted the
	// assumptions it reported (task.assumptions_accepted). The evidence is
	// that of a success, in the task.needs_human event of the attempt.
	Accepted bool
	// Adopted: the task's done_if probe answered that its effect is there,
	// and the task succeeded without another attempt (task.adopted). The
	// decision carries no anchor: the probe says nothing about the tree.
	// Finish is the event that ended the interrupted attempt.
	Adopted bool
	// Merge is the index of the lane.merged event recorded with the
	// success of a lane task, 0 for none. Finish is then the
	// attempt's lane.ready, which holds its evidence and its lane commit.
	Merge int
}

// Lane reports whether the decision is a lane's merge.
func (d Decision) Lane() bool { return d.Merge > 0 }

// Decisions are the deciding events of every task, in journal order of the
// deciding event, one per task (its last).
func Decisions(evs []Event) []Decision {
	// An adoption is a decision and not an anchor, so the engine's shared
	// rule does not list it; it is merged in here, in journal order.
	cands := runmodel.AnchorEvents(Records(evs))
	for i, e := range evs {
		if e.Type != runmodel.EventAdopted {
			continue
		}
		n, _ := e.Int("attempt")
		cands = append(cands, runmodel.AnchorEvent{Index: i, Task: e.Task, Type: e.Type, Attempt: n})
	}
	slices.SortStableFunc(cands, func(a, b runmodel.AnchorEvent) int { return a.Index - b.Index })
	last := map[string]Decision{}
	for _, a := range cands {
		if a.Type == "task.needs_human" {
			continue
		}
		d := Decision{Task: a.Task, Attempt: a.Attempt, Event: a.Index, Finish: -1, Approved: a.Type == "task.approved",
			Accepted: a.Type == "task.assumptions_accepted", Adopted: a.Type == runmodel.EventAdopted, Merge: a.Merge}
		switch {
		case d.Lane():
			for i := a.Index - 1; i >= 0; i-- {
				if evs[i].Task == a.Task && evs[i].Type == runmodel.EventLaneReady && evs[i].finishes(a.Attempt) {
					d.Finish = i
					break
				}
			}
		case !d.Approved && !d.Accepted && !d.Adopted:
			d.Finish = a.Index
		default:
			for i := a.Index - 1; i >= 0; i-- {
				if evs[i].Task == a.Task && evs[i].finishes(a.Attempt) {
					d.Finish = i
					break
				}
			}
		}
		last[a.Task] = d
	}
	var out []Decision
	for _, d := range last {
		out = append(out, d)
	}
	sortDecisions(out)
	return out
}

func sortDecisions(ds []Decision) {
	for i := 1; i < len(ds); i++ {
		for j := i; j > 0 && ds[j].Event < ds[j-1].Event; j-- {
			ds[j], ds[j-1] = ds[j-1], ds[j]
		}
	}
}

// Commit is the run commit the decision's events record: the approval's,
// else the finishing event's. A wait never commits, so for accepted
// assumptions it is the acceptance event's and nothing else.
func (d Decision) Commit(evs []Event) string {
	if d.Adopted {
		return "" // an adoption commits nothing
	}
	if d.Accepted {
		return evs[d.Event].Str("commit")
	}
	if d.Approved {
		if c := evs[d.Event].Str("commit"); c != "" {
			return c
		}
	}
	if d.Finish >= 0 {
		return evs[d.Finish].Str("commit")
	}
	return ""
}
