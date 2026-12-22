//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
)

// gated is a task whose file is committed by the run and whose check a
// squash or merge gate re-runs; check is the check's command.
func gated(check string) string {
	return "  - id: build\n    executor: shell\n    command: 'echo made > out.txt'\n    writes: [\"out.txt\"]\n" +
		"    checks:\n      - {name: made, command: '" + check + "'}\n"
}

// poisons is a check that writes into its snapshot of api when ROOT/poison
// exists, as a check with the user's privileges can: it gives the
// snapshot's top its write bit back first.
const poisons = `if [ -f ROOT/poison ]; then ` + poisonAPI + `; fi; test -f out.txt`

// three is a succeeded group: api, and web and docs that depend on it.
func three(t *testing.T) *grp {
	t.Helper()
	g := newGroup(t, mem{id: "api", tasks: gated("test -f out.txt")}, mem{id: "web", deps: []string{"api"}, tasks: gated(poisons)},
		mem{id: "docs", deps: []string{"api"}, tasks: gated("test -f out.txt")})
	g.mustStart()
	return g
}

func (g *grp) heads() map[string]string {
	g.t.Helper()
	out := map[string]string{}
	for _, m := range g.state().Members {
		out[m.ID] = git(g.t, m.Dir, "rev-parse", "refs/heads/main")
	}
	return out
}

// landed checks which members are recorded as landed and how.
func (g *grp) landed(t *testing.T, state string, conforming, outside []string) {
	t.Helper()
	gr := g.state()
	if gr.Landing != state {
		t.Errorf("the group's landing is %q, want %q\n%s", gr.Landing, state, g.status())
	}
	for _, m := range gr.Members {
		l := gr.LandingOf(m.ID)
		switch {
		case slices.Contains(conforming, m.ID):
			if l == nil || !l.Conforms {
				t.Errorf("%s: landing %+v, want one by the intent", m.ID, l)
			}
		case slices.Contains(outside, m.ID):
			if l == nil || l.Conforms || l.Why == "" {
				t.Errorf("%s: landing %+v, want one outside the intent", m.ID, l)
			}
		case l != nil:
			t.Errorf("%s: landed: %+v", m.ID, l)
		}
	}
}

func (g *grp) count(member, typ string) int {
	g.t.Helper()
	var n int
	if err := g.memberDB(member).QueryRow(`SELECT COUNT(*) FROM execution_events WHERE run_id = ? AND type = ?`, g.run(member), typ).Scan(&n); err != nil {
		g.t.Fatal(err)
	}
	return n
}

func commitOn(t *testing.T, dir, file string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", file)
	git(t, dir, "commit", "-q", "-m", "operator: "+file)
	return headOf(t, dir)
}

