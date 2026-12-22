//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/group"
)

const (
	needsFlag = `test -f ROOT/flag && echo made > out.txt`
	readsAPI  = `cat "$GOGOL_GROUP_DIR_API/out.txt" > web.txt`
	// poisonAPI writes into the task's snapshot of api, giving its top
	// the write bit back first.
	poisonAPI = `chmod u+w "$GOGOL_GROUP_DIR_API" && echo x > "$GOGOL_GROUP_DIR_API/poison.txt"`
)

// A failing first member leaves the others not started. Finished by hand,
// it is shown by status as not yet recorded, reconciled by the next group
// command before the dependent's launch, and the launch names that result.
// The group file as frozen at the start is used after it was edited.
func TestGroupFailedMemberReconciled(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask(needsFlag)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)},
		mem{id: "docs", deps: []string{"web"}, tasks: shTask("true")})
	out, code := g.start("")
	if code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	api := g.run("api")
	g.has(t, out, "): failed", "run "+api, "gogol group resume "+g.id)
	for _, m := range []string{"web", "docs"} {
		if !strings.Contains(g.section(m), "not started") {
			t.Errorf("%s:\n%s", m, g.section(m))
		}
	}
	if out, code := g.gogol("group", "land", g.id); code != 2 || !strings.Contains(out, "member api is not done") {
		t.Errorf("land of a failed group: %d\n%s", code, out)
	}
	// RESUME-ARGS reach the member's resume; without a flag it fails again.
	if out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build"); code != 1 || !strings.Contains(out, "gogol resume "+api) {
		t.Fatalf("resume through the group: %d\n%s", code, out)
	}

	g.write("flag", "")
	if out, code := g.in("api", "resume", api, "--retry", "build"); code != 0 {
		t.Fatalf("resume by hand: %d\n%s", code, out)
	}
	if s := g.section("api"); !strings.Contains(s, "succeeded (not yet recorded by the group") {
		t.Errorf("status after a resume by hand:\n%s", s)
	}
	if out, code := g.gogol("group", "journal", g.id); code != 1 || !strings.Contains(out, "member api: run "+api+" is past its latest recorded result") {
		t.Errorf("journal before the reconciliation: %d\n%s", code, out)
	}
	recorded := len(g.events())
	if g.status(); len(g.events()) != recorded {
		t.Error("status and journal recorded something")
	}

	g.write("grp/group.yaml", "version: v1\nname: other\nmembers:\n  - {id: api, dir: ../api, workflow: wf.yaml}\n")
	out, code = g.gogol("group", "resume", g.id)
	if code != 0 {
		t.Fatalf("resume: exit %d\n%s", code, out)
	}
	g.has(t, out, "): succeeded", "== web: gogol run", "== docs: gogol run")
	evs := g.events()
	if r, l := slices.Index(evs, group.EventResultReconciled+":api"), slices.Index(evs, group.EventOperationStarted+":web"); r < 0 || l < r {
		t.Errorf("api was not reconciled before web's launch:\n%s", strings.Join(evs, "\n"))
	}
	gr := g.state()
	res := gr.LatestResult("api")
	dep := gr.LatestLaunch("web").Deps
	if !res.Reconciled || res.Status != "succeeded" || res.Tree == "" || len(dep) != 1 || dep[0].RunID != api || dep[0].JournalHead != res.JournalHead || dep[0].Tree != res.Tree {
		t.Errorf("result %+v, web's launch against %+v", res, dep)
	}
	if fileText(t, filepath.Join(g.runDir("web"), "web.txt")) != "made\n" {
		t.Error("web did not read api's directory")
	}
	// Equal state records nothing.
	n := len(g.events())
	if _, code := g.gogol("group", "resume", g.id); code != 2 || len(g.events()) != n {
		t.Errorf("a command with nothing changed: exit %d, %d events, were %d", code, len(g.events()), n)
	}
	if out, code := g.gogol("group", "journal", g.id); code != 0 {
		t.Errorf("journal: %d\n%s", code, out)
	}
}

