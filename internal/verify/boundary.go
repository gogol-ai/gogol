package verify

import (
	"fmt"

	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/glob"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// Range is the commits between which a guarded task's changes are judged:
// from the run commit recorded last before the task's
// deciding event, or the base commit, to the task's own commit, or the
// target when it has none.
type Range struct {
	Task      string
	From, To  string
	FromEvent int    // the event that recorded From (run.created for the base)
	ToEvent   int    // the task's deciding event
	FromWhat  string // "base", "task X" or "lane base"
	// Lane: the range is a merged lane's own, from the lane's
	// base to its lane commit; only the lane's attempts commit there.
	Lane bool
}

// Ranges lists the range of each decision guarded says yes to, in journal
// order. commit gives a decision's recorded run commit ("" for none). A
// merged lane's range runs from its lane's base, which its
// lane.merge_intent names, to its lane commit; the decisions after it
// start from its candidate, the commit its merge left on the run's branch.
func Ranges(evs []Event, decisions []Decision, guarded func(task string) bool, commit func(Decision) string, base, target string) []Range {
	created := 0
	for i, e := range evs {
		if e.Type == "run.created" {
			created = i
			break
		}
	}
	var out []Range
	for i, d := range decisions {
		r := Range{Task: d.Task, From: base, FromEvent: created, ToEvent: d.Event, FromWhat: "base"}
		for j := i - 1; j >= 0; j-- {
			c := commit(decisions[j])
			if decisions[j].Lane() {
				c = evs[decisions[j].Merge].Str("candidate")
			}
			if c != "" {
				r.From, r.FromEvent, r.FromWhat = c, decisions[j].Event, "task "+decisions[j].Task
				break
			}
		}
		if d.Lane() {
			if in := laneEvent(evs, d.Task, runmodel.EventLaneIntent, d.Merge); in >= 0 {
				r.From, r.FromWhat, r.Lane = evs[in].Str("base"), "lane base", true
				r.FromEvent = in
				gen, _ := evs[in].Int("generation")
				for k := in - 1; k >= 0; k-- {
					if g, _ := evs[k].Int("generation"); evs[k].Task == d.Task && evs[k].Type == runmodel.EventLaneCreated && g == gen {
						r.FromEvent = k
						break
					}
				}
			}
		}
		r.To = commit(d)
		if r.To == "" {
			r.To = target
		}
		if guarded(d.Task) {
			out = append(out, r)
		}
	}
	return out
}

// Attribution says who else could have written in a range: other tasks
// whose attempts started or ended in it, and whether a run status event
// (a stop and a resume, a limit change) lies in it.
type Attribution struct {
	Others  []string
	Resumed bool
}

// Strict reports whether only the task's own attempts ran in the range.
func (a Attribution) Strict() bool { return len(a.Others) == 0 && !a.Resumed }

func (a Attribution) why() string {
	var parts []string
	if len(a.Others) > 0 {
		parts = append(parts, "other tasks ran in the range: "+strings.Join(a.Others, ", "))
	}
	if a.Resumed {
		parts = append(parts, "the run was stopped and resumed in this range")
	}
	return strings.Join(parts, "; ")
}

// laneEvent is the index of the last event of type typ of task before
// index before, -1 if none.
func laneEvent(evs []Event, task, typ string, before int) int {
	for i := before - 1; i >= 0; i-- {
		if evs[i].Task == task && evs[i].Type == typ {
			return i
		}
	}
	return -1
}

// Attribute reads the events strictly between from and to.
func Attribute(evs []Event, from, to int, task string) Attribution {
	var a Attribution
	for i := from + 1; i < to && i < len(evs); i++ {
		e := evs[i]
		switch {
		case e.isRunStatus():
			a.Resumed = true
		case e.Task != "" && e.Task != task && (e.Type == "task.running" || e.Has("outcome")):
			if !slices.Contains(a.Others, e.Task) {
				a.Others = append(a.Others, e.Task)
			}
		}
	}
	return a
}

// changeKind names a raw change as the guard does.
func changeKind(c gitmodel.RawChange) string {
	switch c.Status {
	case 'A':
		return snapshot.Created
	case 'D':
		return snapshot.Deleted
	case 'M':
		if c.OldID == c.NewID {
			return snapshot.Mode
		}
	}
	return snapshot.Modified
}

// Judge judges the changes of a guarded task's range against its trusted
// rules (protection wins). Paths are relative to the repository's
// top; prefix is the run's working directory in it ("" at the top), and a
// path outside it is a note, not judged. A breaking path is a violation
// when the range is the task's alone, else unattributed.
func Judge(task string, rules snapshot.Rules, changes []gitmodel.RawChange, prefix string, att Attribution) []Item {
	var out, notes []Item
	var outside []string
	held := 0
	for _, c := range changes {
		rel := c.Path
		if prefix != "" {
			if !strings.HasPrefix(c.Path, prefix+"/") {
				outside = append(outside, c.Path)
				continue
			}
			rel = strings.TrimPrefix(c.Path, prefix+"/")
		}
		rule := ""
		switch {
		case glob.MatchAny(rules.Protected, rel):
			rule = snapshot.RuleProtected
		case len(rules.Writes) > 0 && !glob.MatchAny(rules.Writes, rel):
			rule = snapshot.RuleOutsideWrites
		}
		if rule == "" {
			held++
			continue
		}
		it := Item{Task: task, What: "boundary", Now: rel + " " + changeKind(c)}
		if att.Strict() {
			it.Kind, it.Detail, it.Contrib, it.Count = KindViolation, "("+rule+")", Mismatch, CountViolations
		} else {
			it.Kind, it.Detail, it.Contrib, it.Count = KindUnattributed, fmt.Sprintf("(%s; %s)", rule, att.why()), Unverifiable, CountUnattributed
		}
		out = append(out, it)
	}
	if len(outside) > 0 {
		notes = append(notes, Item{Task: task, What: "boundary", Now: gitmodel.List(outside, 5), Kind: KindNote,
			Detail: "changed outside the working directory; no rule covers them"})
	}
	if len(out) == 0 {
		paths := fmt.Sprintf("%d paths", held)
		if held == 1 {
			paths = "1 path"
		}
		out = append(out, Item{Task: task, What: "boundary", Now: paths, Kind: KindHeld})
	}
	return append(out, notes...)
}
