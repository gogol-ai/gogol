//go:build unix

package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/journal"
)

// A group as gogol group status shows it, built once: the command prints
// it as text and the console's API encodes it, so that both
// say the same of every member.

// groupStatusView is a group's status (schema version 1 of the API).
type groupStatusView struct {
	SchemaVersion int       `json:"schema_version"`
	GroupID       string    `json:"group_id"`
	Name          string    `json:"name"`
	File          string    `json:"file"`
	FileSHA256    string    `json:"file_sha256"`
	StartedAt     time.Time `json:"started_at"`
	// Status is the group's verdict.
	Status  string            `json:"status"`
	Landing string            `json:"landing,omitempty"`
	Members []groupMemberView `json:"members"`
	Intents []groupIntentView `json:"intents"`
	// Next is the command that goes on with the group, in words; "" when
	// nothing is left to do.
	Next    string           `json:"next,omitempty"`
	Journal groupJournalView `json:"journal"`
}

type groupMemberView struct {
	ID  string `json:"id"`
	Dir string `json:"dir"`
	// Status is the member's status as group status prints it: the
	// recorded one, or what its run's own state says now, with what is
	// still to be recorded or settled.
	Status string `json:"status"`
	// RunID is the member's latest run; RunStatus that run's status in the
	// member's own state, when it could be read.
	RunID     string               `json:"run_id,omitempty"`
	RunStatus string               `json:"run_status,omitempty"`
	Recorded  *groupRecordedView   `json:"recorded,omitempty"`
	Launches  []groupLaunchView    `json:"launches"`
	Landed    *groupMemberLandView `json:"landed,omitempty"`
}

// groupRecordedView is the member's latest result as the group recorded it.
type groupRecordedView struct {
	RunID       string `json:"run_id"`
	Status      string `json:"status"`
	RunDir      string `json:"run_dir"`
	JournalHead string `json:"journal_head,omitempty"`
	Tree        string `json:"tree,omitempty"`
}

type groupLaunchView struct {
	Number       int    `json:"number"`
	RunID        string `json:"run_id"`
	LaunchFailed bool   `json:"launch_failed,omitempty"`
	ExitCode     *int   `json:"exit_code,omitempty"`
	// Leftover is what a failed launch left, as recorded; LeftoverHint how
	// to remove what of it exists now.
	Leftover     string         `json:"leftover,omitempty"`
	LeftoverHint string         `json:"leftover_hint,omitempty"`
	Replaced     bool           `json:"replaced,omitempty"`
	Replaces     string         `json:"replaces,omitempty"`
	Deps         []groupDepView `json:"deps"`
}

// groupDepView is a result of another member a launch ran against.
type groupDepView struct {
	Member   string `json:"member"`
	RunID    string `json:"run_id"`
	Tree     string `json:"tree"`
	Snapshot string `json:"snapshot,omitempty"`
	// Earlier: the member has another result now.
	Earlier bool `json:"earlier,omitempty"`
}

type groupMemberLandView struct {
	RunID      string   `json:"run_id"`
	Branch     string   `json:"branch"`
	HeadBefore string   `json:"head_before"`
	Commit     string   `json:"commit"`
	Mode       string   `json:"mode"`
	Overrides  []string `json:"overrides,omitempty"`
	// Conforms: landed by the group's landing intent; Why says how it
	// differs when not.
	Conforms bool   `json:"conforms"`
	Why      string `json:"why,omitempty"`
}

type groupIntentView struct {
	ID        int64                   `json:"id"`
	State     string                  `json:"state"`
	Mode      string                  `json:"mode"`
	NoSandbox bool                    `json:"no_sandbox,omitempty"`
	Members   []groupIntentMemberView `json:"members"`
}

type groupIntentMemberView struct {
	Member       string `json:"member"`
	RunID        string `json:"run_id"`
	Branch       string `json:"branch"`
	ExpectedHead string `json:"expected_head"`
	// State is the member's landing by this intent, in words.
	State string `json:"state"`
}

// groupJournalView is the group's own journal, verified.
type groupJournalView struct {
	Verified bool   `json:"verified"`
	Events   int    `json:"events"`
	Head     string `json:"head,omitempty"`
}

// memberReader reads a member's run from the member's own state: the group
// commands open it as every command does, the server read-only.
type memberReader func(ctx context.Context, m group.Member, runID string) (*memberState, error)

// groupChain reads a group's journal as stored.
type groupChain interface {
	GroupChainEntries(ctx context.Context, id string) ([]journal.Entry, error)
}