// marked is a group whose member web has a result marked dependency_changed:
// its task wrote into api's directory.
func marked(t *testing.T) *grp {
	t.Helper()
	g := newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")}, mem{id: "mid", tasks: shTask("test -f ROOT/flag")},
		mem{id: "web", deps: []string{"api"}, tasks: shTask(`if [ -f ROOT/poison ]; then ` + poisonAPI + `; fi; ` + readsAPI)})
	if out, code := g.start(""); code != 1 || len(g.launches("web")) != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	// Changed before the dependent starts: it is not launched.
	extra := filepath.Join(g.runDir("api"), "extra.txt")
	os.WriteFile(extra, []byte("x\n"), 0o644)
	g.write("flag", "")
	recorded := g.state().LatestResult("api").Tree
	out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build")
	if code != 2 || len(g.launches("web")) != 0 {
		t.Fatalf("a changed dependency: exit %d\n%s", code, out)
	}
	g.has(t, out, "member web is not started", "api changed since its run", "recorded "+recorded, "has tree ")
	os.Remove(extra)

	g.write("poison", "")
	out, code = g.gogol("group", "resume", g.id)
	if code != 1 {
		t.Fatalf("a dependency changed during the run: exit %d\n%s", code, out)
	}
	g.has(t, out, "): dependency_changed", "its snapshot of api changed", "gogol group resume "+g.id+" --new-run", "the changed one does not make the run usable again")
	if r := g.state().LatestResult("web"); r.Status != "succeeded" || !slices.Equal(r.Marks.ChangedDeps, []string{"api"}) {
		t.Fatalf("web's result %+v", r)
	}
	return g
}

func TestGroupDependencyChanged(t *testing.T) {
	t.Parallel()
	g := marked(t)
	if out, code := g.gogol("group", "land", g.id); code != 2 || !strings.Contains(out, "member web is not done") || len(g.state().Intents) != 0 {
		t.Errorf("land: %d\n%s", code, out)
	}
	// The snapshot put back and the member verified by hand: the mark
	// stays.
	g.unpoison("web", "api")
	os.Remove(filepath.Join(g.root, "poison"))
	web := g.run("web")
	g.in("web", "verify", web)
	out, code := g.gogol("group", "resume", g.id)
	if code != 2 || len(g.launches("web")) != 1 {
		t.Fatalf("resume of a marked run: exit %d\n%s", code, out)
	}
	g.has(t, out, "is marked dependency_changed (api)", "--new-run")
	if r := g.state().LatestResult("web"); !slices.Equal(r.Marks.ChangedDeps, []string{"api"}) {
		t.Errorf("the mark did not last: %+v", r)
	}
	if out, code := g.gogol("group", "land", g.id); code != 2 {
		t.Errorf("land after the tree was put back: %d\n%s", code, out)
	}
	// Only a new launch clears it.
	out, code = g.gogol("group", "resume", g.id, "--new-run")
	if code != 0 {
		t.Fatalf("--new-run: exit %d\n%s", code, out)
	}
	gr := g.state()
	if r := gr.LatestResult("web"); r.RunID == web || r.Marks.Any() || gr.LatestLaunch("web").Replaces != web {
		t.Errorf("new run %+v, launch %+v", r, gr.LatestLaunch("web"))
	}
	g.has(t, g.section("web"), "run "+web+", replaced", "replaces run "+web)
	if _, err := os.Stat(filepath.Join(g.stateOf(g.dir("web")), "worktrees", web)); err != nil {
		t.Errorf("the replaced run's worktree was touched: %v", err)
	}
}

