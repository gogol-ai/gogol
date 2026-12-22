package gitmodel

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// BranchPrefix is the namespace of the branches of runs.
const BranchPrefix = "gogol/"

// Branch is the name of the branch of a run's worktree.
func Branch(runID string) string { return BranchPrefix + runID }

// LaneBranchPrefix is the namespace of the branches of lanes.
const LaneBranchPrefix = BranchPrefix + "lane/"

// LaneName is the name of a lane in trailers and messages: <task>/<n>.
func LaneName(task string, generation int) string {
	return task + "/" + strconv.Itoa(generation)
}

// LaneTask is the task of a lane name, "" when name is not one.
func LaneTask(name string) string {
	task, gen, ok := strings.Cut(name, "/")
	if !ok || task == "" {
		return ""
	}
	if n, err := strconv.Atoi(gen); err != nil || n < 1 {
		return ""
	}
	return task
}

// LaneBranch is the branch of generation n of task's lane in run.
func LaneBranch(run, task string, generation int) string {
	return LaneBranchPrefix + run + "/" + LaneName(task, generation)
}

// LanePath is the directory of generation n of task's lane in run, below
// the state directory's worktrees directory.
func LanePath(worktrees, run, task string, generation int) string {
	return filepath.Join(worktrees, run+".lanes", task+"."+strconv.Itoa(generation))
}

// LandAction is the reflog action of the fast-forward that lands a run. by
// names what started the landing, "" for a command of its own: a landing
// started for somebody says for whom, so that a trace of it is not taken
// for the trace of another landing of the same run.
func LandAction(runID, by string) string {
	if by == "" {
		return "gogol land " + runID
	}
	return "gogol land " + runID + " (" + by + ")"
}

// List is paths as a short text for a message: the first max of them.
func List(paths []string, max int) string { return list(paths, max) }

func list(paths []string, max int) string {
	if len(paths) <= max {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(paths[:max], ", "), len(paths)-max)
}
