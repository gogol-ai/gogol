package gitmodel

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TrailerLane names the lane (<task>/<generation>) of a commit.
const TrailerLane = "Gogol-Lane"

// CommitMessage is the message of a commit gogol makes: a run commit
// (Message) or a land commit (LandMessage).
type CommitMessage interface {
	String() string // the commit message
	Reflog() string // the branch's reflog entry
}

// Message is what a run commit's message says: facts gogol knows, never
// text an agent wrote. Run and Task are validated identifiers.
type Message struct {
	Run        string
	Task       string
	Attempt    int
	Iteration  int
	TreeSHA256 string
	// Decision is "approve" for a commit made by an operator's approval,
	// "accept-assumptions" for one made when an operator accepted every
	// assumption of the attempt.
	Decision string
	// AcceptedTree is the tree an operator accepted with --accept-changes.
	AcceptedTree string
	// Lane is the lane (LaneName) the commit was made in, "" for the run's
	// worktree.
	Lane string
}

// String is the commit message: a subject and the trailers.
func (m Message) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "gogol: task %s verified (run %s, attempt %d, iteration %d)\n\n", m.Task, m.Run, m.Attempt, max(m.Iteration, 1))
	fmt.Fprintf(&b, "%s: %s\n%s: %s\n%s: %d\n%s: %d\n", TrailerRun, m.Run, TrailerTask, m.Task, TrailerAttempt, m.Attempt, TrailerIteration, max(m.Iteration, 1))
	if m.TreeSHA256 != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerTree, m.TreeSHA256)
	}
	if m.Decision != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerDecision, m.Decision)
	}
	if m.AcceptedTree != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerAcceptedTree, m.AcceptedTree)
	}
	if m.Lane != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerLane, m.Lane)
	}
	return b.String()
}

// Reflog is the reflog entry of a run commit.
func (m Message) Reflog() string { return fmt.Sprintf("gogol: %s attempt %d", m.Task, m.Attempt) }

// LandMessage is what a land commit's message says: the run, the
// tree its evidence judged and, with accepted changes, the tree the
// operator accepted. It holds no free text: the operator's reason goes to
// the journal only.
type LandMessage struct {
	Run          string
	TreeSHA256   string // the run's final anchor; "" for a run without one
	AcceptedTree string // the current tree accepted with --accept-changes
}

// String is the land commit's message: a subject and the trailers.
func (m LandMessage) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "gogol: land run %s (changes not in a run commit)\n\n", m.Run)
	fmt.Fprintf(&b, "%s: %s\n%s: land\n", TrailerRun, m.Run, TrailerKind)
	if m.TreeSHA256 != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerTree, m.TreeSHA256)
	}
	if m.AcceptedTree != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerAcceptedTree, m.AcceptedTree)
	}
	return b.String()
}

// Reflog is the reflog entry of a land commit.
func (LandMessage) Reflog() string { return "gogol: land" }

// LeftoverMessage is the message of a leftover commit: what attempts in
// the run's tree left uncommitted, committed on the run's branch before a
// lane is made or integrated. It names no task and carries no evidence of
// its own; TreeSHA256 is the run's expected tree it was made from.
type LeftoverMessage struct {
	Run        string
	Lane       string // LaneName of the lane it was made for
	TreeSHA256 string
}

// String is the leftover commit's message: a subject and the trailers.
func (m LeftoverMessage) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "gogol: leftovers before lane %s\n\n", m.Lane)
	fmt.Fprintf(&b, "%s: %s\n%s: %s\n%s: %s\n", TrailerRun, m.Run, TrailerKind, KindLeftover, TrailerLane, m.Lane)
	if m.TreeSHA256 != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerTree, m.TreeSHA256)
	}
	return b.String()
}

// Reflog is the reflog entry of a leftover commit.
func (m LeftoverMessage) Reflog() string { return "gogol: leftovers before lane " + m.Lane }

// LaneMergeMessage is the message of a lane's merge candidate.
type LaneMergeMessage struct {
	Run        string
	Lane       string
	TreeSHA256 string // the hash of the candidate's tree
}

