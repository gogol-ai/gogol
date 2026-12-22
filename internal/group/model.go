package group

import (
	"regexp"
	"slices"
	"strings"
	"time"
)

// IDPrefix starts every group id; the rest has the form of a run id.
const IDPrefix = "group-"

var idForm = regexp.MustCompile(`^group-[0-9]{8}-[0-9]{6}-[0-9a-f]{6}$`)

// ValidID reports whether id has the form of a group id.
func ValidID(id string) bool { return idForm.MatchString(id) }

// Statuses of a group that are not statuses of a run. A group is otherwise
// StatusRunning, StatusSucceeded, or has the status of the run it stopped
// at.
const (
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	// StatusStopped: a command ended before a member was started (a
	// refusal, or an interrupt between two members).
	StatusStopped           = "stopped"
	StatusLaunchFailed      = "launch_failed"
	StatusDependencyChanged = "dependency_changed"
	StatusContinuedOutside  = "continued_outside"
	StatusJournalMismatch   = "journal_mismatch"
)

// States of a group's landing ("" before any intent).
const (
	LandingPartial = "partially_landed"
	LandingLanded  = "landed"
	LandingOutside = "landed_outside_intent"
)

// Kinds of operations: the child commands a group starts for a member.
const (
	KindLaunch  = "launch"  // gogol run
	KindResume  = "resume"  // gogol resume
	KindLanding = "landing" // gogol land, with or without --check
)

// Outcomes of an ended operation ("" while it has no recorded end).
const (
	OutcomeEnded        = "ended"         // the child ended and its run exists
	OutcomeLaunchFailed = "launch_failed" // a launch whose run does not exist
	OutcomeNotStarted   = "not_started"   // the child was never started
)

// Group is a group as stored: what was frozen at the start and everything
// recorded since.
type Group struct {
	ID         string
	Name       string
	FilePath   string
	FileText   string
	FileSHA256 string
	Status     string
	Landing    string // "" or a Landing* state
	CreatedAt  time.Time
	Members    []Member // in the order they run
	Operations []Operation
	Results    []Result
	Intents    []Intent
	Landings   []Landing
}

// DepRecord is what a launch records about a member it depends on: the
// result it is started against and the root of the snapshot of that
// result's tree the launch's commands are given. Snapshot is empty for a
// launch recorded before snapshots: its commands are given Dir.
type DepRecord struct {
	Member      string `json:"member"`
	RunID       string `json:"run_id"`
	JournalHead string `json:"journal_head"`
	Tree        string `json:"tree_sha256"`
	Dir         string `json:"dir"`
	Snapshot    string `json:"snapshot,omitempty"`
}

// Operation is one child command of the group, recorded before it starts.
type Operation struct {
	ID             int64
	Member         string
	Kind           string
	Number         int    // per member and kind, from 1
	Check          bool   // a landing that only checks
	RunID          string // of a launch: the id reserved for the run
	LockFile       string
	WorkflowSHA256 string      // of a launch
	Deps           []DepRecord // of a launch
	// The receipt the child left in the lock file: the run's journal head
	// when it had taken ownership of the run, and just before it gave it up.
	ReceiptBegin string
	ReceiptEnd   string
	Outcome      string
	ExitCode     *int   // of the child, when the group saw it end
	Leftover     string // of a failed launch: what of the reserved id was left
	Replaces     string // of a launch: the run id it replaces
	StartedAt    time.Time
	EndedAt      time.Time
}

// Ended reports whether the operation has a recorded end.
func (o Operation) Ended() bool { return o.Outcome != "" }

// LaunchFailed reports whether the operation ended without its run: the
// launch failed or the child was never started.
func (o Operation) LaunchFailed() bool {
	return o.Outcome == OutcomeLaunchFailed || o.Outcome == OutcomeNotStarted
}