// Every member is checked before any is landed.
func TestGroupLandChecksFirst(t *testing.T) {
	t.Parallel()
	g := three(t)
	before := g.heads()
	same := func(what string) {
		t.Helper()
		if now := g.heads(); !slices.Equal([]string{now["api"], now["web"], now["docs"]}, []string{before["api"], before["web"], before["docs"]}) {
			t.Fatalf("%s: a branch was changed: %v, were %v", what, now, before)
		}
		if n := len(g.state().Intents); n != 0 {
			t.Fatalf("%s: %d intents", what, n)
		}
	}
	// The branch of the second member moved: a fast-forward is refused,
	// every result is reported, nothing is landed.
	git(t, g.dir("web"), "checkout", "-q", "-b", "side")
	moved := commitOn(t, g.dir("web"), "op.txt")
	git(t, g.dir("web"), "checkout", "-q", "main")
	git(t, g.dir("web"), "merge", "-q", "--ff-only", "side")
	before["web"] = moved
	out, code := g.gogol("group", "land", g.id)
	if code != 2 {
		t.Fatalf("a moved branch: exit %d\n%s", code, out)
	}
	g.has(t, out, "api          would land into main", "docs         would land into main", "web          refused", "no branch was changed")
	same("a moved branch")

	// web's snapshot of api changed since the run.
	snap := g.snapshot("web", "api")
	g.poison("web", "api")
	out, code = g.gogol("group", "land", g.id, "--squash", "--no-sandbox")
	if code != 2 || strings.Contains(out, "== api: check") {
		t.Fatalf("a changed snapshot: exit %d\n%s", code, out)
	}
	g.has(t, out, "the snapshot of api", snap, "recorded tree "+g.state().LatestResult("api").Tree, "poison.txt")
	same("a changed snapshot")
	g.unpoison("web", "api")
	// api's worktree changed after web was launched: web's checks see
	// its snapshot, and the check of web is not refused for it.
	extra := filepath.Join(g.runDir("api"), "extra.txt")
	os.WriteFile(extra, []byte("x\n"), 0o644)
	out, _ = g.gogol("group", "land", g.id, "--squash", "--no-sandbox")
	if strings.Contains(out, "web          refused") {
		t.Errorf("web refused for api's worktree:\n%s", out)
	}
	same("a changed worktree of a dependency")
	os.Remove(extra)

	// A check of web's gate writes into api's worktree: refused in the
	// check phase, with no intent.
	g.write("poison", "")
	out, code = g.gogol("group", "land", g.id, "--squash", "--no-sandbox")
	if code != 2 {
		t.Fatalf("a gate that writes a dependency: exit %d\n%s", code, out)
	}
	g.has(t, out, "the snapshot "+snap, "not intact or not of the tree "+g.state().LatestResult("api").Tree, "poison.txt", "web          refused")
	same("a gate that writes a dependency")
	if r := g.state().LatestResult("web"); r.Marks.Any() {
		t.Errorf("web's run is marked for what a gate's check did: %+v", r)
	}
	g.unpoison("web", "api")
	os.Remove(filepath.Join(g.root, "poison"))

	// By squash: the gate runs in the check and in the landing.
	out, code = g.gogol("group", "land", g.id, "--squash", "--no-sandbox")
	if code != 0 {
		t.Fatalf("squash: exit %d\n%s", code, out)
	}
	g.landed(t, group.LandingLanded, []string{"api", "web", "docs"}, nil)
	for _, m := range []string{"api", "web", "docs"} {
		if n := g.count(m, "run.verified"); n < 2 {
			t.Errorf("%s: the gate ran %d times, want in the check and in the landing", m, n)
		}
		if l := g.state().LandingOf(m); l.Mode != "squash" || !l.NoSandbox || l.HeadBefore != before[m] || l.Commit != headOf(t, g.dir(m)) {
			t.Errorf("%s: %+v", m, l)
		}
	}
	if out, code := g.gogol("group", "journal", g.id); code != 0 {
		t.Errorf("journal: %d\n%s", code, out)
	}
}

// What happens between the intent and a member's landing does not land the
// member anywhere else than the intent says.
func TestGroupLandAfterIntent(t *testing.T) {
	t.Parallel()
	t.Run("a gate writes a dependency during the landing", func(t *testing.T) {
		g := three(t)
		before := g.heads()
		out, code := g.hook("group:intent:recorded=sh:touch ROOT/poison", "group", "land", g.id, "--squash", "--no-sandbox")
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingPartial, []string{"api"}, nil)
		if now := g.heads(); now["api"] == before["api"] || now["web"] != before["web"] || now["docs"] != before["docs"] {
			t.Errorf("branches %v, were %v", now, before)
		}
		g.has(t, out, "The landing of group "+g.id+" stopped.", "Landed:", "api          into main at ", "before the landing: "+before["api"][:7], "Not landed:", "web", "docs",
			"not atomic", "does not undo", "gogol group land "+g.id+" --squash --no-sandbox")
		g.has(t, g.status(), "Landing:  partially_landed")
		evs := g.events()
		if i := slices.Index(evs, group.EventLandingStopped); i < 0 {
			t.Errorf("no stop on record:\n%s", strings.Join(evs, "\n"))
		}
		// While the snapshot is changed, the landing says how to go on
		// under the open intent.
		out, code = g.gogol("group", "land", g.id, "--squash", "--no-sandbox")
		if code == 0 {
			t.Fatalf("landed with a changed snapshot:\n%s", out)
		}
		g.has(t, out, "Under the open landing intent no run is replaced: land web by hand with gogol land "+g.run("web"), "landed_outside_intent")
		// Continued by the same command once the cause is removed.
		g.unpoison("web", "api")
		os.Remove(filepath.Join(g.root, "poison"))
		out, code = g.gogol("group", "land", g.id, "--squash", "--no-sandbox")
		if code != 0 || strings.Contains(out, "== api:") {
			t.Fatalf("continue: exit %d\n%s", code, out)
		}
		g.has(t, out, "== web: check", "== docs: check")
		g.landed(t, group.LandingLanded, []string{"api", "web", "docs"}, nil)
	})
	t.Run("a member's directory switched to another branch", func(t *testing.T) {
		g := three(t)
		before := g.heads()
		out, code := g.hook("group:intent:recorded=sh:git -C ROOT/web checkout -q -b other", "group", "land", g.id)
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingPartial, []string{"api"}, nil)
		if git(t, g.dir("web"), "rev-parse", "other") != before["web"] || g.heads()["web"] != before["web"] {
			t.Error("web was landed")
		}
		// The intent names main: a member on another branch is refused.
		out, code = g.gogol("group", "land", g.id)
		if code != 2 || g.heads()["docs"] != before["docs"] {
			t.Fatalf("with web on another branch: exit %d\n%s", code, out)
		}
		g.has(t, out, "its directory is on other, the landing intent names main")
		g.landed(t, group.LandingPartial, []string{"api"}, nil)
		git(t, g.dir("web"), "checkout", "-q", "main")
		if out, code := g.gogol("group", "land", g.id); code != 0 {
			t.Fatalf("continue: exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingLanded, []string{"api", "web", "docs"}, nil)
	})
}

