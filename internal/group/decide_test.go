package group_test

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
)

func TestSettleOperation(t *testing.T) {
	one := 1
	for _, kind := range []string{group.KindLaunch, group.KindResume, group.KindLanding} {
		for _, check := range []bool{false, true} {
			for _, held := range []bool{false, true} {
				for _, exists := range []bool{false, true} {
					for _, code := range []*int{nil, &one} {
						for _, left := range []string{"", "branch gogol/x"} {
							in := group.SettleInput{Kind: kind, Check: check, LockHeld: held, RunExists: exists, ExitCode: code, Leftover: left}
							got := group.SettleOperation(in)
							var want group.SettleDecision
							switch {
							case held:
								want.Action = group.SettleAlive
							case kind == group.KindLaunch && exists:
								want.Action = group.SettleAdopt
							case kind == group.KindLaunch:
								want = group.SettleDecision{Action: group.SettleLaunchFailed, ExitCode: code, Leftover: left}
							case kind == group.KindResume:
								want.Action = group.SettleReconcile
							case check:
								want.Action = group.SettleCheckEnded
							default:
								want.Action = group.SettleRecoverLanding
							}
							if got != want {
								t.Errorf("%+v: %+v, want %+v", in, got, want)
							}
						}
					}
				}
			}
		}
	}
}

func TestCarryMarks(t *testing.T) {
	earlier := []group.Result{
		{Member: "web", RunID: "r1", Marks: group.Marks{ChangedDeps: []string{"api"}}},
		{Member: "web", RunID: "r1", Marks: group.Marks{JournalMismatch: true}},
		{Member: "web", RunID: "r0", Marks: group.Marks{ContinuedOutside: true}},
		{Member: "docs", RunID: "r1", Marks: group.Marks{ContinuedOutside: true}},
	}
	// Every mark of the same run is carried, whatever the new result found.
	got := group.CarryMarks(earlier, "web", "r1", group.Marks{})
	if !got.JournalMismatch || got.ContinuedOutside || len(got.ChangedDeps) != 1 || got.ChangedDeps[0] != "api" {
		t.Errorf("%+v", got)
	}
	got = group.CarryMarks(earlier, "web", "r1", group.Marks{ChangedDeps: []string{"api", "lib"}, ContinuedOutside: true})
	if !got.ContinuedOutside || strings.Join(got.ChangedDeps, ",") != "api,lib" {
		t.Errorf("%+v", got)
	}
	// A new launch has another run id: nothing is carried.
	if got := group.CarryMarks(earlier, "web", "r2", group.Marks{}); got.Any() {
		t.Errorf("a new run inherited %+v", got)
	}
	if s := (group.Marks{JournalMismatch: true, ChangedDeps: []string{"api"}}).Status(); s != group.StatusJournalMismatch {
		t.Errorf("status %s", s)
	}
}

// journal builds events: an upper-case letter is a task event.
func journal(s string) []group.JournalEvent {
	var out []group.JournalEvent
	for _, c := range s {
		out = append(out, group.JournalEvent{Hash: string(c), Task: c >= 'A' && c <= 'Z'})
	}
	return out
}

func TestContinuedOutside(t *testing.T) {
	r := func(begin, end string) group.Receipt { return group.Receipt{Begin: begin, End: end} }
	for name, tc := range map[string]struct {
		events   string
		receipts []group.Receipt
		outside  bool
	}{
		"whole launch":                    {"cABe", []group.Receipt{r("c", "e")}, false},
		"end is a task event":             {"cAB", []group.Receipt{r("c", "B")}, false},
		"launch then resume":              {"cAxvBCy", []group.Receipt{r("c", "x"), r("v", "y")}, false},
		"no receipt":                      {"cA", nil, true},
		"no task event, no receipt":       {"cvl", nil, false},
		"before the first head":           {"cAxBvCy", []group.Receipt{r("c", "x"), r("v", "y")}, true},
		"after the second head":           {"cAxB", []group.Receipt{r("c", "x")}, true},
		"receipt with no second head":     {"cAB", []group.Receipt{r("c", "")}, true},
		"killed, resumed through group":   {"cAvBy", []group.Receipt{r("c", ""), r("v", "y")}, true},
		"verified by hand after the end":  {"cAxv", []group.Receipt{r("c", "x")}, false},
		"landed by hand between receipts": {"cAxlvBy", []group.Receipt{r("c", "x"), r("v", "y")}, false},
		"head not in the journal":         {"cAx", []group.Receipt{r("c", "z")}, true},
		"begin not in the journal":        {"cAx", []group.Receipt{r("q", "x")}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := group.ContinuedOutside(journal(tc.events), tc.receipts); got != tc.outside {
				t.Errorf("outside = %v", got)
			}
		})
	}
}

