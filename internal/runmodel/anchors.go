package runmodel

import (
	"encoding/json"
	"time"
)

// AnchorRef is a run's final anchor: the anchored attempt recorded last.
type AnchorRef struct {
	Task    string
	Attempt int
	Tree    string    // its accepted tree when an approval accepted changes, else its tree
	At      time.Time // the time of the deciding event
}

// AnchorEvent is a decision of the journal that may carry an anchor: a
// task.succeeded, task.needs_human, task.approved or
// task.assumptions_accepted event, with the attempt it decides. Index is its position in the journal.
type AnchorEvent struct {
	Index   int
	Task    string
	Type    string
	Attempt int
	// Merge is the index of the lane.merged event recorded with a lane
	// task's success, 0 for none; MergedTree is the hash of the
	// candidate's tree it names: the tree the success leaves in the run.
	Merge      int
	MergedTree string
}

// AnchorEvents lists the anchoring decisions of evs in journal order. A
// success or a wait names its attempt; an approval, like an acceptance of
// assumptions, decides the task's last attempt the journal named
// before it. land and verify
// share this rule.
func AnchorEvents(evs []EventRecord) []AnchorEvent {
	var out []AnchorEvent
	last := map[string]int{}
	for i, ev := range evs {
		var p struct {
			Attempt *int `json:"attempt"`
		}
		_ = json.Unmarshal([]byte(ev.Payload), &p)
		if p.Attempt != nil && ev.TaskID != "" {
			last[ev.TaskID] = *p.Attempt
		}
		switch ev.Type {
		case "task.succeeded", "task.needs_human", "task.approved", "task.assumptions_accepted":
			out = append(out, AnchorEvent{Index: i, Task: ev.TaskID, Type: ev.Type, Attempt: last[ev.TaskID]})
		case EventLaneMerged:
			// Recorded in the same step as the lane task's success, right
			// after it.
			if n := len(out) - 1; n >= 0 && out[n].Index == i-1 && out[n].Task == ev.TaskID && out[n].Type == "task.succeeded" {
				var m struct {
					Tree string `json:"tree_sha256"`
				}
				_ = json.Unmarshal([]byte(ev.Payload), &m)
				out[n].Merge, out[n].MergedTree = i, m.Tree
			}
		}
	}
	return out
}

// FinalAnchorOf is the tree of the latest anchored decision of a run whose
// journal is evs and whose attempts are atts (by task): over AnchorEvents,
// the last whose attempt has a tree hash; nil when none has. The tree an
// operator accepted counts only for an approval; a merged lane's success
// counts with its candidate's tree.
func FinalAnchorOf(evs []EventRecord, atts map[string][]AttemptRecord) *AnchorRef {
	cands := AnchorEvents(evs)
	for i := len(cands) - 1; i >= 0; i-- {
		c := cands[i]
		for _, a := range atts[c.Task] {
			if a.N != c.Attempt || a.TreeSHA256 == "" {
				continue
			}
			ref := &AnchorRef{Task: c.Task, Attempt: a.N, Tree: a.TreeSHA256, At: evs[c.Index].At}
			// Only an approval accepts another tree than the one judged.
			if c.Type == "task.approved" && a.ApprovedTreeSHA256 != "" {
				ref.Tree = a.ApprovedTreeSHA256
			}
			// A lane's success leaves the merge candidate's tree, judged by
			// the integration's checks.
			if c.Merge > 0 {
				ref.Tree = c.MergedTree
			}
			return ref
		}
	}
	return nil
}