// A group command or a member's gogol land killed inside a landing: the
// next group land records facts first, keeps the mode of a landing that
// may have begun, recovers it, and only then decides.
func TestGroupLandCrashes(t *testing.T) {
	t.Parallel()
	gate := []string{"--squash", "--no-sandbox"}
	land := func(g *grp, hooks string, flags ...string) (string, int) {
		return g.hook(hooks, append([]string{"group", "land", g.id}, flags...)...)
	}
	all := []string{"api", "web", "docs"}
	t.Run("a: killed after the intent", func(t *testing.T) {
		g := three(t)
		before := g.heads()
		if out, code := land(g, "group:intent:recorded=kill", gate...); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if now := g.heads(); now["api"] != before["api"] {
			t.Fatal("a branch moved before any landing started")
		}
		out, code := land(g, "", "--merge", "--no-sandbox")
		if code != 0 {
			t.Fatalf("another mode after an intent with nothing started: exit %d\n%s", code, out)
		}
		g.has(t, out, "abandoned", "== api: check")
		gr := g.state()
		if len(gr.Intents) != 2 || gr.Intents[0].State != group.IntentAbandoned || gr.Intents[1].Mode != "merge" || gr.LandingOf("api").Mode != "merge" {
			t.Errorf("intents %+v", gr.Intents)
		}
		g.landed(t, group.LandingLanded, all, nil)
	})
	t.Run("b: killed after a landing start was recorded", func(t *testing.T) {
		g := three(t)
		before := g.heads()
		if out, code := land(g, "group:op:recorded:landing:api=kill", gate...); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if im := g.state().OpenIntent().Member("api"); !im.Started || im.Ended != "" {
			t.Fatalf("the start is not on record: %+v", im)
		}
		ops := len(g.state().Operations)
		for _, flags := range [][]string{{"--merge", "--no-sandbox"}, {"--squash"}, nil} {
			out, code := land(g, "", flags...)
			if code != 2 || len(g.state().Operations) != ops {
				t.Errorf("land %v after a squash landing was started: exit %d\n%s", flags, code, out)
			}
			g.has(t, out, "a squash landing of api was started", "gogol group land "+g.id+" --squash --no-sandbox")
		}
		if now := g.heads(); !slices.Equal([]string{now["api"], now["web"], now["docs"]}, []string{before["api"], before["web"], before["docs"]}) {
			t.Fatal("a refused command changed a branch")
		}
		out, code := land(g, "", gate...)
		if code != 0 {
			t.Fatalf("the intent's mode: exit %d\n%s", code, out)
		}
		if i, j := strings.Index(out, "== api: gogol land"), strings.Index(out, "== web: check"); i < 0 || j < i {
			t.Errorf("api's landing was not recovered before the others were checked:\n%s", out)
		}
		if n := len(g.state().Intents); n != 1 {
			t.Errorf("%d intents", n)
		}
		g.landed(t, group.LandingLanded, all, nil)
	})
	t.Run("c: killed after gogol land returned", func(t *testing.T) {
		g := three(t)
		if out, code := land(g, "group:op:exited:landing:api=kill"); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if g.count("api", "run.landed") != 1 || g.state().LandingOf("api") != nil {
			t.Fatal("api is not landed and unrecorded")
		}
		out, code := land(g, "")
		if code != 0 || strings.Contains(out, "== api:") {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingLanded, all, nil)
		if n := g.count("api", "run.landed"); n != 1 {
			t.Errorf("api was landed %d times", n)
		}
	})
	t.Run("d: group and member killed after the branch moved", func(t *testing.T) {
		for _, flags := range [][]string{nil, gate} {
			g := three(t)
			before := g.heads()
			if out, code := land(g, "land:before-record:api=kill-parent", flags...); code != -1 {
				t.Fatalf("%v: exit %d\n%s", flags, code, out)
			}
			if g.heads()["api"] == before["api"] || g.count("api", "run.landed") != 0 {
				t.Fatalf("%v: api's branch did not move without a record", flags)
			}
			out, code := land(g, "", flags...)
			if code != 0 {
				t.Fatalf("%v: exit %d\n%s", flags, code, out)
			}
			if i, j := strings.Index(out, "== api: gogol land"), strings.Index(out, "== web: check"); i < 0 || j < i {
				t.Errorf("%v: api's landing was not recovered first:\n%s", flags, out)
			}
			if gr := g.state(); len(gr.Intents) != 1 || gr.LandingOf("api").HeadBefore != before["api"] {
				t.Errorf("%v: intents %+v, api %+v", flags, gr.Intents, gr.LandingOf("api"))
			}
			g.landed(t, group.LandingLanded, all, nil)
		}
	})
	t.Run("e: member killed after the branch moved", func(t *testing.T) {
		g := three(t)
		before := g.heads()
		out, code := land(g, "land:before-record:api=kill")
		if code != 1 || g.heads()["api"] == before["api"] {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingPartial, nil, nil)
		g.has(t, out, "stopped")
		if out, code := land(g, "", "--squash", "--no-sandbox"); code != 2 {
			t.Errorf("another mode: exit %d\n%s", code, out)
		}
		out, code = land(g, "")
		if code != 0 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		gr := g.state()
		if n := len(gr.Intents); n != 1 {
			t.Errorf("%d intents", n)
		}
		// The commit before the landing is the one the intent expected,
		// not where the killed command left the branch.
		if l, im := gr.LandingOf("api"), gr.Intents[0].Member("api"); l.HeadBefore != before["api"] || im.ExpectedHead != before["api"] || l.Commit != g.heads()["api"] {
			t.Errorf("api's landing %+v, intent %+v, before %s", l, im, before["api"])
		}
		if i, j := strings.Index(out, "Recovering the landing of api"), strings.Index(out, "== web: check"); i < 0 || j < i {
			t.Errorf("api's failed landing was not recovered before the others were checked:\n%s", out)
		}
		g.landed(t, group.LandingLanded, all, nil)
	})
	t.Run("e, squash: member killed after the branch moved", func(t *testing.T) {
		g := three(t)
		before := g.heads()
		if out, code := land(g, "land:before-record:api=kill", gate...); code != 1 || g.heads()["api"] == before["api"] {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if out, code := land(g, "", gate...); code != 0 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if l := g.state().LandingOf("api"); l.HeadBefore != before["api"] || l.Mode != "squash" {
			t.Errorf("api's landing %+v, before %s", l, before["api"])
		}
		g.landed(t, group.LandingLanded, all, nil)
	})
	t.Run("f: member killed before its receipt's end", func(t *testing.T) {
		g := three(t)
		out, code := land(g, "land:after-record:api=kill")
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingOutside, []string{"web", "docs"}, []string{"api"})
		g.has(t, out, "could not be confirmed", "landed outside its intent")
		g.has(t, g.status(), "Landing:  landed_outside_intent", "could not be confirmed")
		n := len(g.events())
		if out, code := land(g, ""); code != 1 || len(g.events()) != n {
			t.Errorf("again: exit %d\n%s", code, out)
		}
	})
}