// twoMembers is a group of api and web (which depends on api), both
// succeeded, web launched against api's run r1 with tree t1.
func twoMembers() *group.Group {
	return &group.Group{
		Members: []group.Member{{ID: "api"}, {ID: "web", DependsOn: []string{"api"}}},
		Operations: []group.Operation{
			{ID: 1, Member: "api", Kind: group.KindLaunch, Number: 1, RunID: "r1", Outcome: group.OutcomeEnded},
			{ID: 2, Member: "web", Kind: group.KindLaunch, Number: 1, RunID: "w1", Outcome: group.OutcomeEnded,
				Deps: []group.DepRecord{{Member: "api", RunID: "r1", Tree: "t1"}}},
		},
		Results: []group.Result{
			{ID: 1, Member: "api", RunID: "r1", Status: "succeeded", Tree: "t1"},
			{ID: 2, Member: "web", RunID: "w1", Status: "succeeded", Tree: "u1"},
		},
	}
}

func TestDone(t *testing.T) {
	g := twoMembers()
	if !group.Done(g, "api") || !group.Done(g, "web") || group.FirstNotDone(g) != nil || group.Verdict(g) != group.StatusSucceeded {
		t.Fatalf("api: %q, web: %q", group.NotDone(g, "api"), group.NotDone(g, "web"))
	}
	if g.NextNumber("api", group.KindLaunch) != 2 || g.NextNumber("web", group.KindResume) != 1 {
		t.Error("operation numbers")
	}

	// A later result of the same run with the same tree: still done.
	g.Results = append(g.Results, group.Result{ID: 3, Member: "api", RunID: "r1", Status: "succeeded", Tree: "t1", JournalHead: "later", Reconciled: true})
	if !group.Done(g, "web") {
		t.Error("a grown journal of the dependency made web not done")
	}

	// A mark.
	g = twoMembers()
	g.Results[1].Marks.ChangedDeps = []string{"api"}
	if group.Done(g, "web") || group.Verdict(g) != group.StatusDependencyChanged || !strings.Contains(group.NotDone(g, "web"), "dependency_changed (api)") {
		t.Errorf("marked: %q, %s", group.NotDone(g, "web"), group.Verdict(g))
	}

	// Not succeeded.
	g = twoMembers()
	g.Results[0].Status = "needs_human"
	if group.Done(g, "api") || group.Verdict(g) != "needs_human" || group.FirstNotDone(g).ID != "api" {
		t.Errorf("needs_human: %s", group.Verdict(g))
	}

	// The result web was started against got a mark, or its run is no
	// longer succeeded: the same run and tree, and web is not done.
	g = twoMembers()
	g.Results = append(g.Results, group.Result{ID: 3, Member: "api", RunID: "r1", Status: "succeeded", Tree: "t1", Marks: group.Marks{JournalMismatch: true}})
	if group.Done(g, "web") || len(group.StaleDeps(g, "web")) != 0 || !strings.Contains(group.NotDone(g, "web"), "the result of api it used is now marked journal_mismatch") ||
		group.FirstNotDone(g).ID != "api" {
		t.Errorf("a marked dependency: %q", group.NotDone(g, "web"))
	}
	g = twoMembers()
	g.Results = append(g.Results, group.Result{ID: 3, Member: "api", RunID: "r1", Status: "failed", Tree: "t1"})
	if group.Done(g, "web") || !strings.Contains(group.NotDone(g, "web"), "the run of api it used is now failed") {
		t.Errorf("a failed dependency: %q", group.NotDone(g, "web"))
	}

	// The earlier member run again: web used an earlier result.
	g = twoMembers()
	g.Operations = append(g.Operations, group.Operation{ID: 3, Member: "api", Kind: group.KindLaunch, Number: 2, RunID: "r2", Outcome: group.OutcomeEnded})
	if group.Done(g, "api") || group.Verdict(g) != group.StatusRunning {
		t.Errorf("a new launch without a result: %q", group.NotDone(g, "api"))
	}
	g.Results = append(g.Results, group.Result{ID: 3, Member: "api", RunID: "r2", Status: "succeeded", Tree: "t2"})
	if !group.Done(g, "api") || group.Done(g, "web") || !strings.Contains(group.NotDone(g, "web"), "earlier result of api") {
		t.Errorf("web: %q", group.NotDone(g, "web"))
	}
	// The same run with another tree is another result too.
	g = twoMembers()
	g.Results = append(g.Results, group.Result{ID: 3, Member: "api", RunID: "r1", Status: "succeeded", Tree: "t9", Reconciled: true})
	if group.Done(g, "web") {
		t.Error("web is done against another tree of api")
	}

	// A failed launch, and a member never started.
	g = twoMembers()
	g.Operations = append(g.Operations, group.Operation{ID: 3, Member: "web", Kind: group.KindLaunch, Number: 2, RunID: "w2", Outcome: group.OutcomeLaunchFailed})
	if group.Done(g, "web") || group.Verdict(g) != group.StatusLaunchFailed || g.Run("web") != "" || g.LatestResult("web") != nil {
		t.Errorf("failed launch: %s", group.Verdict(g))
	}
	g = twoMembers()
	g.Operations, g.Results = g.Operations[:1], g.Results[:1]
	if group.NotDone(g, "web") != "not started" || group.Verdict(g) != group.StatusRunning {
		t.Errorf("not started: %q", group.NotDone(g, "web"))
	}
}