// buildGroupStatus is the status of g, with each member's run read by read.
func buildGroupStatus(ctx context.Context, s groupChain, g *group.Group, read memberReader) (groupStatusView, error) {
	v := groupStatusView{
		SchemaVersion: 1,
		GroupID:       g.ID, Name: g.Name, File: g.FilePath, FileSHA256: g.FileSHA256,
		StartedAt: g.CreatedAt, Status: group.Verdict(g), Landing: g.Landing,
		Members: make([]groupMemberView, 0, len(g.Members)),
		Intents: []groupIntentView{},
	}
	if v.Status == group.StatusRunning {
		v.Status = nonEmpty(g.Status, group.StatusStopped)
	}
	for _, m := range g.Members {
		v.Members = append(v.Members, memberView(ctx, g, m, read))
	}
	for _, in := range g.Intents {
		iv := groupIntentView{ID: in.ID, State: in.State, Mode: in.Mode, NoSandbox: in.NoSandbox, Members: []groupIntentMemberView{}}
		for _, im := range in.Members {
			state := "not started"
			l := g.LandingOf(im.Member)
			switch {
			case l != nil && l.RunID == im.RunID && l.Conforms:
				state = "landed"
			case l != nil && l.RunID == im.RunID:
				state = fmt.Sprintf("landed outside the intent, into %s by %s", l.Branch, modeWord(l.Mode))
			case im.Started && im.Ended == "":
				state = "started, outcome not known"
			case im.Started:
				state = "started, " + im.Ended
			}
			iv.Members = append(iv.Members, groupIntentMemberView{Member: im.Member, RunID: im.RunID, Branch: im.Branch, ExpectedHead: im.ExpectedHead, State: state})
		}
		v.Intents = append(v.Intents, iv)
	}
	v.Next = wayOn(ctx, g)
	es, err := s.GroupChainEntries(ctx, g.ID)
	if err != nil {
		return v, err
	}
	if r := journal.Verify(es); r.OK() {
		v.Journal = groupJournalView{Verified: true, Events: r.Total, Head: r.Head}
	} else {
		v.Journal = groupJournalView{Events: r.Total}
	}
	return v, nil
}

// memberView is one member: its status now and what the group recorded.
func memberView(ctx context.Context, g *group.Group, m group.Member, read memberReader) groupMemberView {
	mv := groupMemberView{ID: m.ID, Dir: m.Dir, Status: memberStatus(g, m.ID), RunID: g.Run(m.ID), Launches: []groupLaunchView{}}
	op := g.Unended(m.ID)
	alive := false
	if op != nil {
		alive, _ = group.OpLockHeld(op.LockFile)
	}
	if mv.RunID != "" {
		st, err := read(ctx, m, mv.RunID)
		r := g.LatestResult(m.ID)
		if err == nil && st.Exists {
			mv.RunStatus = st.Status
		}
		switch {
		case err != nil:
			mv.Status = fmt.Sprintf("unknown (%v)", err)
		case !st.Exists && op != nil && op.Kind == group.KindLaunch:
			mv.Status = "launching, no run yet"
		case !st.Exists:
			mv.Status = fmt.Sprintf("unknown (run %s is not in the state of %s; looked in %s)", mv.RunID, m.Dir, st.StateDir)
		case st.Owned:
			mv.Status = st.Status + " (a gogol process is executing it)"
		case r == nil:
			mv.Status = st.Status + " (not yet recorded by the group)"
		case !r.Same(st.State):
			mv.Status = st.Status + " (not yet recorded by the group; recorded: " + memberStatus(g, m.ID) + ")"
		}
	}
	switch {
	case op != nil && alive:
		mv.Status += fmt.Sprintf("; %s is alive", group.DescribeOp(*op))
	case op != nil:
		mv.Status += fmt.Sprintf("; %s has no recorded end: the next group command settles it", group.DescribeOp(*op))
	}
	if r := g.LatestResult(m.ID); r != nil {
		mv.Recorded = &groupRecordedView{RunID: r.RunID, Status: r.Status, RunDir: r.Dir, JournalHead: r.JournalHead, Tree: r.Tree}
	}
	for _, op := range g.Operations {
		if op.Member != m.ID || op.Kind != group.KindLaunch {
			continue
		}
		lv := groupLaunchView{Number: op.Number, RunID: op.RunID, Replaces: op.Replaces, Deps: []groupDepView{}}
		switch {
		case op.Outcome == group.OutcomeLaunchFailed || op.Outcome == group.OutcomeNotStarted:
			lv.LaunchFailed, lv.ExitCode = true, op.ExitCode
			if op.Leftover != "" {
				lv.Leftover, lv.LeftoverHint = op.Leftover, leftoverHint(ctx, m, g.ID, op.RunID)
			}
		case op.RunID != g.Run(m.ID) && op.Ended():
			lv.Replaced = true
		}
		for _, d := range op.Deps {
			cur := g.LatestResult(d.Member)
			earlier := op.RunID == g.Run(m.ID) && (cur == nil || cur.RunID != d.RunID || cur.Tree != d.Tree)
			lv.Deps = append(lv.Deps, groupDepView{Member: d.Member, RunID: d.RunID, Tree: d.Tree, Snapshot: d.Snapshot, Earlier: earlier})
		}
		mv.Launches = append(mv.Launches, lv)
	}
	if l := g.LandingOf(m.ID); l != nil {
		mv.Landed = &groupMemberLandView{RunID: l.RunID, Branch: l.Branch, HeadBefore: l.HeadBefore, Commit: l.Commit, Mode: l.Mode,
			Overrides: l.Overrides, Conforms: l.Conforms, Why: l.Why}
	}
	return mv
}

