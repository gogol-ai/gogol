package group_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
)

// fakeEnv is a group whose members' commands are scripted. calls lists
// every method that reads a member or starts a command, in order.
type fakeEnv struct {
	g     *group.Group
	calls []string
	out   []string

	journals  map[string]*group.Landing // what a member's own journal shows
	targets   map[string]group.Target
	depsErr   map[string]error
	check     map[string]string // outcome of a check, default ok
	land      map[string]string // outcome of a landing, default ok
	onCheck   func(member string)
	onLand    func(member string)
	reconcile error
	// landsOutside makes a landing land with a record that does not conform.
	landsOutside map[string]string
	// found: the member's gogol land finds its landing already in the
	// branch, wherever the branch is; without it a landing bound to a
	// commit the branch is not at is refused, as --into refuses.
	found       map[string]bool
	afterIntent func()
}

func newFake(g *group.Group) *fakeEnv {
	f := &fakeEnv{g: g, journals: map[string]*group.Landing{}, targets: map[string]group.Target{}, depsErr: map[string]error{},
		check: map[string]string{}, land: map[string]string{}, landsOutside: map[string]string{}, found: map[string]bool{}}
	for _, m := range g.Members {
		f.targets[m.ID] = group.Target{Branch: "main", Head: "h-" + m.ID}
	}
	return f
}

func (f *fakeEnv) call(format string, a ...any) { f.calls = append(f.calls, fmt.Sprintf(format, a...)) }

func (f *fakeEnv) Group() *group.Group { return f.g }

func (f *fakeEnv) MemberLanding(member string) (*group.Landing, error) {
	f.call("journal %s", member)
	return f.journals[member], nil
}

func (f *fakeEnv) Reconcile() error { f.call("reconcile"); return f.reconcile }

func (f *fakeEnv) Target(member string) (group.Target, error) {
	f.call("target %s", member)
	return f.targets[member], nil
}

func (f *fakeEnv) DepsAsRecorded(member string) error {
	f.call("deps %s", member)
	return f.depsErr[member]
}

func (f *fakeEnv) Check(member string, req group.LandRequest, t group.Target) (string, error) {
	f.call("check %s %s %s@%s", member, req.Mode, t.Branch, t.Head)
	if f.onCheck != nil {
		f.onCheck(member)
	}
	if out := f.check[member]; out != "" {
		return out, nil
	}
	return group.ChildOK, nil
}

func (f *fakeEnv) Land(member string, req group.LandRequest, t group.Target) (string, error) {
	f.call("land %s %s %s@%s", member, req.Mode, t.Branch, t.Head)
	in := f.g.OpenIntent()
	im := in.Member(member)
	im.Started, im.Ended = true, ""
	f.g.Landing = group.LandingPartial
	if f.onLand != nil {
		f.onLand(member)
	}
	out := f.land[member]
	if out == "" {
		out = group.ChildOK
		if now, ok := f.targets[member]; ok && now.Head != t.Head && !f.found[member] {
			out = group.ChildRefused
		}
	}
	switch out {
	case group.ChildOK:
		l := &group.Landing{Member: member, RunID: f.g.Run(member), Branch: t.Branch, HeadBefore: t.Head, Commit: "c-" + member, Mode: req.Mode,
			NoSandbox: req.NoSandbox, IntentID: in.ID, Conforms: true}
		if why := f.landsOutside[member]; why != "" {
			l.Conforms, l.Why = false, why
		}
		f.journals[member] = l
		im.Ended = group.LandingMade
	case group.ChildRefused:
		im.Ended = group.LandingRefused
	default:
		im.Ended = group.LandingFailed
	}
	return out, nil
}

func (f *fakeEnv) RecordLanding(l group.Landing) error {
	f.call("record landing %s conforms=%v", l.Member, l.Conforms)
	f.g.Landings = append(f.g.Landings, l)
	return nil
}

func (f *fakeEnv) RecordChecked(results map[string]string, passed bool) error {
	f.call("record checked passed=%v n=%d", passed, len(results))
	return nil
}

func (f *fakeEnv) RecordIntent(in group.Intent) error {
	f.call("record intent %s", in.Mode)
	in.ID, in.State = int64(len(f.g.Intents)+1), group.IntentOpen
	f.g.Intents = append(f.g.Intents, in)
	return nil
}