// A group command killed right after it recorded the end of a member's
// run: the result, with the dependency the run changed, is recorded with
// that end, so the mark is there although the tree was put back before the
// next command.
func TestGroupDependencyChangedBeforeCrash(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")},
		mem{id: "web", deps: []string{"api"}, tasks: shTask(poisonAPI + "; " + readsAPI)})
	if out, code := g.start("group:op:ended:launch:web=kill"); code != -1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	gr := g.state()
	if op := gr.LatestLaunch("web"); !op.Ended() {
		t.Fatalf("web's launch has no recorded end: %+v", op)
	}
	if r := gr.LatestResult("web"); r == nil || !slices.Equal(r.Marks.ChangedDeps, []string{"api"}) {
		t.Fatalf("the end of web's run was recorded without its result: %+v", r)
	}
	g.unpoison("web", "api")
	out, code := g.gogol("group", "resume", g.id)
	if code != 2 || len(g.launches("web")) != 1 {
		t.Fatalf("resume: exit %d\n%s", code, out)
	}
	g.has(t, out, "is marked dependency_changed (api)", "--new-run")
	if out, code := g.gogol("group", "land", g.id); code != 2 || len(g.state().Intents) != 0 {
		t.Errorf("land: exit %d\n%s", code, out)
	}
}

// The same when the command is killed before it recorded the end: the next
// command records end and result together, and hashes the dependency then.
func TestGroupDependencyChangedSettled(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")},
		mem{id: "web", deps: []string{"api"}, tasks: shTask(poisonAPI + "; " + readsAPI)})
	if out, code := g.start("group:op:exited:launch:web=kill"); code != -1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if gr := g.state(); gr.LatestLaunch("web").Ended() || gr.LatestResult("web") != nil {
		t.Fatalf("recorded after the kill: %+v", gr.LatestLaunch("web"))
	}
	out, code := g.gogol("group", "resume", g.id)
	if code != 2 {
		t.Fatalf("resume: exit %d\n%s", code, out)
	}
	if r := g.state().LatestResult("web"); r == nil || !slices.Equal(r.Marks.ChangedDeps, []string{"api"}) {
		t.Fatalf("web's result %+v\n%s", r, out)
	}
}

func TestGroupDependencyWorktreeRemoved(t *testing.T) {
	t.Parallel()
	g := marked(t)
	git(t, g.dir("api"), "worktree", "remove", "--force", filepath.Join(g.stateOf(g.dir("api")), "worktrees", g.run("api")))
	out, code := g.gogol("group", "resume", g.id, "--new-run")
	if code != 2 || len(g.launches("web")) != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	g.has(t, out, "the tree of api", "cannot be checked")
}

// failingWeb is a group stopped at web, which depends on api and fails
// until ROOT/flag exists.
func failingWeb(t *testing.T) (g *grp, web string) {
	t.Helper()
	g = newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")}, mem{id: "web", deps: []string{"api"}, tasks: shTask(needsFlag)})
	if out, code := g.start(""); code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	return g, g.run("web")
}

func isOutside(t *testing.T, g *grp, want bool) {
	t.Helper()
	r := g.state().LatestResult("web")
	if r == nil || r.Marks.ContinuedOutside != want || r.Status != "succeeded" {
		t.Errorf("web's result %+v, want continued_outside=%v\n%s", r, want, g.status())
	}
}