// String is the candidate's message: a subject and the trailers.
func (m LaneMergeMessage) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "gogol: merge lane %s (run %s)\n\n", m.Lane, m.Run)
	fmt.Fprintf(&b, "%s: %s\n%s: %s\n%s: %s\n", TrailerRun, m.Run, TrailerKind, KindLaneMerge, TrailerLane, m.Lane)
	if m.TreeSHA256 != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerTree, m.TreeSHA256)
	}
	return b.String()
}

// Reflog is never written: a candidate is made without moving a ref.
func (LaneMergeMessage) Reflog() string { return "" }

// CandidateMessage is the message of a candidate commit: the
// run, the kind and the run's final anchor, the tree the run's evidence
// judged (not the hash of the candidate's own tree). It names no task, so
// Names never matches it, and holds no free text: an override's reason
// goes to the journal only.
type CandidateMessage struct {
	Run        string
	Kind       string // KindSquash or KindMerge
	TreeSHA256 string // the run's final anchor
}

// String is the candidate's message: a subject and the trailers.
func (m CandidateMessage) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "gogol: %s run %s\n\n", m.Kind, m.Run)
	fmt.Fprintf(&b, "%s: %s\n%s: %s\n", TrailerRun, m.Run, TrailerKind, m.Kind)
	if m.TreeSHA256 != "" {
		fmt.Fprintf(&b, "%s: %s\n", TrailerTree, m.TreeSHA256)
	}
	return b.String()
}

// Reflog is never written: a candidate is made without moving a ref.
func (CandidateMessage) Reflog() string { return "" }

// IsLandCommit reports whether trailers are those of run's land commit.
// A land commit names no task, so Names never matches it.
func IsLandCommit(trailers map[string]string, run string) bool {
	_, task := trailers[TrailerTask]
	return trailers[TrailerRun] == run && trailers[TrailerKind] == "land" && !task
}

// Names reports whether trailers name run, task and attempt.
func Names(trailers map[string]string, run, task string, attempt int) bool {
	return trailers[TrailerRun] == run && trailers[TrailerTask] == task && trailers[TrailerAttempt] == strconv.Itoa(attempt)
}

// IsLeftoverFor reports whether trailers are those of run's leftover
// commit for lane.
func IsLeftoverFor(trailers map[string]string, run, lane string) bool {
	_, task := trailers[TrailerTask]
	return !task && trailers[TrailerRun] == run && trailers[TrailerKind] == KindLeftover && trailers[TrailerLane] == lane
}

// IsCandidateCommit reports whether trailers are those of a candidate of
// run, and its kind.
func IsCandidateCommit(trailers map[string]string, run string) (kind string, ok bool) {
	if _, task := trailers[TrailerTask]; task || trailers[TrailerRun] != run {
		return "", false
	}
	switch k := trailers[TrailerKind]; k {
	case KindSquash, KindMerge:
		return k, true
	}
	return "", false
}

// CandidateDate is a candidate's author and committer date:
// the later of the time of the run's final-anchor event and the committer
// date of the operator's HEAD, in that value's own offset. A candidate
// thus depends only on HEAD, the source and the run, and is never dated
// before its first parent.
func CandidateDate(finalAnchorAt, headCommitterDate time.Time) time.Time {
	if headCommitterDate.After(finalAnchorAt) {
		return headCommitterDate
	}
	return finalAnchorAt
}

const (
	TrailerRun          = "Gogol-Run"
	TrailerTask         = "Gogol-Task"
	TrailerAttempt      = "Gogol-Attempt"
	TrailerIteration    = "Gogol-Iteration"
	TrailerTree         = "Gogol-Tree-SHA256"
	TrailerDecision     = "Gogol-Decision"
	TrailerAcceptedTree = "Gogol-Accepted-Tree-SHA256"
	TrailerKind         = "Gogol-Kind"
)

const (
	KindLeftover  = "leftover"
	KindLaneMerge = "lane-merge"
)

const (
	KindSquash = "squash"
	KindMerge  = "merge"
)
