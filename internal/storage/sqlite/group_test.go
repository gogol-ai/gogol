package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

const gid = "group-20261215-101500-ab12cd"

func newGroup(t *testing.T, s *Store) time.Time {
	t.Helper()
	at := time.Date(2026, 12, 15, 10, 15, 0, 0, time.UTC)
	err := s.CreateGroup(context.Background(), group.Group{ID: gid, Name: "add-x", FilePath: "/work/g.yaml", FileText: "version: v1\n", FileSHA256: "f00",
		Status: group.StatusRunning, CreatedAt: at,
		Members: []group.Member{{ID: "api", Dir: "/work/api", Workflow: "/work/api/wf.yaml"},
			{ID: "web", Dir: "/work/web", Workflow: "/work/web/wf.yaml", DependsOn: []string{"api"}}}})
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// The migration adds the group tables to a database that has runs and was
// made before it, and to a fresh one.
func TestGroupMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "r1", "a")
	// Back to the schema before groups (migration 27).
	rollback(t, s, 26)
	s.Close()
	s = open(t, path)
	if _, err := s.GetRun(ctx, "r1"); err != nil {
		t.Fatalf("the run of the existing database: %v", err)
	}
	newGroup(t, s)
	if g, err := s.GetGroup(ctx, gid); err != nil || len(g.Members) != 2 {
		t.Fatalf("%+v %v", g, err)
	}
	if _, err := s.GetGroup(ctx, "group-20261215-101500-ffffff"); !errors.Is(err, runmodel.ErrNotFound) {
		t.Errorf("unknown group: %v", err)
	}
	fresh := open(t, filepath.Join(t.TempDir(), "state.db"))
	if gs, err := fresh.ListGroups(ctx); err != nil || len(gs) != 0 {
		t.Errorf("fresh database: %v %v", gs, err)
	}
}

func TestGroupReadBackWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	at := newGroup(t, s)
	one := 1
	deps := []group.DepRecord{{Member: "api", RunID: "r1", JournalHead: "h1", Tree: "t1", Dir: "/state/worktrees/r1"}}
	var apiOp, webOp, failedOp int64
	tx := func(fn func(tx *GroupTx) error) {
		t.Helper()
		at = at.Add(time.Second)
		if err := s.GroupTx(ctx, gid, at, fn); err != nil {
			t.Fatal(err)
		}
	}
	tx(func(tx *GroupTx) (err error) {
		apiOp, err = tx.StartOperation(group.Operation{Member: "api", Kind: group.KindLaunch, Number: 1, RunID: "r1", LockFile: "/locks/api.1", WorkflowSHA256: "w1"})
		return err
	})
	tx(func(tx *GroupTx) error {
		if err := tx.EndOperation(group.Operation{ID: apiOp, Member: "api", Kind: group.KindLaunch, RunID: "r1", Outcome: group.OutcomeEnded,
			ReceiptBegin: "b1", ReceiptEnd: "e1", ExitCode: new(int)}); err != nil {
			return err
		}
		return tx.AddResult(group.Result{Member: "api", RunID: "r1", Status: "succeeded", JournalHead: "h1", BranchTip: "tip1", Tree: "t1", Dir: "/state/worktrees/r1"})
	})
	tx(func(tx *GroupTx) (err error) {
		failedOp, err = tx.StartOperation(group.Operation{Member: "web", Kind: group.KindLaunch, Number: 1, RunID: "w0", LockFile: "/locks/web.1", Deps: deps})
		return err
	})
	tx(func(tx *GroupTx) error {
		return tx.EndOperation(group.Operation{ID: failedOp, Member: "web", Kind: group.KindLaunch, RunID: "w0", Outcome: group.OutcomeLaunchFailed,
			ExitCode: &one, Leftover: "branch gogol/w0"})
	})
	tx(func(tx *GroupTx) (err error) {
		webOp, err = tx.StartOperation(group.Operation{Member: "web", Kind: group.KindLaunch, Number: 2, RunID: "w1", LockFile: "/locks/web.2", Deps: deps, Replaces: "w0"})
		return err
	})
	tx(func(tx *GroupTx) error {
		if err := tx.EndOperation(group.Operation{ID: webOp, Member: "web", Kind: group.KindLaunch, RunID: "w1", Outcome: group.OutcomeEnded, ReceiptBegin: "b2"}); err != nil {
			return err
		}
		if err := tx.AddResult(group.Result{Member: "web", RunID: "w1", Status: "succeeded", JournalHead: "h2", Tree: "u1", Dir: "/d", Reconciled: true,
			Marks: group.Marks{ChangedDeps: []string{"api"}, ContinuedOutside: true}}); err != nil {
			return err
		}
		return tx.SetStatus(group.StatusDependencyChanged)
	})
	var intent int64
	tx(func(tx *GroupTx) (err error) {
		intent, err = tx.AddIntent(group.Intent{Mode: "squash", NoSandbox: true, Members: []group.IntentMember{
			{Member: "api", RunID: "r1", Branch: "main", ExpectedHead: "a0"}, {Member: "web", RunID: "w1", Branch: "main", ExpectedHead: "b0"}}})
		return err
	})
	tx(func(tx *GroupTx) error {
		if err := tx.LandingStarted(intent, "api", 7); err != nil {
			return err
		}
		if err := tx.LandingEnded(intent, "api", group.LandingMade); err != nil {
			return err
		}
		if err := tx.SetExpectedHead(intent, "web", "b1"); err != nil {
			return err
		}
		if err := tx.PutLanding(group.Landing{Member: "api", RunID: "r1", Branch: "main", HeadBefore: "a0", Commit: "a1", Mode: "squash", Gate: "verified",
			NoSandbox: true, Overrides: []string{"accept_unverified"}, JournalHead: "h3", IntentID: intent, Why: "it carries an override"}); err != nil {
			return err
		}
		return tx.SetLanding(group.LandingPartial)
	})
	// An operation ends once.
	if err := s.GroupTx(ctx, gid, at, func(tx *GroupTx) error {
		return tx.EndOperation(group.Operation{ID: apiOp, Member: "api", Kind: group.KindLaunch, Outcome: group.OutcomeEnded})
	}); err == nil {
		t.Error("an ended operation was ended again")
	}

	g, err := s.GetGroup(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	if g.Name != "add-x" || g.FileText != "version: v1\n" || g.FileSHA256 != "f00" || g.Status != group.StatusDependencyChanged || g.Landing != group.LandingPartial ||
		!reflect.DeepEqual(g.Members[1], group.Member{ID: "web", Dir: "/work/web", Workflow: "/work/web/wf.yaml", DependsOn: []string{"api"}}) {
		t.Errorf("group %+v", g)
	}
	if len(g.Operations) != 3 {
		t.Fatalf("operations %+v", g.Operations)
	}
	if o := g.Operations[0]; o.ReceiptBegin != "b1" || o.ReceiptEnd != "e1" || o.ExitCode == nil || *o.ExitCode != 0 || !o.Ended() || o.EndedAt.IsZero() || o.WorkflowSHA256 != "w1" {
		t.Errorf("api's launch %+v", o)
	}
	if o := g.Operations[1]; o.Outcome != group.OutcomeLaunchFailed || *o.ExitCode != 1 || o.Leftover != "branch gogol/w0" || !reflect.DeepEqual(o.Deps, deps) {
		t.Errorf("failed launch %+v", o)
	}
	if o := g.Operations[2]; o.Replaces != "w0" || o.Number != 2 || o.ReceiptEnd != "" || g.Run("web") != "w1" {
		t.Errorf("second launch %+v", o)
	}
	if r := g.LatestResult("web"); r == nil || !r.Reconciled || !r.Marks.ContinuedOutside || r.Marks.ChangedDeps[0] != "api" || r.Tree != "u1" {
		t.Errorf("web's result %+v", r)
	}
	in := g.OpenIntent()
	if in == nil || in.Mode != "squash" || !in.NoSandbox || !in.Member("api").Started || in.Member("api").Ended != group.LandingMade ||
		in.Member("web").ExpectedHead != "b1" || in.Member("web").Started {
		t.Fatalf("intent %+v", in)
	}
	if l := g.LandingOf("api"); l == nil || l.Commit != "a1" || l.Conforms || l.Overrides[0] != "accept_unverified" || !l.NoSandbox || l.IntentID != intent || l.Why == "" {
		t.Errorf("landing %+v", l)
	}
	tx(func(tx *GroupTx) error {
		return tx.SetIntentState(intent, group.IntentAbandoned, group.EventLandingAbandoned, map[string]any{"why": "test"})
	})
	if g, _ := s.GetGroup(ctx, gid); g.OpenIntent() != nil || g.Intents[0].State != group.IntentAbandoned {
		t.Error("the intent is still open")
	}
	if gs, err := s.ListGroups(ctx); err != nil || len(gs) != 1 || gs[0].ID != gid || gs[0].Members != 2 || gs[0].Landing != group.LandingPartial {
		t.Errorf("list %+v %v", gs, err)
	}

	// The events are chained from the genesis of the group id, and a
	// changed one is detected.
	es, err := s.GroupChainEntries(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	r := journal.Verify(es)
	if !r.OK() || r.Old != 0 || r.Total != len(es) || len(es) < 15 || es[0].Type != group.EventCreated || *es[0].PrevHash != journal.Hex(journal.Genesis(gid)) {
		t.Fatalf("chain: %+v", r)
	}
	var types []string
	for _, e := range es {
		types = append(types, e.Type)
	}
	for _, want := range []string{group.EventOperationStarted, group.EventOperationEnded, group.EventLaunchFailed, group.EventResultRecorded, group.EventResultReconciled, group.EventRunReplaced,
		group.EventLandingIntended, group.EventMemberLandingStarted, group.EventMemberLandingEnded, group.EventLandingExpectedHead, group.EventMemberLanded, group.EventLandingAbandoned} {
		found := false
		for _, typ := range types {
			found = found || typ == want
		}
		if !found {
			t.Errorf("no %s event in %v", want, types)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE group_events SET payload = replace(payload, 'succeeded', 'failed') WHERE group_id = ? AND type = ?`, gid, group.EventResultRecorded); err != nil {
		t.Fatal(err)
	}
	es, _ = s.GroupChainEntries(ctx, gid)
	if r := journal.Verify(es); r.Break == nil || r.Break.Type != group.EventResultRecorded || r.Break.Kind != journal.KindContent {
		t.Errorf("a changed event was not detected: %+v", r.Break)
	}
}

// A failed transaction leaves neither the state nor its event.
func TestGroupTxIsOneTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	at := newGroup(t, s)
	boom := errors.New("boom")
	err := s.GroupTx(ctx, gid, at, func(tx *GroupTx) error {
		if err := tx.AddResult(group.Result{Member: "api", RunID: "r1", Status: "succeeded"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	g, _ := s.GetGroup(ctx, gid)
	es, _ := s.GroupChainEntries(ctx, gid)
	if len(g.Results) != 0 || len(es) != 1 {
		t.Errorf("results %d, events %d", len(g.Results), len(es))
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM group_results`).Scan(&n); err != nil && !errors.Is(err, sql.ErrNoRows) || n != 0 {
		t.Errorf("rows %d %v", n, err)
	}
}

// In a ReadSnapshot, a group and its journal are read in one state: a group
// transaction committed after the first read is not seen by either.
func TestGroupReadSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	at := newGroup(t, s)
	other := open(t, path) // another process's connection
	err := s.ReadSnapshot(ctx, func(snap *Store) error {
		g, err := snap.GetGroup(ctx, gid)
		if err != nil {
			return err
		}
		if err := other.GroupTx(ctx, gid, at, func(tx *GroupTx) error {
			return tx.AddResult(group.Result{Member: "api", RunID: "r1", Status: "succeeded"})
		}); err != nil {
			return err
		}
		again, err := snap.GetGroup(ctx, gid)
		if err != nil {
			return err
		}
		es, err := snap.GroupChainEntries(ctx, gid)
		if err != nil {
			return err
		}
		if len(g.Results) != 0 || len(again.Results) != 0 || len(es) != 1 {
			t.Errorf("in the snapshot: results %d then %d, events %d", len(g.Results), len(again.Results), len(es))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	g, _ := s.GetGroup(ctx, gid)
	es, _ := s.GroupChainEntries(ctx, gid)
	if len(g.Results) != 1 || len(es) != 2 {
		t.Errorf("after it: results %d, events %d", len(g.Results), len(es))
	}
}