// A member with dependencies is continued only by the group (rule 3).
func TestGroupContinuedOutside(t *testing.T) {
	t.Parallel()
	t.Run("resumed by hand", func(t *testing.T) {
		g, web := failingWeb(t)
		g.write("flag", "")
		if out, code := g.in("web", "resume", web, "--retry", "build"); code != 0 {
			t.Fatalf("%d\n%s", code, out)
		}
		out, code := g.gogol("group", "resume", g.id)
		if code != 2 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.has(t, out, "): continued_outside", "gogol group resume "+g.id+" --new-run")
		isOutside(t, g, true)
		g.has(t, g.status(), "Status:   continued_outside")
		if out, code := g.gogol("group", "land", g.id); code != 2 {
			t.Errorf("land: %d\n%s", code, out)
		}
		if out, code := g.gogol("group", "resume", g.id, "--new-run"); code != 0 {
			t.Fatalf("--new-run: %d\n%s", code, out)
		}
		isOutside(t, g, false)
	})
	t.Run("resumed through the group, verified by hand", func(t *testing.T) {
		g, web := failingWeb(t)
		g.write("flag", "")
		if out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build"); code != 0 {
			t.Fatalf("%d\n%s", code, out)
		}
		isOutside(t, g, false)
		before := g.state().LatestResult("web").JournalHead
		if out, code := g.in("web", "verify", web); code != 0 {
			t.Fatalf("verify: %d\n%s", code, out)
		}
		g.gogol("group", "resume", g.id)
		isOutside(t, g, false)
		if r := g.state().LatestResult("web"); !r.Reconciled || r.JournalHead == before {
			t.Errorf("the verified run was not reconciled: %+v", r)
		}
		if out, code := g.gogol("group", "land", g.id); code != 0 {
			t.Errorf("land after a verify by hand: %d\n%s", code, out)
		}
	})
	t.Run("resumed by hand before the group's child owned the run", func(t *testing.T) {
		g, web := failingWeb(t)
		g.write("flag", "")
		byHand := "sh:cd ROOT/web && " + hookedBinary(t) + " resume " + web + " --retry build"
		out, _ := g.hook("group:op:recorded:resume:web="+byHand, "group", "resume", g.id, "--", "--retry", "build")
		isOutside(t, g, true)
		g.has(t, out, "continued_outside")
	})
	t.Run("resumed by hand after the group's child ended", func(t *testing.T) {
		g, web := failingWeb(t)
		byHand := "sh:touch ROOT/flag && cd ROOT/web && " + hookedBinary(t) + " resume " + web + " --retry build"
		out, code := g.hook("group:op:exited:resume:web="+byHand, "group", "resume", g.id, "--", "--retry", "build")
		if code != 1 {
			t.Errorf("exit %d\n%s", code, out)
		}
		isOutside(t, g, true)
	})
	t.Run("member killed before its receipt's end", func(t *testing.T) {
		g := newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")}, mem{id: "web", deps: []string{"api"}, tasks: shTask("echo made > out.txt")})
		out, code := g.start("receipt:end:web=kill")
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		isOutside(t, g, true)
		gr := g.state()
		if op := gr.LatestLaunch("web"); op.ReceiptBegin == "" || op.ReceiptEnd != "" {
			t.Errorf("receipt of a killed member: %+v", op)
		}
		if op := gr.LatestLaunch("api"); op.ReceiptBegin == "" || op.ReceiptEnd == "" || op.ReceiptBegin == op.ReceiptEnd || op.ReceiptEnd != gr.LatestResult("api").JournalHead {
			t.Errorf("a whole receipt: %+v, result %+v", op, gr.LatestResult("api"))
		}
	})
	t.Run("group killed, member finished alone", func(t *testing.T) {
		g := newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")},
			mem{id: "web", deps: []string{"api"}, tasks: shTask("while [ ! -f ROOT/go ]; do sleep 0.05; done; echo made > out.txt")})
		if out, code := g.start("group:op:started:launch:web=kill"); code != -1 {
			t.Fatalf("the group command was not killed: %d\n%s", code, out)
		}
		web := g.launches("web")[0]
		// While the member lives, every changing command refuses and names it.
		for _, args := range [][]string{{"group", "resume", g.id}, {"group", "resume", g.id, "--new-run"}, {"group", "land", g.id}} {
			if out, code := g.gogol(args...); code != 2 || !strings.Contains(out, "run "+web) || !strings.Contains(out, "is still alive") {
				t.Errorf("%v while the member runs: %d\n%s", args, code, out)
			}
		}
		g.has(t, g.section("web"), web, "is alive")
		g.write("go", "")
		out, code := g.waitFree("group", "resume", g.id)
		if code != 2 || !strings.Contains(out, "every member of group") {
			t.Fatalf("after the member ended: %d\n%s", code, out)
		}
		isOutside(t, g, false)
		if l := g.launches("web"); len(l) != 1 {
			t.Errorf("launches of web: %v", l)
		}
		g.has(t, g.status(), "Status:   succeeded")
	})
}