// stopped is a group whose landing by fast-forward stopped after api: the
// landing of web was killed before it changed anything.
func stopped(t *testing.T, flags ...string) (*grp, map[string]string) {
	t.Helper()
	g := three(t)
	before := g.heads()
	out, code := g.hook("land:after-check:web=kill", append([]string{"group", "land", g.id}, flags...)...)
	if code != 1 || g.heads()["web"] != before["web"] || g.heads()["api"] == before["api"] {
		t.Fatalf("exit %d\n%s", code, out)
	}
	g.landed(t, group.LandingPartial, []string{"api"}, nil)
	return g, before
}

func TestGroupLandContinues(t *testing.T) {
	t.Parallel()
	t.Run("every remaining member is checked again", func(t *testing.T) {
		g, before := stopped(t)
		// Changed with the same HEAD: the repeated check refuses.
		file := filepath.Join(g.runDir("web"), "out.txt")
		os.WriteFile(file, []byte("other\n"), 0o644)
		out, code := g.gogol("group", "land", g.id)
		if code != 2 || g.heads()["docs"] != before["docs"] || g.heads()["web"] != before["web"] {
			t.Fatalf("a changed worktree: exit %d\n%s", code, out)
		}
		g.has(t, out, "web          refused", "docs         would land")
		g.landed(t, group.LandingPartial, []string{"api"}, nil)
		os.WriteFile(file, []byte("made\n"), 0o644)
		out, code = g.gogol("group", "land", g.id)
		if code != 0 || strings.Contains(out, "== api:") {
			t.Fatalf("continue: exit %d\n%s", code, out)
		}
		g.has(t, out, "== web: check", "== docs: check", "== web: gogol land", "== docs: gogol land")
		g.landed(t, group.LandingLanded, []string{"api", "web", "docs"}, nil)
	})
	t.Run("a remaining member's branch moved", func(t *testing.T) {
		g, _ := stopped(t, "--squash", "--no-sandbox")
		moved := commitOn(t, g.dir("web"), "op.txt")
		out, code := g.gogol("group", "land", g.id, "--squash", "--no-sandbox")
		if code != 0 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		gr := g.state()
		if !slices.Contains(g.events(), group.EventLandingExpectedHead+":web") || gr.Intents[0].Member("web").ExpectedHead != moved || gr.LandingOf("web").HeadBefore != moved {
			t.Errorf("the new expected HEAD: intent %+v, landing %+v", gr.Intents[0].Member("web"), gr.LandingOf("web"))
		}
		g.landed(t, group.LandingLanded, []string{"api", "web", "docs"}, nil)
	})
	t.Run("a dependency's worktree is gone", func(t *testing.T) {
		g := three(t)
		if out, code := g.hook("group:op:exited:landing:web=kill", "group", "land", g.id); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingPartial, []string{"api"}, nil)
		git(t, g.dir("api"), "worktree", "remove", "--force", g.runDir("api"))
		// The landing made is recorded, and docs is checked and landed
		// against its snapshot of api.
		out, code := g.gogol("group", "land", g.id)
		if code != 0 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingLanded, []string{"api", "web", "docs"}, nil)
	})
}