func (f *fakeEnv) SetExpectedHead(member, head string) error {
	f.call("expected head %s %s", member, head)
	f.g.OpenIntent().Member(member).ExpectedHead = head
	return nil
}

func (f *fakeEnv) Abandon(why string) error {
	f.call("abandon")
	f.g.OpenIntent().State = group.IntentAbandoned
	f.g.Landing = ""
	return nil
}

func (f *fakeEnv) RecordStop(landed, notLanded []string) error {
	f.call("record stop landed=%s not=%s", strings.Join(landed, ","), strings.Join(notLanded, ","))
	return nil
}

func (f *fakeEnv) Finish(state string) error {
	f.call("finish %s", state)
	f.g.Landing = state
	if in := f.g.OpenIntent(); in != nil {
		in.State = group.IntentClosed
	}
	return nil
}

func (f *fakeEnv) AfterIntent() {
	if f.afterIntent != nil {
		f.afterIntent()
	}
}

func (f *fakeEnv) Say(format string, a ...any) { f.out = append(f.out, fmt.Sprintf(format, a...)) }

func (f *fakeEnv) index(call string) int {
	return slices.IndexFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, call) })
}

func (f *fakeEnv) has(call string) bool { return f.index(call) >= 0 }

func (f *fakeEnv) said(s string) bool {
	return slices.ContainsFunc(f.out, func(l string) bool { return strings.Contains(l, s) })
}