// writeGroupStatus prints a group's status as gogol group status does.
func writeGroupStatus(w io.Writer, v groupStatusView) error {
	ew := &errWriter{w: w}
	out := func(format string, a ...any) { fmt.Fprintf(ew, format+"\n", a...) }
	out("Group:    %s (%s)", v.GroupID, v.Name)
	out("File:     %s (sha256 %s, frozen at the start)", v.File, v.FileSHA256)
	out("Started:  %s", v.StartedAt.Local().Format("2006-01-02 15:04:05"))
	out("Status:   %s", v.Status)
	if v.Landing != "" {
		out("Landing:  %s", v.Landing)
	}
	out("Members:")
	for _, m := range v.Members {
		line := fmt.Sprintf("  %-12s %s", m.ID, m.Status)
		if m.RunID != "" {
			line += "  run " + m.RunID
		}
		out("%s", line)
		out("      directory: %s", m.Dir)
		if r := m.Recorded; r != nil {
			out("      run directory: %s", r.RunDir)
			out("      recorded: journal head %s, tree %s", nonEmpty(r.JournalHead, "-"), nonEmpty(r.Tree, "-"))
		}
		for _, l := range m.Launches {
			text := fmt.Sprintf("      launch %d: run %s", l.Number, l.RunID)
			switch {
			case l.LaunchFailed:
				text += ", launch failed"
				if l.ExitCode != nil {
					text += fmt.Sprintf(" (exit code %d)", *l.ExitCode)
				}
				if l.Leftover != "" {
					text += fmt.Sprintf("; left behind: %s; %s", l.Leftover, l.LeftoverHint)
				}
			case l.Replaced:
				text += ", replaced"
			}
			if l.Replaces != "" {
				text += ", replaces run " + l.Replaces
			}
			out("%s", text)
			for _, d := range l.Deps {
				note := ""
				if d.Earlier {
					note = "  (an earlier result of " + d.Member + ": it has another now)"
				}
				out("        run against %s: run %s, tree %s%s", d.Member, d.RunID, d.Tree, note)
				if d.Snapshot != "" {
					out("          snapshot %s", d.Snapshot)
				}
			}
		}
		if l := m.Landed; l != nil {
			how := "by the landing intent"
			if !l.Conforms {
				how = "outside the landing intent: " + l.Why
			}
			line := fmt.Sprintf("      landed into %s: %s..%s (%s)", l.Branch, short(l.HeadBefore), short(l.Commit), modeWord(l.Mode))
			if len(l.Overrides) > 0 {
				line += ", overrides: " + strings.Join(l.Overrides, ", ")
			}
			out("%s, %s", line, how)
		}
	}
	for _, in := range v.Intents {
		out("Landing intent %d (%s): %s%s", in.ID, in.State, modeWord(in.Mode), map[bool]string{true: ", --no-sandbox"}[in.NoSandbox])
		for _, im := range in.Members {
			out("  %-12s run %s into %s at %s: %s", im.Member, im.RunID, im.Branch, short(im.ExpectedHead), im.State)
		}
	}
	if v.Next != "" {
		out("%s", v.Next)
	}
	if v.Journal.Verified {
		out("Group journal: %s, head %s", count(v.Journal.Events, "event"), v.Journal.Head)
	} else {
		out("Group journal: does not verify; see gogol group journal %s", v.GroupID)
	}
	return ew.err
}

// groupListView is gogol group list as the API returns it.
type groupListView struct {
	SchemaVersion int                `json:"schema_version"`
	Groups        []groupSummaryView `json:"groups"`
}

type groupSummaryView struct {
	GroupID   string    `json:"group_id"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	Landing   string    `json:"landing,omitempty"`
	Members   int       `json:"members"`
	StartedAt time.Time `json:"started_at"`
}

func buildGroupList(gs []group.Summary) groupListView {
	v := groupListView{SchemaVersion: 1, Groups: make([]groupSummaryView, 0, len(gs))}
	for _, g := range gs {
		v.Groups = append(v.Groups, groupSummaryView{GroupID: g.ID, Name: g.Name, Status: g.Status, Landing: g.Landing, Members: g.Members, StartedAt: g.CreatedAt})
	}
	return v
}