// A member landed by hand is landed outside the intent, whatever its
// flags, and the group can then only end landed_outside_intent.
// A member's journal changed while the checks of a landing ran: its result
// is marked by the check's own reconciliation, and no member is landed.
func TestGroupLandMarkedByCheck(t *testing.T) {
	t.Parallel()
	g := three(t)
	before := g.heads()
	cmd := g.command(g.wd, "group:op:exited:check:web=sh:touch ROOT/reached;group:op:exited:check:web=wait:ROOT/go", "group", "land", g.id)
	out := g.capture(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(g.root, "reached"))
	if _, err := g.memberDB("web").Exec(`UPDATE execution_events SET at = '2001-01-01T00:00:00Z' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, g.run("web")); err != nil {
		t.Fatal(err)
	}
	g.write("go", "")
	_ = cmd.Wait()
	gr := g.state()
	if code := cmd.ProcessState.ExitCode(); code != 2 || len(gr.Intents) != 0 || len(gr.Landings) != 0 {
		t.Fatalf("exit %d, intents %d, landings %d\n%s", code, len(gr.Intents), len(gr.Landings), out())
	}
	if now := g.heads(); now["api"] != before["api"] || now["web"] != before["web"] {
		t.Error("a branch moved")
	}
	if r := gr.LatestResult("web"); !r.Marks.JournalMismatch {
		t.Errorf("web's result %+v", r)
	}
	g.has(t, out(), "refused after the checks: it is not done", "journal_mismatch")
	// The mark lasts: the next command refuses before any check.
	if out, code := g.gogol("group", "land", g.id); code != 2 || strings.Contains(out, "== web: check") || !strings.Contains(out, "is not done") {
		t.Errorf("again: exit %d\n%s", code, out)
	}
}

// A member is not landed after the result it was started against got a
// mark, even when that dependency is landed already.
func TestGroupLandDependencyMarkedAfterLanding(t *testing.T) {
	t.Parallel()
	g := three(t)
	if out, code := g.hook("group:op:recorded:landing:web=kill", "group", "land", g.id); code != -1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	before := g.heads()
	if _, err := g.memberDB("api").Exec(`UPDATE execution_events SET at = '2001-01-01T00:00:00Z' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, g.run("api")); err != nil {
		t.Fatal(err)
	}
	out, code := g.gogol("group", "land", g.id)
	gr := g.state()
	if code != 2 || strings.Contains(out, "== web: gogol land") || gr.LandingOf("web") != nil || gr.LandingOf("docs") != nil || gr.Landing != group.LandingPartial {
		t.Fatalf("exit %d, landing %q\n%s", code, gr.Landing, out)
	}
	if now := g.heads(); now["web"] != before["web"] || now["docs"] != before["docs"] {
		t.Error("a branch moved")
	}
	if r := gr.LatestResult("api"); !r.Marks.JournalMismatch {
		t.Errorf("api's result %+v", r)
	}
	g.has(t, out, "the result of api it used is now marked journal_mismatch")
}