// A decision passed through group resume reaches the member's run, and the
// next member starts.
func TestGroupNeedsHuman(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	web, _, _, _ := reviewProject(t, false)
	if real, err := filepath.EvalSymlinks(web); err == nil {
		web = real
	}
	git(t, web, "init", "-q", "-b", "main")
	git(t, web, "config", "user.email", "t@example.com")
	git(t, web, "config", "user.name", "t")
	os.WriteFile(filepath.Join(web, "a.go"), []byte("package a\n"), 0o644)
	git(t, web, "add", "-A")
	git(t, web, "commit", "-q", "-m", "init")
	setenv(t, "REVIEW_REPLY", `{\"verdict\":\"human\",\"reason\":\"unsure\"}`)
	g := newGroup(t, mem{id: "api", tasks: shTask("true")}, mem{id: "docs", tasks: shTask("true")})
	g.write("grp/group.yaml", "version: v1\nname: test\nmembers:\n  - {id: api, dir: ../api, workflow: wf.yaml}\n"+
		"  - {id: web, dir: "+web+", workflow: wf.yaml, depends_on: [api]}\n  - {id: docs, dir: ../docs, workflow: wf.yaml, depends_on: [web]}\n")
	out, code := g.start("")
	if code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	g.has(t, out, "): needs_human", "gogol group resume "+g.id+" -- --approve <task>")
	if len(g.launches("docs")) != 0 {
		t.Error("docs was started")
	}
	out, code = g.gogol("group", "resume", g.id, "--", "--approve", "implement")
	if code != 0 {
		t.Fatalf("approval through the group: exit %d\n%s", code, out)
	}
	g.has(t, out, "== docs: gogol run", "): succeeded")
	if r := g.state().LatestResult("web"); r.Status != "succeeded" || r.Marks.Any() {
		t.Errorf("web's result %+v", r)
	}
}

