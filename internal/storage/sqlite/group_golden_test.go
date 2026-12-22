package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/group"
)

// goldenGroupCases are the journals of groups whose bytes and hashes are
// kept: every event the store builds, with each optional key present and
// absent. do runs in one transaction on the group.
var goldenGroupCases = []struct {
	name    string
	members []group.Member
	do      func(tx *GroupTx) error
}{
	{name: "created", members: []group.Member{{ID: "api", Dir: "/w/<api>", Workflow: "/w/api/wf.yaml"},
		{ID: "web", Dir: "/w/web", Workflow: "/w/web/wf.yaml", DependsOn: []string{"api", "a&b"}}}},
	{name: "created without members"},
	{name: "launch started", do: func(tx *GroupTx) error {
		_, err := tx.StartOperation(group.Operation{Member: "api", Kind: group.KindLaunch, Number: 1, RunID: "r1", LockFile: "/l/1", WorkflowSHA256: "w1"})
		return err
	}},
	{name: "launch started with empty dependencies", do: func(tx *GroupTx) error {
		_, err := tx.StartOperation(group.Operation{Member: "api", Kind: group.KindLaunch, Number: 1, RunID: "r1", Deps: []group.DepRecord{}})
		return err
	}},
	{name: "launch started again with dependencies", do: func(tx *GroupTx) error {
		_, err := tx.StartOperation(group.Operation{Member: "web", Kind: group.KindLaunch, Number: 2, RunID: "w2", LockFile: "/l/2", WorkflowSHA256: "w1",
			Replaces: "w1", Deps: []group.DepRecord{
				{Member: "api", RunID: "r1", JournalHead: "h1", Tree: "t1", Dir: "/d/<x>&y", Snapshot: "/s"},
				{Member: "lib", RunID: "r2", JournalHead: "h2", Tree: "t2", Dir: "/d2"}}})
		return err
	}},
	{name: "check started", do: func(tx *GroupTx) error {
		// Only a launch says what it was launched from.
		_, err := tx.StartOperation(group.Operation{Member: "api", Kind: group.KindLanding, Number: 1, Check: true, RunID: "r1", LockFile: "/l/3",
			WorkflowSHA256: "unused", Deps: []group.DepRecord{{Member: "unused"}}})
		return err
	}},
	{name: "resume started and ended", do: func(tx *GroupTx) error {
		o := group.Operation{Member: "api", Kind: group.KindResume, Number: 3, RunID: "r1", LockFile: "/l/4"}
		id, err := tx.StartOperation(o)
		if err != nil {
			return err
		}
		o.ID, o.Outcome, o.ExitCode, o.ReceiptBegin, o.ReceiptEnd, o.Leftover = id, group.OutcomeEnded, ptr(0), "b", "e", "unused"
		return tx.EndOperation(o)
	}},
	{name: "launches that failed", do: func(tx *GroupTx) error {
		for i, end := range []group.Operation{
			{Outcome: group.OutcomeLaunchFailed, ExitCode: ptr(2), Leftover: "branch <b>"},
			{Outcome: group.OutcomeNotStarted},
			{Outcome: group.OutcomeEnded},
		} {
			end.Member, end.Kind, end.Number, end.RunID = "api", group.KindLaunch, i+1, "r1"
			start := end
			start.Outcome, start.ExitCode, start.Leftover = "", nil, ""
			var err error
			if end.ID, err = tx.StartOperation(start); err != nil {
				return err
			}
			if err := tx.EndOperation(end); err != nil {
				return err
			}
		}
		return nil
	}},
	{name: "results", do: func(tx *GroupTx) error {
		if err := tx.AddResult(group.Result{Member: "api", RunID: "r1", Status: "succeeded", JournalHead: "h", BranchTip: "tip", Tree: "t", Dir: "/d"}); err != nil {
			return err
		}
		return tx.AddResult(group.Result{Member: "web", RunID: "w1", Status: "failed", Reconciled: true,
			Marks: group.Marks{ChangedDeps: []string{"b<", "a"}, ContinuedOutside: true, JournalMismatch: true}})
	}},
	{name: "landing", do: func(tx *GroupTx) error {
		id, err := tx.AddIntent(group.Intent{Mode: "squash", NoSandbox: true, Members: []group.IntentMember{
			{Member: "api", RunID: "r1", Branch: "main", ExpectedHead: "a0", Started: true, Ended: "unused"},
			{Member: "web", RunID: "w1", Branch: "dev", ExpectedHead: "b0"}}})
		if err != nil {
			return err
		}
		if err := tx.SetExpectedHead(id, "web", "b1"); err != nil {
			return err
		}
		if err := tx.LandingStarted(id, "api", 7); err != nil {
			return err
		}
		if err := tx.LandingEnded(id, "api", group.LandingMade); err != nil {
			return err
		}
		if err := tx.PutLanding(group.Landing{Member: "api", RunID: "r1", Branch: "main", HeadBefore: "a0", Commit: "c1", Mode: "squash", Gate: "passed",
			NoSandbox: true, Overrides: []string{"dirty", "<gate>"}, Contained: true, JournalHead: "jl", IntentID: id, Conforms: true}); err != nil {
			return err
		}
		if err := tx.PutLanding(group.Landing{Member: "web", RunID: "w1", Branch: "dev", HeadBefore: "b1", Commit: "c2", Mode: "ff", JournalHead: "j2",
			Why: "not <intended>"}); err != nil {
			return err
		}
		return tx.SetIntentState(id, group.IntentClosed, group.EventLanded, nil)
	}},
	{name: "landing abandoned", do: func(tx *GroupTx) error {
		id, err := tx.AddIntent(group.Intent{Mode: "ff"})
		if err != nil {
			return err
		}
		// The intent's number is the store's.
		return tx.SetIntentState(id, group.IntentAbandoned, group.EventLandingAbandoned, map[string]any{"why": "operator", "intent": 99})
	}},
	{name: "events of the caller", do: func(tx *GroupTx) error {
		if err := tx.Event(group.EventLandingChecked, "", map[string]any{"passed": true, "results": map[string]string{"web": "x", "api": "y"}}); err != nil {
			return err
		}
		return tx.Event(group.EventLandedOutsideIntent, "api", nil)
	}},
}

// A group's journal is a hash chain like a run's: see TestEventsGolden.
func TestGroupEventsGolden(t *testing.T) {
	t.Parallel()
	var cases []goldenCase
	for _, c := range goldenGroupCases {
		cases = append(cases, goldenCase{c.name, func(t *testing.T) string {
			ctx := context.Background()
			s := open(t, filepath.Join(t.TempDir(), "state.db"))
			if err := s.CreateGroup(ctx, group.Group{ID: gid, Name: "add <x>", FilePath: "/w/g.yaml", FileText: "text", FileSHA256: "f00",
				Status: group.StatusRunning, CreatedAt: goldenAt, Members: c.members}); err != nil {
				t.Fatal(err)
			}
			if c.do != nil {
				if err := s.GroupTx(ctx, gid, goldenAt.Add(time.Second), c.do); err != nil {
					t.Fatal(err)
				}
			}
			entries, err := s.GroupChainEntries(ctx, gid)
			if err != nil {
				t.Fatal(err)
			}
			return goldenText(t, entries)
		}})
	}
	compareGolden(t, "group_events.golden", cases)
}