func TestConforms(t *testing.T) {
	in := &group.Intent{ID: 1, Mode: "squash", Members: []group.IntentMember{{Member: "web", RunID: "w1", Branch: "main", ExpectedHead: "h0"}}}
	good := group.Landing{Member: "web", RunID: "w1", Branch: "main", HeadBefore: "h0", Mode: "squash", JournalHead: "l"}
	events := journal("cAxbvle")
	landing := []group.Receipt{{Begin: "c", End: "x", Kind: group.KindLaunch}, {Begin: "b", End: "e", Kind: group.KindLanding}}
	if c := group.Conforms(in, good, events, landing, group.Evidence{Journal: true}); !c.Conforms {
		t.Fatalf("%+v", c)
	}
	alter := func(f func(*group.Landing)) group.Landing { l := good; f(&l); return l }
	one, two := 1, 2
	// Found already in the branch by a command that follows one of the
	// group's that took the run and was killed, or failed: the group's.
	for _, earlier := range []group.Receipt{{Begin: "c", Kind: group.KindLanding, Op: 1}, {Begin: "c", End: "c", Kind: group.KindLanding, Op: 1, Exit: &one}} {
		if c := group.Conforms(in, alter(func(l *group.Landing) { l.Contained, l.Commit = true, "c1" }), events,
			[]group.Receipt{earlier, {Begin: "b", End: "e", Kind: group.KindLanding, Op: 2}}, group.Evidence{Journal: true, Moved: true}); !c.Conforms {
			t.Errorf("recovered after %+v: %+v", earlier, c)
		}
		// The earlier command could have moved the branch; nothing shows
		// that a landing of gogol did.
		if c := group.Conforms(in, alter(func(l *group.Landing) { l.Contained, l.Commit = true, "c1" }), events,
			[]group.Receipt{earlier, {Begin: "b", End: "e", Kind: group.KindLanding, Op: 2}}, group.Evidence{Journal: true}); c.Conforms || !strings.Contains(c.Why, "reflog does not show") {
			t.Errorf("found after %+v with no trace of the move: %+v", earlier, c)
		}
	}
	// A journal that does not continue the recorded one confirms nothing.
	if c := group.Conforms(in, good, events, landing, group.Evidence{Moved: true}); c.Conforms || !strings.Contains(c.Why, "does not verify") {
		t.Errorf("unverified journal: %+v", c)
	}
	for name, tc := range map[string]struct {
		in       *group.Intent
		l        group.Landing
		receipts []group.Receipt
		why      string
	}{
		"no intent":                     {nil, good, landing, "no landing intent"},
		"another run":                   {in, alter(func(l *group.Landing) { l.RunID = "w0" }), landing, "does not name this run"},
		"another branch":                {in, alter(func(l *group.Landing) { l.Branch = "feature/test" }), landing, "into feature/test, the intent names main"},
		"another mode":                  {in, alter(func(l *group.Landing) { l.Mode = "merge" }), landing, "by merge, the intent names squash"},
		"sandbox off":                   {in, alter(func(l *group.Landing) { l.NoSandbox = true }), landing, "sandbox setting"},
		"another head":                  {in, alter(func(l *group.Landing) { l.HeadBefore = "h9" }), landing, "started from h9"},
		"override":                      {in, alter(func(l *group.Landing) { l.Overrides = []string{"accept_unverified"} }), landing, "override"},
		"by hand, no landing operation": {in, good, landing[:1], "not made by a landing command of the group"},
		"only a check's receipt":        {in, good, []group.Receipt{{Begin: "b", End: "e", Kind: group.KindLanding, Check: true}}, "not made by a landing command"},
		"before the first head":         {in, good, []group.Receipt{{Begin: "e", End: "e", Kind: group.KindLanding}}, "not made by a landing command"},
		"receipt with no second head":   {in, good, []group.Receipt{{Begin: "b", End: "", Kind: group.KindLanding}}, "could not be confirmed"},
		"record not in the journal":     {in, alter(func(l *group.Landing) { l.JournalHead = "zz" }), landing, "not in the member's journal"},
		"found in the branch, no earlier landing command": {in, alter(func(l *group.Landing) { l.Contained, l.Commit = true, "c1" }), landing, "already held the run"},
		"found in the branch, the earlier command was refused": {in, alter(func(l *group.Landing) { l.Contained, l.Commit = true, "c1" }),
			[]group.Receipt{{Begin: "c", End: "c", Kind: group.KindLanding, Op: 1, Exit: &two}, {Begin: "b", End: "e", Kind: group.KindLanding, Op: 2}}, "already held the run"},
		"found in the branch, the earlier command never took the run": {in, alter(func(l *group.Landing) { l.Contained, l.Commit = true, "c1" }),
			[]group.Receipt{{Kind: group.KindLanding, Op: 1}, {Begin: "b", End: "e", Kind: group.KindLanding, Op: 2}}, "already held the run"},
	} {
		t.Run(name, func(t *testing.T) {
			c := group.Conforms(tc.in, tc.l, events, tc.receipts, group.Evidence{Journal: true})
			if c.Conforms || !strings.Contains(c.Why, tc.why) {
				t.Errorf("%+v, want %q", c, tc.why)
			}
		})
	}
}