// The group journal against changes of its own events and of its members'
// journals; a member whose state is gone.
func TestGroupJournalDetects(t *testing.T) {
	t.Parallel()
	two := func(t *testing.T) *grp {
		g := newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")}, mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)})
		g.mustStart()
		return g
	}
	t.Run("member journal cut", func(t *testing.T) {
		g := two(t)
		recorded := g.state().LatestResult("api").JournalHead
		g.cutJournal("api")
		if out, code := g.gogol("group", "journal", g.id); code != 1 || !strings.Contains(out, "member api") || !strings.Contains(out, "does not hold the recorded head "+recorded) {
			t.Errorf("journal: %d\n%s", code, out)
		}
		// Landing: the result is marked, nothing is checked or landed.
		out, code := g.gogol("group", "land", g.id)
		gr := g.state()
		if code != 2 || !gr.LatestResult("api").Marks.JournalMismatch || len(gr.Intents) != 0 ||
			slices.ContainsFunc(gr.Operations, func(o group.Operation) bool { return o.Kind == group.KindLanding }) {
			t.Fatalf("land: %d\n%s", code, out)
		}
		g.has(t, out, recorded, "journal_mismatch")
		if out, code := g.gogol("group", "resume", g.id); code != 2 || !strings.Contains(out, "--new-run") {
			t.Errorf("resume of a mismatched run: %d\n%s", code, out)
		}
	})
	t.Run("an earlier event changed, the stored head as it was", func(t *testing.T) {
		// Status, head, branch tip and tree all equal the recorded result.
		g := newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")}, mem{id: "mid", tasks: shTask("test -f ROOT/flag")},
			mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)})
		if out, code := g.start(""); code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		before := g.state().LatestResult("api")
		if _, err := g.memberDB("api").Exec(`UPDATE execution_events SET at = '2001-01-01T00:00:00Z' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, g.run("api")); err != nil {
			t.Fatal(err)
		}
		if st := stateOfMember(t, g, "api"); st != before.JournalHead {
			t.Fatalf("the stored head changed: %s, was %s", st, before.JournalHead)
		}
		g.write("flag", "")
		out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build")
		r := g.state().LatestResult("api")
		if !r.Marks.JournalMismatch || r.JournalHead != before.JournalHead || len(g.launches("web")) != 0 {
			t.Fatalf("resume: exit %d, api's result %+v\n%s", code, r, out)
		}
		g.has(t, out, "journal_mismatch")
		// Recorded once: the next command adds no result.
		n := len(g.state().Results)
		g.gogol("group", "resume", g.id)
		if len(g.state().Results) != n {
			t.Errorf("the mismatch was recorded again: %d results, were %d", len(g.state().Results), n)
		}
		if out, code := g.gogol("group", "land", g.id); code != 2 || len(g.state().Intents) != 0 {
			t.Errorf("land: exit %d\n%s", code, out)
		}
	})
	t.Run("a dependency's journal changed while the next member ran", func(t *testing.T) {
		// api -> web -> docs in one command: api's journal is changed after
		// web ended and before docs is started. api's directory is as it
		// was, so only reading its journal again can tell.
		g := newGroup(t, mem{id: "api", tasks: shTask("echo made > out.txt")}, mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)},
			mem{id: "docs", deps: []string{"web"}, tasks: shTask("echo made > out.txt")})
		cmd := g.command(g.wd, "group:op:ended:launch:web=sh:touch ROOT/reached;group:op:ended:launch:web=wait:ROOT/go", "group", "run", "group.yaml")
		out := g.capture(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(g.root, "reached"))
		list, _ := g.gogol("group", "list")
		g.id = groupIDRe.FindString(list)
		if _, err := g.memberDB("api").Exec(`UPDATE execution_events SET at = '2001-01-01T00:00:00Z' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, g.run("api")); err != nil {
			t.Fatal(err)
		}
		g.write("go", "")
		_ = cmd.Wait()
		if code := cmd.ProcessState.ExitCode(); code == 0 || len(g.launches("docs")) != 0 {
			t.Fatalf("exit %d, launches of docs: %v\n%s", code, g.launches("docs"), out())
		}
		if r := g.state().LatestResult("api"); !r.Marks.JournalMismatch {
			t.Errorf("api's result %+v\n%s", r, out())
		}
		g.has(t, out(), "journal_mismatch")
	})
	t.Run("member journal grew", func(t *testing.T) {
		g := two(t)
		if out, code := g.in("api", "verify", g.run("api")); code != 0 {
			t.Fatalf("verify: %d\n%s", code, out)
		}
		if out, code := g.gogol("group", "land", g.id); code != 0 {
			t.Fatalf("land: %d\n%s", code, out)
		}
		if rs := g.state().Results; !slices.ContainsFunc(rs, func(r group.Result) bool { return r.Member == "api" && r.Reconciled && !r.Marks.Any() }) {
			t.Errorf("no reconciled result of api: %+v", rs)
		}
	})
	t.Run("group event changed, member state gone", func(t *testing.T) {
		g := two(t)
		looked := g.stateOf(g.dir("web"))
		os.RemoveAll(looked)
		if out, code := g.gogol("group", "journal", g.id); code != 2 || !strings.Contains(out, "member web") || !strings.Contains(out, "cannot be checked") {
			t.Errorf("journal with a member's state gone: %d\n%s", code, out)
		}
		g.has(t, g.section("web"), "unknown", looked)
		g.has(t, g.section("api"), "succeeded")
		s := g.store()
		s.Close()
		db := g.memberDB("grp")
		if _, err := db.Exec(`UPDATE group_events SET payload = replace(payload, 'succeeded', 'failed') WHERE type = ?`, group.EventResultRecorded); err != nil {
			t.Fatal(err)
		}
		if out, code := g.gogol("group", "journal", g.id); code != 1 || !strings.Contains(out, "broken at") {
			t.Errorf("journal with a changed event: %d\n%s", code, out)
		}
	})
}

// waiting is a group whose only member waits for ROOT/go after touching
// ROOT/started; body is what its task does before.
func waiting(t *testing.T, body string) *grp {
	t.Helper()
	return newGroup(t, mem{id: "api", tasks: shTask(body + `echo $$ > ROOT/pid; touch ROOT/started; while [ ! -f ROOT/go ]; do sleep 0.05; done`)})
}