// Marks say why a result is not usable. They last as long as the run.
type Marks struct {
	// ChangedDeps are the members whose directory did not have its recorded
	// tree after the run.
	ChangedDeps      []string `json:"dependency_changed,omitempty"`
	ContinuedOutside bool     `json:"continued_outside,omitempty"`
	JournalMismatch  bool     `json:"journal_mismatch,omitempty"`
}

// Equal reports whether two sets of marks are the same.
func (m Marks) Equal(o Marks) bool {
	if m.ContinuedOutside != o.ContinuedOutside || m.JournalMismatch != o.JournalMismatch || len(m.ChangedDeps) != len(o.ChangedDeps) {
		return false
	}
	for _, d := range m.ChangedDeps {
		if !slices.Contains(o.ChangedDeps, d) {
			return false
		}
	}
	return true
}

// Any reports whether there is a mark.
func (m Marks) Any() bool { return len(m.ChangedDeps) > 0 || m.ContinuedOutside || m.JournalMismatch }

// Status is the group status of the first mark, "" without one.
func (m Marks) Status() string {
	switch {
	case m.JournalMismatch:
		return StatusJournalMismatch
	case len(m.ChangedDeps) > 0:
		return StatusDependencyChanged
	case m.ContinuedOutside:
		return StatusContinuedOutside
	}
	return ""
}

func (m Marks) String() string {
	var out []string
	if m.JournalMismatch {
		out = append(out, StatusJournalMismatch)
	}
	if len(m.ChangedDeps) > 0 {
		out = append(out, StatusDependencyChanged+" ("+strings.Join(m.ChangedDeps, ", ")+")")
	}
	if m.ContinuedOutside {
		out = append(out, StatusContinuedOutside)
	}
	return strings.Join(out, ", ")
}

// Merge returns the marks of both.
func (m Marks) Merge(o Marks) Marks {
	out := Marks{ContinuedOutside: m.ContinuedOutside || o.ContinuedOutside, JournalMismatch: m.JournalMismatch || o.JournalMismatch}
	for _, d := range append(append([]string{}, m.ChangedDeps...), o.ChangedDeps...) {
		if !slices.Contains(out.ChangedDeps, d) {
			out.ChangedDeps = append(out.ChangedDeps, d)
		}
	}
	return out
}

// Result is what the group recorded about a member's run.
type Result struct {
	ID          int64
	Member      string
	RunID       string
	Status      string
	JournalHead string
	BranchTip   string
	Tree        string // the tree hash of the run's final anchor
	Dir         string // the run's directory in its worktree
	Reconciled  bool   // recorded from the member's state, not at the end of a child
	Marks       Marks
	At          time.Time
}

// Same reports whether the member's state s is what the result records.
func (r Result) Same(s State) bool {
	return r.RunID == s.RunID && r.Status == s.Status && r.JournalHead == s.JournalHead && r.BranchTip == s.BranchTip && r.Tree == s.Tree
}

// State is a member's run as read from the member's own state.
type State struct {
	RunID       string
	Status      string
	JournalHead string
	BranchTip   string
	Tree        string
	Dir         string
}

// States of an intent.
const (
	IntentOpen      = "open"
	IntentAbandoned = "abandoned"
	IntentClosed    = "closed" // every member is landed
)

// Outcomes of a started landing of an intent ("" while not known).
const (
	LandingRefused = "refused" // gogol land refused and changed nothing
	LandingFailed  = "failed"
	LandingMade    = "landed"
)

// Intent is what a group landing set out to do, recorded before any member
// is landed.
type Intent struct {
	ID        int64
	Mode      string // ff, squash or merge
	NoSandbox bool
	State     string
	Members   []IntentMember
	At        time.Time
}

// IntentMember is one member's landing as intended.
type IntentMember struct {
	Member       string
	RunID        string
	Branch       string
	ExpectedHead string
	Started      bool   // a landing of it was started
	Ended        string // how the latest started landing ended, "" if not known
}