func land(t *testing.T, f *fakeEnv, mode string) int {
	t.Helper()
	code, err := group.Land(f, group.LandRequest{Mode: mode})
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestLandAllPass(t *testing.T) {
	f := newFake(twoMembers())
	if code := land(t, f, "squash"); code != group.ExitLanded {
		t.Fatalf("exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
	}
	// Both checked, the dependencies hashed again, the intent recorded, and
	// only then the landings, in order.
	order := []string{"check api squash main@h-api", "check web squash main@h-web", "record checked passed=true", "record intent squash",
		"land api squash main@h-api", "record landing api conforms=true", "land web squash main@h-web", "record landing web conforms=true", "finish landed"}
	last := -1
	for _, c := range order {
		i := f.index(c)
		if i <= last {
			t.Fatalf("%q is missing or out of order in\n%s", c, strings.Join(f.calls, "\n"))
		}
		last = i
	}
	if n := strings.Count(strings.Join(f.calls, "\n"), "deps web"); n != 2 {
		t.Errorf("web's dependencies were hashed %d times, want before and after the checks", n)
	}
	in := f.g.Intents[0]
	if in.State != group.IntentClosed || in.Member("web").ExpectedHead != "h-web" || in.Member("api").RunID != "r1" || f.g.Landing != group.LandingLanded {
		t.Errorf("%+v", in)
	}
	// Landing twice: nothing runs.
	f.calls = nil
	if code := land(t, f, "merge"); code != group.ExitLanded || len(f.calls) != 0 || !f.said("already landed") {
		t.Errorf("again: exit %d, calls %v", code, f.calls)
	}
}

func TestLandCheckFails(t *testing.T) {
	f := newFake(twoMembers())
	f.check["api"] = group.ChildRefused
	if code := land(t, f, "ff"); code != group.ExitRefused {
		t.Fatalf("exit %d", code)
	}
	// All results are reported, no intent, nothing landed.
	if !f.has("check web") || f.has("record intent") || f.has("land ") || !f.has("record checked passed=false n=2") || len(f.g.Intents) != 0 {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
	if !f.said("api") || !f.said("would land into main at h-web") || !f.said("no branch was changed") {
		t.Errorf("output:\n%s", strings.Join(f.out, "\n"))
	}
}

func TestLandDependencyChangedByCheck(t *testing.T) {
	f := newFake(twoMembers())
	f.onCheck = func(member string) {
		if member == "web" {
			f.depsErr["web"] = errors.New("api's tree is t9, recorded t1")
		}
	}
	if code := land(t, f, "squash"); code != group.ExitRefused || f.has("record intent") || f.has("land ") || !f.said("api's tree is t9, recorded t1") {
		t.Fatalf("exit %d\n%s", code, strings.Join(f.calls, "\n"))
	}
}

// A result marked while the checks ran, or after them, is not landed.
func TestLandMarkedDuringLanding(t *testing.T) {
	mark := func(f *fakeEnv, member, run string) {
		f.g.Results = append(f.g.Results, group.Result{ID: int64(len(f.g.Results) + 1), Member: member, RunID: run, Status: "succeeded", Tree: "t1",
			Marks: group.Marks{JournalMismatch: true}})
	}
	t.Run("by a check", func(t *testing.T) {
		f := newFake(twoMembers())
		f.onCheck = func(member string) {
			if member == "web" {
				mark(f, "api", "r1")
			}
		}
		if code := land(t, f, "ff"); code != group.ExitRefused || f.has("record intent") || f.has("land ") || !f.has("record checked passed=false") ||
			!f.said("refused after the checks: it is not done") {
			t.Fatalf("exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
		}
	})
	t.Run("after the intent, before any landing", func(t *testing.T) {
		f := newFake(twoMembers())
		f.afterIntent = func() { mark(f, "api", "r1") }
		if code := land(t, f, "ff"); code != group.ExitRefused || f.has("land ") || f.g.Intents[0].State != group.IntentAbandoned || !f.said("member api is not landed") {
			t.Fatalf("exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
		}
	})
	t.Run("after the first landing", func(t *testing.T) {
		f := newFake(twoMembers())
		f.onLand = func(member string) { mark(f, "web", "w1") }
		if code := land(t, f, "ff"); code != group.ExitStopped || f.has("land web") || f.g.Landing != group.LandingPartial || !f.said("member web is not landed") {
			t.Fatalf("exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
		}
	})
	t.Run("a dependency marked after its landing", func(t *testing.T) {
		f := newFake(twoMembers())
		f.onLand = func(member string) {
			if member == "api" {
				mark(f, "api", "r1")
			}
		}
		if code := land(t, f, "ff"); code != group.ExitStopped || !f.has("land api") || f.has("land web") || f.g.Landing != group.LandingPartial ||
			!f.said("member web is not landed") || !f.said("the result of api it used is now marked journal_mismatch") {
			t.Fatalf("exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
		}
	})
}

func TestLandRequires(t *testing.T) {
	// A member that is not done.
	g := twoMembers()
	g.Results[1].Status = "failed"
	f := newFake(g)
	if code := land(t, f, "ff"); code != group.ExitRefused || f.has("check ") || !f.said("member web is not done") {
		t.Fatalf("exit %d\n%s", code, strings.Join(f.out, "\n"))
	}
	// A dependency that is not as recorded, before any check.
	f = newFake(twoMembers())
	f.depsErr["web"] = errors.New("api's tree is t9, recorded t1")
	if code := land(t, f, "ff"); code != group.ExitRefused || f.has("check ") || !f.said("recorded t1") {
		t.Fatalf("exit %d", code)
	}
	// A run owned by a live process.
	f = newFake(twoMembers())
	f.reconcile = errors.New("run w1 of member web is being executed by another gogol process")
	if code := land(t, f, "ff"); code != group.ExitRefused || f.has("check ") {
		t.Fatalf("exit %d", code)
	}
}

func TestLandFirstRefusedAbandons(t *testing.T) {
	f := newFake(twoMembers())
	f.land["api"] = group.ChildRefused
	if code := land(t, f, "ff"); code != group.ExitRefused {
		t.Fatalf("exit %d", code)
	}
	if !f.has("abandon") || f.has("land web") || f.g.Intents[0].State != group.IntentAbandoned || f.g.Landing != "" {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
	// The next landing checks anew and may have another mode.
	f.land["api"] = ""
	f.calls = nil
	if code := land(t, f, "merge"); code != group.ExitLanded || len(f.g.Intents) != 2 || f.g.Intents[1].Mode != "merge" {
		t.Fatalf("exit %d\n%s", code, strings.Join(f.calls, "\n"))
	}
}

func TestLandStopsAfterFirst(t *testing.T) {
	for _, out := range []string{group.ChildFailed, group.ChildRefused} {
		t.Run(out, func(t *testing.T) {
			f := newFake(twoMembers())
			f.land["web"] = out
			if code := land(t, f, "squash"); code != group.ExitStopped {
				t.Fatalf("exit %d", code)
			}
			if !f.has("record stop landed=api not=web") || f.has("abandon") || f.g.Landing != group.LandingPartial || f.g.OpenIntent() == nil {
				t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
			}
			for _, want := range []string{"into main at c-api (before the landing: h-api", "with main checked out in its repository: git reset --keep h-api", "not atomic", "does not undo", "gogol group land  --squash"} {
				if !f.said(want) {
					t.Errorf("output lacks %q:\n%s", want, strings.Join(f.out, "\n"))
				}
			}

			// Another mode is refused before anything runs; the fact that
			// api is landed stays.
			f.calls = nil
			if code := land(t, f, "merge"); code != group.ExitRefused || f.has("check ") || f.has("land ") || f.has("reconcile") || f.has("target") {
				t.Fatalf("another mode: exit %d\n%s", code, strings.Join(f.calls, "\n"))
			}
			if !f.said("a squash landing of api, web was started") {
				t.Errorf("output:\n%s", strings.Join(f.out, "\n"))
			}

			// The same mode continues: web is checked again and landed
			// into the intent's branch; api is not landed again.
			f.land["web"] = ""
			f.calls = nil
			f.targets["web"] = group.Target{Branch: "main", Head: "h-web-2"}
			if code := land(t, f, "squash"); code != group.ExitLanded {
				t.Fatalf("continue: exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
			}
			// A landing that failed with the branch moved is looked at by
			// gogol land with the commit the intent expected, before the
			// expected commit is changed.
			if i := f.index("land web squash main@h-web"); out == group.ChildFailed && (i < 0 || i > f.index("expected head web")) {
				t.Errorf("the failed landing was not looked at first:\n%s", strings.Join(f.calls, "\n"))
			}
			if f.has("check api") || f.has("land api") || !f.has("check web squash main@h-web-2") || !f.has("expected head web h-web-2") ||
				f.index("expected head web") > f.index("land web squash main@h-web-2") || f.has("record intent") || len(f.g.Intents) != 1 {
				t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
			}
		})
	}
}

// partial is a group whose intent (squash) has api landed and web left.
func partial() *fakeEnv {
	f := newFake(twoMembers())
	f.land["web"] = group.ChildFailed
	_, _ = group.Land(f, group.LandRequest{Mode: "squash"})
	f.land["web"] = ""
	f.calls, f.out = nil, nil
	return f
}

func TestLandOpenIntentOrder(t *testing.T) {
	// Step 1 before step 2: a landing made by hand is recorded although the
	// command is then refused for its mode.
	f := partial()
	f.journals["web"] = &group.Landing{Member: "web", RunID: "w1", Branch: "feature/test", Mode: "ff", Why: "it was not made by a landing command of the group"}
	if code := land(t, f, "merge"); code != group.ExitRefused {
		t.Fatalf("exit %d", code)
	}
	if !f.has("record landing web conforms=false") || f.has("check ") || f.has("land ") || f.has("reconcile") {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
	// With the intent's mode the group then ends outside its intent.
	f.calls = nil
	if code := land(t, f, "squash"); code != group.ExitStopped || !f.has("finish landed_outside_intent") || f.g.Landing != group.LandingOutside ||
		!f.said("intended: squash into main at h-web") || !f.said("feature/test") {
		t.Fatalf("exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
	}
	// Final: found again, exit 1, nothing runs.
	f.calls = nil
	if code := land(t, f, "squash"); code != group.ExitStopped || len(f.calls) != 0 {
		t.Errorf("again: exit %d %v", code, f.calls)
	}

	// Step 1 also when step 5 refuses: a third member's dependency cannot
	// be checked.
	f = partial()
	f.g.Members = append(f.g.Members, group.Member{ID: "docs", DependsOn: []string{"api"}})
	f.g.Operations = append(f.g.Operations, group.Operation{ID: 9, Member: "docs", Kind: group.KindLaunch, Number: 1, RunID: "d1", Outcome: group.OutcomeEnded,
		Deps: []group.DepRecord{{Member: "api", RunID: "r1", Tree: "t1"}}})
	f.g.Results = append(f.g.Results, group.Result{ID: 9, Member: "docs", RunID: "d1", Status: "succeeded", Tree: "d"})
	f.g.Intents[0].Members = append(f.g.Intents[0].Members, group.IntentMember{Member: "docs", RunID: "d1", Branch: "main", ExpectedHead: "h-docs"})
	f.targets["docs"] = group.Target{Branch: "main", Head: "h-docs"}
	// web's landing died after gogol land made it: its journal shows it.
	f.g.Intents[0].Member("web").Ended = ""
	f.journals["web"] = &group.Landing{Member: "web", RunID: "w1", Branch: "main", HeadBefore: "h-web", Commit: "c-web", Mode: "squash", Conforms: true}
	f.depsErr["docs"] = errors.New("api's tree cannot be checked: its worktree is gone")
	if code := land(t, f, "squash"); code != group.ExitRefused {
		t.Fatalf("exit %d", code)
	}
	if !f.has("record landing web conforms=true") || f.has("land ") || f.has("check ") || f.g.LandingOf("web") == nil || f.g.LandingOf("docs") != nil ||
		f.g.Landing != group.LandingPartial || !f.said("cannot be checked") {
		t.Errorf("calls:\n%s\n%s", strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
	}
}

func TestLandRecoversStartedLanding(t *testing.T) {
	// A landing started with no recorded end and no landing record: it is
	// run again with the intent's mode and target before anything is
	// decided or checked.
	f := partial()
	f.g.Intents[0].Member("web").Ended = ""
	f.targets["web"] = group.Target{Branch: "main", Head: "moved"}
	f.found["web"] = true
	if code := land(t, f, "squash"); code != group.ExitLanded {
		t.Fatalf("exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
	}
	if i := f.index("land web squash main@h-web"); i < 0 || f.has("check ") || f.has("abandon") || f.has("expected head") {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}

	// The first member's landing was started and left no trace: with
	// another mode nothing runs.
	f = newFake(twoMembers())
	f.afterIntent = func() { panic("killed") }
	func() {
		defer func() { recover() }()
		land(t, f, "squash")
	}()
	f.afterIntent = nil
	f.g.Intents[0].Member("api").Started = true
	f.g.Landing = group.LandingPartial
	f.calls = nil
	if code := land(t, f, "merge"); code != group.ExitRefused || f.has("land ") || f.has("check ") || !f.said("gogol group land  --squash") {
		t.Fatalf("exit %d\n%s", code, strings.Join(f.calls, "\n"))
	}
	// With the intent's mode it is recovered first, then web checked.
	f.calls = nil
	if code := land(t, f, "squash"); code != group.ExitLanded || f.index("land api squash main@h-api") > f.index("check web") || f.has("check api") || f.has("abandon") {
		t.Fatalf("exit %d\n%s", code, strings.Join(f.calls, "\n"))
	}

	// A landing that was started and did not move its branch is not run
	// again for a member that is no longer done, or whose dependency is
	// marked.
	for _, marked := range []struct{ member, run string }{{"web", "w1"}, {"api", "r1"}} {
		f = partial()
		f.g.Intents[0].Member("web").Ended = ""
		f.g.Results = append(f.g.Results, group.Result{ID: 9, Member: marked.member, RunID: marked.run, Status: "succeeded", Tree: "t1",
			Marks: group.Marks{JournalMismatch: true}})
		if code := land(t, f, "squash"); code != group.ExitRefused || f.has("land ") || f.has("check ") || f.g.Landing != group.LandingPartial || !f.said("is not run again: it is not done") {
			t.Errorf("%s marked: exit %d\n%s\n%s", marked.member, code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
		}
	}

	// A recovery that is refused with nothing changed, and nothing else
	// landed: the intent is abandoned and everything checked anew.
	f = newFake(twoMembers())
	f.afterIntent = func() { panic("killed") }
	func() {
		defer func() { recover() }()
		land(t, f, "squash")
	}()
	f.afterIntent = nil
	f.g.Intents[0].Member("api").Started = true
	f.land["api"] = group.ChildRefused
	f.calls = nil
	if code := land(t, f, "squash"); code != group.ExitRefused || !f.has("abandon") || f.index("land api") > f.index("abandon") {
		t.Fatalf("exit %d\n%s", code, strings.Join(f.calls, "\n"))
	}
}

func TestLandNothingStartedIsNotBinding(t *testing.T) {
	f := newFake(twoMembers())
	f.afterIntent = func() { panic("killed") }
	func() {
		defer func() { recover() }()
		land(t, f, "squash")
	}()
	f.afterIntent = nil
	f.calls = nil
	if code := land(t, f, "merge"); code != group.ExitLanded {
		t.Fatalf("exit %d", code)
	}
	if f.index("abandon") < 0 || f.index("abandon") > f.index("check api merge") || len(f.g.Intents) != 2 || f.g.Intents[0].State != group.IntentAbandoned ||
		f.g.Intents[1].Mode != "merge" {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
}

func TestLandStandingIntentBranch(t *testing.T) {
	f := partial()
	f.targets["web"] = group.Target{Branch: "feature", Head: "x"}
	if code := land(t, f, "squash"); code != group.ExitRefused || f.has("check web") || f.has("land web") || !f.said("its directory is on feature, the landing intent names main") {
		t.Fatalf("exit %d\n%s", code, strings.Join(f.out, "\n"))
	}
	// The repeated check refuses: nothing more is landed.
	f = partial()
	f.check["web"] = group.ChildRefused
	if code := land(t, f, "squash"); code != group.ExitRefused || f.has("land web") || f.g.Landing != group.LandingPartial {
		t.Fatalf("exit %d", code)
	}
}

func TestLandOutsideIntent(t *testing.T) {
	// Landed by hand before any intent: the others are checked and landed,
	// and the group ends outside its intent.
	f := newFake(twoMembers())
	f.journals["api"] = &group.Landing{Member: "api", RunID: "r1", Branch: "main", Mode: "ff", Why: "it was made when the group had no landing intent"}
	if code := land(t, f, "ff"); code != group.ExitStopped {
		t.Fatalf("exit %d", code)
	}
	if f.has("check api") || !f.has("check web") || !f.has("land web") || !f.has("finish landed_outside_intent") || len(f.g.Intents[0].Members) != 1 {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
	// A landing of the group that cannot be confirmed.
	f = newFake(twoMembers())
	f.landsOutside["api"] = "it could not be confirmed as the group's"
	if code := land(t, f, "ff"); code != group.ExitStopped || !f.has("land web") || f.g.Landing != group.LandingOutside || !f.said("could not be confirmed") {
		t.Fatalf("exit %d\n%s", code, strings.Join(f.calls, "\n"))
	}
}

// A landing whose command failed may have moved the branch: where the
// branch is says whether gogol land must look before anything is checked.
func TestLandRecoversFailedLanding(t *testing.T) {
	// The branch moved: the landing is found from the commit the intent
	// expected, which is not replaced by the branch's present commit.
	f := partial()
	f.targets["web"] = group.Target{Branch: "main", Head: "c-web"}
	f.found["web"] = true
	if code := land(t, f, "squash"); code != group.ExitLanded {
		t.Fatalf("exit %d\n%s\n%s", code, strings.Join(f.calls, "\n"), strings.Join(f.out, "\n"))
	}
	if !f.has("land web squash main@h-web") || f.has("check ") || f.has("expected head") || f.g.LandingOf("web").HeadBefore != "h-web" ||
		f.g.Intents[0].Member("web").ExpectedHead != "h-web" {
		t.Errorf("landing %+v\ncalls:\n%s", f.g.LandingOf("web"), strings.Join(f.calls, "\n"))
	}
	// The branch is where the intent expects it: nothing was landed, and
	// the member is checked before it is landed.
	f = partial()
	if code := land(t, f, "squash"); code != group.ExitLanded {
		t.Fatalf("exit %d", code)
	}
	if i, j := f.index("check web"), f.index("land web"); i < 0 || j < i || f.has("expected head") {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
	// The directory is on another branch: nothing can be told, nothing runs.
	for _, ended := range []string{"", group.LandingFailed} {
		f = partial()
		f.g.Intents[0].Member("web").Ended = ended
		f.targets["web"] = group.Target{Branch: "feature", Head: "x"}
		if code := land(t, f, "squash"); code != group.ExitRefused || f.has("land ") || f.has("check ") || f.has("abandon") || f.g.OpenIntent() == nil {
			t.Errorf("ended %q: exit %d\n%s", ended, code, strings.Join(f.calls, "\n"))
		}
	}
}