func TestGroupOneCommandAtATime(t *testing.T) {
	t.Parallel()
	g := waiting(t, "")
	cmd := g.command(g.wd, "", "group", "run", "group.yaml")
	g.capture(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(g.root, "started"))
	list, _ := g.gogol("group", "list")
	g.id = groupIDRe.FindString(list)
	for _, c := range []string{"resume", "land"} {
		if out, code := g.gogol("group", c, g.id); code != 2 || !strings.Contains(out, "group "+g.id+" is in use by another group command") {
			t.Errorf("%s during group run: %d\n%s", c, code, out)
		}
	}
	if out, code := g.gogol("group", "status", g.id); code != 0 || !strings.Contains(out, "is alive") {
		t.Errorf("status during group run: %d\n%s", code, out)
	}
	g.write("go", "")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("group run: %v", err)
	}
}

// One interrupt cancels the member's run, as it does for gogol run, and the
// group records the run's status; a second quits the member at once.
func TestGroupForwardsSignals(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T, g *grp) (func() string, func() int) {
		cmd := g.command(g.wd, "", "group", "run", "group.yaml")
		// A process group of its own: the signals of the test reach only it.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		out := g.capture(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(g.root, "started"))
		list, _ := g.gogol("group", "list")
		g.id = groupIDRe.FindString(list)
		return out, func() int {
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			_ = cmd.Process.Signal(syscall.SIGINT)
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				cmd.Process.Kill()
				t.Fatal("the group command did not end")
			}
			return cmd.ProcessState.ExitCode()
		}
	}
	t.Run("one interrupt", func(t *testing.T) {
		g := waiting(t, "")
		out, interrupt := start(t, g)
		if code := interrupt(); code != 1 {
			t.Errorf("exit %d\n%s", code, out())
		}
		g.has(t, out(), "): cancelled")
		if r := g.state().LatestResult("api"); r == nil || r.Status != "cancelled" {
			t.Errorf("result %+v", r)
		}
		if st, _ := g.in("api", "status", g.run("api")); !strings.Contains(st, "cancelled") {
			t.Errorf("the member's run:\n%s", st)
		}
	})
	t.Run("second interrupt", func(t *testing.T) {
		// The task ignores SIGTERM: one interrupt would wait out the grace
		// period of 30s; the second ends the member at once.
		g := waiting(t, `trap "" TERM; `)
		g.write("api/wf.yaml", fileText(t, filepath.Join(g.dir("api"), "wf.yaml"))+"    kill_grace: 30s\n")
		git(t, g.dir("api"), "commit", "-qam", "grace")
		cmd := g.command(g.wd, "", "group", "run", "group.yaml")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		out := g.capture(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(g.root, "started"))
		t.Cleanup(func() {
			if pid := strings.TrimSpace(fileText(t, filepath.Join(g.root, "pid"))); pid != "" {
				_ = exec_kill(pid)
			}
		})
		began := time.Now()
		_ = cmd.Process.Signal(syscall.SIGINT)
		time.Sleep(500 * time.Millisecond)
		_ = cmd.Process.Signal(syscall.SIGINT)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			cmd.Process.Kill()
			t.Fatalf("the member did not quit at the second interrupt\n%s", out())
		}
		if took := time.Since(began); took > 15*time.Second {
			t.Errorf("took %s: the grace period was waited out", took)
		}
		if code := cmd.ProcessState.ExitCode(); code != 1 {
			t.Errorf("exit %d\n%s", code, out())
		}
		list, _ := g.gogol("group", "list")
		g.id = groupIDRe.FindString(list)
		if r := g.state().LatestResult("api"); r == nil || r.Status == "succeeded" || r.Status == "running" {
			t.Errorf("result %+v", r)
		}
	})
}

// stateOfMember is the journal head stored for the member's run.
func stateOfMember(t *testing.T, g *grp, member string) string {
	t.Helper()
	var head string
	if err := g.memberDB(member).QueryRow(`SELECT hash FROM execution_events WHERE seq = (SELECT MAX(seq) FROM execution_events WHERE run_id = ?)`, g.run(member)).Scan(&head); err != nil {
		t.Fatal(err)
	}
	return head
}
