//go:build unix

package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// latestLanes is the latest generation of each task's lane.
func latestLanes(ls []runmodel.LaneRecord) map[string]runmodel.LaneRecord {
	out := map[string]runmodel.LaneRecord{}
	for _, l := range ls {
		if cur, ok := out[l.TaskID]; !ok || l.Generation > cur.Generation {
			out[l.TaskID] = l
		}
	}
	return out
}

// laneDetail is a lane task's part of its status line: where its lane is
// and how far its integration got, and for a conflict how to go on.
func laneDetail(runID string, l runmodel.LaneRecord) string {
	base := l.Base
	if base == "" {
		base = l.ExpectedTip
	}
	where := fmt.Sprintf("lane: %s (%s from %s)", l.Path, l.Branch, short12(base))
	switch l.State {
	case runmodel.LaneReady:
		return where + ", ready"
	case runmodel.LaneIntended:
		s := where + ", merging"
		if f := l.MoveFailed; f != nil {
			s += fmt.Sprintf(", the move failed (%s): complete it with gogol resume %s", f.Error, runID)
		}
		return s
	case runmodel.LaneMerged:
		return where + ", merged at " + short12(l.Candidate)
	case runmodel.LaneConflict:
		if len(l.Conflicts) == 0 {
			// Abandoned before its merge: the run's tree changed.
			return where + ", not merged: " + nonEmpty(l.Abandoned, "abandoned")
		}
		var tasks []string
		for _, c := range l.Conflicts {
			for _, t := range c.Tasks {
				if !slices.Contains(tasks, t) {
					tasks = append(tasks, t)
				}
			}
		}
		s := where + ", conflict in " + countNoun(len(l.Conflicts), "path")
		if len(tasks) > 0 {
			s += " with " + strings.Join(tasks, ", ")
		}
		return s + fmt.Sprintf("; retry in a new lane with gogol resume %s --retry %s", runID, l.TaskID)
	case runmodel.LaneUnverified:
		var failed []string
		for _, c := range l.Checks {
			if c.Outcome != string(executor.OutcomeSucceeded) {
				failed = append(failed, c.Name)
			}
		}
		if len(failed) == 0 && l.Abandoned != "" {
			// No check ran, e.g. the candidate's setup failed.
			return where + ", merge not verified (" + l.Abandoned + ")"
		}
		if len(failed) == 0 {
			return where + ", merge not verified (the checks changed the candidate's tree)"
		}
		return where + ", merge not verified (" + strings.Join(failed, ", ") + ")"
	}
	return where
}

// haltLine is the status line of a halted run: why, by which
// task, and the way on.
func haltLine(runID string, h *runmodel.Halt) string {
	if h.Judged {
		// A completion from a judgement found the run's tree changed: the
		// task's success stands; the tree is not the one
		// it was judged on.
		return fmt.Sprintf("Halted:   run tree changed after task %s was judged (%s) at %s; tasks that had not started were cancelled; "+
			"restore the tree and run gogol resume %s, or go on from the tree as it is with gogol resume %s --retry <a cancelled dependent of %s>",
			h.Task, strings.Join(h.Paths, ", "), fmtTime(h.At), runID, runID, h.Task)
	}
	way := fmt.Sprintf("gogol resume %s --retry %s clears it", runID, h.Task)
	if h.Reason == runmodel.HaltRunTreeChanged {
		way = "restore the run's tree to what gogol expects, then " + way
	}
	return fmt.Sprintf("Halted:   %s (task %s) at %s; tasks that had not started were cancelled; %s", h.Reason, h.Task, fmtTime(h.At), way)
}