func TestGroupLandedOutsideIntent(t *testing.T) {
	t.Parallel()
	ends := func(t *testing.T, g *grp, conforming []string, wants ...string) {
		t.Helper()
		out, code := g.gogol("group", "land", g.id)
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingOutside, conforming, []string{"web"})
		g.has(t, out, "landed outside its intent")
		g.has(t, out+g.status(), wants...)
		n := len(g.events())
		if out, code := g.gogol("group", "land", g.id); code != 1 || len(g.events()) != n {
			t.Errorf("again: exit %d\n%s", code, out)
		}
		if out, code := g.gogol("group", "resume", g.id, "--new-run"); code != 2 {
			t.Errorf("resume: exit %d\n%s", code, out)
		}
	}
	t.Run("before any intent", func(t *testing.T) {
		g := three(t)
		if out, code := g.in("web", "land", g.run("web")); code != 0 {
			t.Fatalf("land by hand: %d\n%s", code, out)
		}
		ends(t, g, []string{"api", "docs"}, "it was made when the group had no landing intent")
		if in := g.state().Intents[0]; in.Member("web") != nil || len(in.Members) != 2 {
			t.Errorf("the intent names a member that was landed: %+v", in)
		}
	})
	t.Run("with the intent's own flags", func(t *testing.T) {
		// The group's own landing of web was refused, its receipt whole.
		g := three(t)
		before := g.heads()
		if out, code := g.hook("group:intent:recorded=sh:git -C ROOT/web checkout -q -b other", "group", "land", g.id); code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		git(t, g.dir("web"), "checkout", "-q", "main")
		if out, code := g.in("web", "land", g.run("web"), "--into", "main@"+before["web"]); code != 0 {
			t.Fatalf("land by hand: %d\n%s", code, out)
		}
		ends(t, g, []string{"api", "docs"}, "it was not made by a landing command of the group")
	})
	t.Run("after a landing command of the group that was killed", func(t *testing.T) {
		g, before := stopped(t)
		if out, code := g.in("web", "land", g.run("web"), "--into", "main@"+before["web"]); code != 0 {
			t.Fatalf("land by hand: %d\n%s", code, out)
		}
		ends(t, g, []string{"api", "docs"}, "could not be confirmed")
	})
	t.Run("into another branch", func(t *testing.T) {
		g, _ := stopped(t)
		git(t, g.dir("web"), "checkout", "-q", "-b", "feature/test")
		if out, code := g.in("web", "land", g.run("web")); code != 0 {
			t.Fatalf("land by hand: %d\n%s", code, out)
		}
		ends(t, g, []string{"api", "docs"}, "into feature/test", "intended: fast-forward into main")
	})
	t.Run("fast-forwarded by hand between the intent and the group's landing", func(t *testing.T) {
		// The group's own gogol land then finds the run in the branch and
		// writes the record inside its receipt: the record is the group's,
		// the move of the branch is not.
		g := three(t)
		before := g.heads()
		byHand := "sh:git -C ROOT/web merge -q --ff-only gogol/" + g.run("web")
		out, code := g.hook("group:intent:recorded="+byHand, "group", "land", g.id)
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingOutside, []string{"api", "docs"}, []string{"web"})
		l := g.state().LandingOf("web")
		if !l.Contained || l.HeadBefore != before["web"] || !strings.Contains(l.Why, "already held the run") {
			t.Errorf("web's landing %+v", l)
		}
		g.has(t, out+g.status(), "landed outside its intent", "already held the run")
	})
	t.Run("fast-forwarded by hand after the group's landing died before moving the branch", func(t *testing.T) {
		// The group's first gogol land of web took the run and was killed
		// before it moved the branch: it could have moved it, and nothing in
		// the repository says it did.
		g := three(t)
		before := g.heads()
		out, code := g.hook("land:before-fast-forward:web=kill", "group", "land", g.id)
		if code != 1 || g.heads()["web"] != before["web"] {
			t.Fatalf("exit %d, web moved: %v\n%s", code, g.heads()["web"] != before["web"], out)
		}
		git(t, g.dir("web"), "merge", "-q", "--ff-only", "gogol/"+g.run("web"))
		out, code = g.gogol("group", "land", g.id)
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingOutside, []string{"api", "docs"}, []string{"web"})
		l := g.state().LandingOf("web")
		if !l.Contained || l.HeadBefore != before["web"] || !strings.Contains(l.Why, "reflog does not show") {
			t.Errorf("web's landing %+v", l)
		}
	})
	t.Run("landed by gogol land by hand, killed before its record, after the group's landing died", func(t *testing.T) {
		// The group's gogol land of web died before it moved the branch;
		// gogol land run by hand then moved it and died before its record.
		// The reflog shows a landing of gogol, and not one of the group's.
		g := three(t)
		before := g.heads()
		if out, code := g.hook("land:before-fast-forward:web=kill", "group", "land", g.id); code != 1 || g.heads()["web"] != before["web"] {
			t.Fatalf("exit %d\n%s", code, out)
		}
		cmd := g.command(g.dir("web"), "land:before-record:=kill", "land", g.run("web"))
		cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "GOGOL_STATE_DIR=") })
		if out, code := g.exec(cmd); code != -1 || g.heads()["web"] == before["web"] || g.count("web", "run.landed") != 0 {
			t.Fatalf("gogol land by hand: exit %d, landed records %d\n%s", code, g.count("web", "run.landed"), out)
		}
		if log := git(t, g.dir("web"), "log", "-g", "-1", "--format=%gs", "refs/heads/main"); log != "gogol land "+g.run("web")+": Fast-forward" {
			t.Fatalf("reflog of a landing by hand: %q", log)
		}
		out, code := g.gogol("group", "land", g.id)
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingOutside, []string{"api", "docs"}, []string{"web"})
		if l := g.state().LandingOf("web"); !l.Contained || !strings.Contains(l.Why, "reflog does not show") {
			t.Errorf("web's landing %+v", l)
		}
	})
	t.Run("the member's journal changed before the group recorded its landing", func(t *testing.T) {
		// docs is landed, the group command dies before it records that,
		// and an earlier event of docs' journal is changed: the record
		// lies in the group's receipt and confirms nothing.
		g := three(t)
		if out, code := g.hook("group:op:exited:landing:docs=kill", "group", "land", g.id); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if g.count("docs", "run.landed") != 1 || g.state().LandingOf("docs") != nil {
			t.Fatal("docs is not landed and unrecorded")
		}
		if _, err := g.memberDB("docs").Exec(`UPDATE execution_events SET at = '2001-01-01T00:00:00Z' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, g.run("docs")); err != nil {
			t.Fatal(err)
		}
		out, code := g.gogol("group", "land", g.id)
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.landed(t, group.LandingOutside, []string{"api", "web"}, []string{"docs"})
		if l := g.state().LandingOf("docs"); !strings.Contains(l.Why, "does not verify") {
			t.Errorf("docs' landing %+v", l)
		}
		g.has(t, out, "landed outside its intent", "does not verify")
	})
	t.Run("with an override", func(t *testing.T) {
		g, _ := stopped(t)
		os.WriteFile(filepath.Join(g.runDir("web"), "out.txt"), []byte("other\n"), 0o644)
		if out, code := g.in("web", "land", g.run("web"), "--accept-changes", "--reason", "x"); code != 0 {
			t.Fatalf("land by hand: %d\n%s", code, out)
		}
		ends(t, g, []string{"api", "docs"}, "overrides: accept_changes")
	})
}