// Member returns the intent's record of a member.
func (in *Intent) Member(id string) *IntentMember {
	for i := range in.Members {
		if in.Members[i].Member == id {
			return &in.Members[i]
		}
	}
	return nil
}

// AnyStarted reports whether a landing of the intent was started.
func (in *Intent) AnyStarted() bool {
	return slices.ContainsFunc(in.Members, func(m IntentMember) bool { return m.Started })
}

// Landing is a member's landing as its own journal records it.
type Landing struct {
	Member     string
	RunID      string
	Branch     string
	HeadBefore string
	Commit     string
	Mode       string
	Gate       string // the gate's result, "" for a fast-forward
	NoSandbox  bool
	Overrides  []string
	// Contained: the landing found the run already in the branch and moved
	// nothing.
	Contained bool
	// JournalHead is the hash of the member's run.landed event.
	JournalHead string
	IntentID    int64 // the open intent when it was recorded, 0 if none
	Conforms    bool
	Why         string // why it does not conform
	At          time.Time
}

// OpenIntent returns the group's open intent, or nil.
func (g *Group) OpenIntent() *Intent {
	if n := len(g.Intents); n > 0 && g.Intents[n-1].State == IntentOpen {
		return &g.Intents[n-1]
	}
	return nil
}

// LandingOf returns the recorded landing of a member's current run, or nil.
func (g *Group) LandingOf(member string) *Landing {
	run := g.Run(member)
	for i := range g.Landings {
		if g.Landings[i].Member == member && g.Landings[i].RunID == run {
			return &g.Landings[i]
		}
	}
	return nil
}

// Member returns a member by id, or nil.
func (g *Group) Member(id string) *Member {
	for i := range g.Members {
		if g.Members[i].ID == id {
			return &g.Members[i]
		}
	}
	return nil
}

// LatestLaunch returns the member's latest launch, or nil.
func (g *Group) LatestLaunch(member string) *Operation {
	for i := len(g.Operations) - 1; i >= 0; i-- {
		if o := &g.Operations[i]; o.Member == member && o.Kind == KindLaunch {
			return o
		}
	}
	return nil
}

// Run returns the id of the member's current run: that of its latest launch
// unless the launch failed; "" when the member has none.
func (g *Group) Run(member string) string {
	if o := g.LatestLaunch(member); o != nil && !o.LaunchFailed() {
		return o.RunID
	}
	return ""
}

// LatestResult returns the latest result of the member's current run, or
// nil.
func (g *Group) LatestResult(member string) *Result {
	run := g.Run(member)
	if run == "" {
		return nil
	}
	for i := len(g.Results) - 1; i >= 0; i-- {
		if r := &g.Results[i]; r.Member == member && r.RunID == run {
			return r
		}
	}
	return nil
}

// Unended returns the member's latest operation if it has no recorded end.
func (g *Group) Unended(member string) *Operation {
	for i := len(g.Operations) - 1; i >= 0; i-- {
		if o := &g.Operations[i]; o.Member == member {
			if o.Ended() {
				return nil
			}
			return o
		}
	}
	return nil
}

// Receipts returns the receipts of the operations the group started for a
// run.
func (g *Group) Receipts(member, runID string) []Receipt {
	var out []Receipt
	for _, o := range g.Operations {
		if o.Member == member && o.RunID == runID && o.ReceiptBegin != "" {
			out = append(out, Receipt{Begin: o.ReceiptBegin, End: o.ReceiptEnd, Op: o.ID, Kind: o.Kind, Check: o.Check, Exit: o.ExitCode})
		}
	}
	return out
}

// NextNumber is the number of the member's next operation of a kind.
func (g *Group) NextNumber(member, kind string) int {
	n := 0
	for _, o := range g.Operations {
		if o.Member == member && o.Kind == kind {
			n = max(n, o.Number)
		}
	}
	return n + 1
}

// Summary is a group as a list shows it.
type Summary struct {
	ID, Name, Status, Landing string
	Members                   int
	CreatedAt                 time.Time
}
