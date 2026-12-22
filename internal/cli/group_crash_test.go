//go:build unix

package cli_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
)

const makes = "echo made > out.txt"

func twoMembers(t *testing.T) *grp {
	t.Helper()
	return newGroup(t, mem{id: "api", tasks: shTask(makes)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)})
}

// A group command killed around the start of a member: the next command
// starts no second run while the launch may still create its run, adopts a
// run that exists, and records a launch that made none.
func TestGroupLaunchCrashes(t *testing.T) {
	t.Parallel()
	t.Run("killed after the launch was recorded", func(t *testing.T) {
		g := twoMembers(t)
		if out, code := g.start("group:op:recorded:launch:api=kill"); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		first := g.launches("api")
		if len(first) != 1 || !strings.Contains(g.status(), first[0]) {
			t.Fatalf("the reserved run id is not on record: %v\n%s", first, g.status())
		}
		out, code := g.gogol("group", "resume", g.id)
		if code != 0 {
			t.Fatalf("resume: exit %d\n%s", code, out)
		}
		gr := g.state()
		if l := g.launches("api"); len(l) != 2 || l[0] != first[0] || l[1] == l[0] || gr.Operations[0].Outcome != group.OutcomeLaunchFailed || gr.Run("api") != l[1] {
			t.Errorf("launches %v, first %+v", l, gr.Operations[0])
		}
		if list, _ := g.in("api", "list"); strings.Contains(list, first[0]) {
			t.Errorf("the failed launch made a run:\n%s", list)
		}
	})
	t.Run("member killed before its run existed", func(t *testing.T) {
		g := twoMembers(t)
		g.write("wait.sh", "echo $PPID > "+g.root+"/childpid\nwhile [ ! -f "+g.root+"/go ]; do sleep 0.05; done\n")
		if out, code := g.start("group:op:started:launch:api=kill;run:before-create:api=sh:. ROOT/wait.sh"); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		waitFile(t, filepath.Join(g.root, "childpid"))
		id := g.launches("api")[0]
		// The member has made its worktree and not yet its run: no second
		// run is started.
		out, code := g.gogol("group", "resume", g.id)
		if code != 2 || len(g.launches("api")) != 1 {
			t.Fatalf("resume while the member starts: exit %d\n%s", code, out)
		}
		g.has(t, out, "run "+id, "is still alive", "nothing was started")
		g.has(t, g.section("api"), id, "is alive")

		if err := exec_kill(strings.TrimSpace(fileText(t, filepath.Join(g.root, "childpid")))); err != nil {
			t.Fatal(err)
		}
		g.write("go", "")
		out, code = g.waitFree("group", "resume", g.id)
		if code != 0 {
			t.Fatalf("resume after the member was killed: exit %d\n%s", code, out)
		}
		gr := g.state()
		op := gr.Operations[0]
		if op.Outcome != group.OutcomeLaunchFailed || !strings.Contains(op.Leftover, "branch gogol/"+id) || !strings.Contains(op.Leftover, "worktree ") {
			t.Errorf("the failed launch: %+v", op)
		}
		if l := g.launches("api"); len(l) != 2 || l[1] == id {
			t.Errorf("launches %v", l)
		}
		g.has(t, g.section("api"), "launch 1: run "+id+", launch failed", "left behind: branch gogol/"+id, "git -C "+g.dir("api")+" worktree remove --force")
		// gogol removes nothing of it.
		if !hasBranch(t, g.dir("api"), "gogol/"+id) {
			t.Error("the leftover branch was removed")
		}
	})
	t.Run("killed after the run existed", func(t *testing.T) {
		g := twoMembers(t)
		if out, code := g.start("group:op:exited:launch:api=kill"); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if gr := g.state(); len(gr.Results) != 0 || gr.Operations[0].Ended() {
			t.Fatalf("recorded after the kill: %+v", gr.Operations[0])
		}
		out, code := g.gogol("group", "resume", g.id)
		if code != 0 {
			t.Fatalf("resume: exit %d\n%s", code, out)
		}
		g.has(t, out, "is adopted", "== web: gogol run")
		gr := g.state()
		if l := g.launches("api"); len(l) != 1 || gr.LatestResult("api") == nil || gr.LatestResult("api").Status != "succeeded" || gr.LatestLaunch("web").Deps[0].RunID != l[0] {
			t.Errorf("launches %v, result %+v", l, gr.LatestResult("api"))
		}
		if list, _ := g.in("api", "list"); strings.Count(list, "succeeded") != 1 {
			t.Errorf("runs of api:\n%s", list)
		}
	})
	t.Run("a task's background process does not keep the operation alive", func(t *testing.T) {
		if _, err := exec.LookPath("perl"); err != nil {
			t.Skip("perl is not installed")
		}
		g := newGroup(t, mem{id: "api", tasks: shTask(`perl -e "use POSIX; POSIX::setsid(); open(F, q(>), q(ROOT/bgready)); close(F); exec q(sleep), q(60)" >/dev/null 2>&1 & echo $! > ROOT/bgpid; ` +
			`while [ ! -f ROOT/bgready ]; do sleep 0.05; done; ` + makes)})
		if out, code := g.start("group:op:exited:launch:api=kill"); code != -1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		pid := strings.TrimSpace(fileText(t, filepath.Join(g.root, "bgpid")))
		t.Cleanup(func() { _ = exec_kill(pid) })
		if err := exec.Command("kill", "-0", pid).Run(); err != nil {
			t.Fatalf("the background process is gone: %v", err)
		}
		if out, code := g.gogol("group", "resume", g.id); strings.Contains(out, "is still alive") || !strings.Contains(out, "is adopted") || code != 2 {
			t.Errorf("resume with the background process alive: exit %d\n%s", code, out)
		}
		g.has(t, g.status(), "Status:   succeeded")
	})
	t.Run("member dirty after the start checks", func(t *testing.T) {
		g := newGroup(t, mem{id: "api", tasks: shTask("echo changed > ROOT/web/a.txt")}, mem{id: "web", deps: []string{"api"}, tasks: shTask(makes)})
		out, code := g.start("")
		if code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.has(t, out, "): launch_failed", "no run was created", "gogol group resume "+g.id)
		gr := g.state()
		if op := gr.LatestLaunch("web"); op.Outcome != group.OutcomeLaunchFailed || op.ExitCode == nil || *op.ExitCode == 0 || gr.Status != group.StatusLaunchFailed {
			t.Errorf("web's launch %+v, group %s", op, gr.Status)
		}
		g.has(t, g.section("web"), "launch failed")
		if out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build"); code != 2 || len(g.launches("web")) != 1 {
			t.Errorf("RESUME-ARGS for a member with no run: exit %d\n%s", code, out)
		}
		git(t, g.dir("web"), "checkout", "-q", "a.txt")
		if out, code := g.gogol("group", "resume", g.id); code != 0 || len(g.launches("web")) != 2 {
			t.Errorf("resume after a failed launch: exit %d\n%s", code, out)
		}
	})
}

// No run of a group is resumed or replaced under an open landing intent;
// after the intent was abandoned a member that is not done is acted on as
// usual, and a run whose upstream was replaced is only replaced.
func TestGroupResumeUnderIntent(t *testing.T) {
	t.Parallel()
	g := twoMembers(t)
	g.mustStart()
	if out, code := g.hook("group:intent:recorded=kill", "group", "land", g.id, "--squash", "--no-sandbox"); code != -1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if in := g.state().OpenIntent(); in == nil || in.Mode != "squash" || in.AnyStarted() {
		t.Fatalf("intent %+v", in)
	}
	ops := len(g.state().Operations)
	for _, args := range [][]string{{"group", "resume", g.id}, {"group", "resume", g.id, "--new-run"}} {
		out, code := g.gogol(args...)
		if code != 2 || len(g.state().Operations) != ops {
			t.Errorf("%v under an open intent: exit %d\n%s", args, code, out)
		}
		g.has(t, out, "open landing intent", "gogol group land "+g.id+" --squash --no-sandbox", "by hand")
	}

	// The intent is abandoned by a landing that then refuses: api's
	// journal no longer continues the recorded one.
	g.cutJournal("api")
	out, code := g.gogol("group", "land", g.id, "--merge", "--no-sandbox")
	gr := g.state()
	if code != 2 || gr.Intents[0].State != group.IntentAbandoned || !gr.LatestResult("api").Marks.JournalMismatch {
		t.Fatalf("land: exit %d\n%s", code, out)
	}
	g.has(t, out, "abandoned", "member api is not done")
	api, web := g.run("api"), g.run("web")
	if out, code := g.gogol("group", "resume", g.id); code != 2 || !strings.Contains(out, "--new-run") || !strings.Contains(out, "journal_mismatch") {
		t.Errorf("resume of a marked run: exit %d\n%s", code, out)
	}
	out, code = g.gogol("group", "resume", g.id, "--new-run")
	if code != 1 || g.run("api") == api {
		t.Fatalf("--new-run for api: exit %d\n%s", code, out)
	}
	// web succeeded against api's earlier run: it is not done.
	g.has(t, out, "used an earlier result of api", "gogol group resume "+g.id+" --new-run")
	g.has(t, g.section("web"), "an earlier result of api")
	g.has(t, g.section("api"), "run "+api+", replaced")
	ops = len(g.state().Operations)
	if out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build"); code != 2 || len(g.state().Operations) != ops || !strings.Contains(out, "--new-run") {
		t.Errorf("resume of a run whose upstream was replaced: exit %d\n%s", code, out)
	}
	if out, code := g.gogol("group", "land", g.id); code != 2 || !strings.Contains(out, "member web is not done") {
		t.Errorf("land: exit %d\n%s", code, out)
	}
	if out, code := g.gogol("group", "resume", g.id, "--new-run"); code != 0 || g.run("web") == web {
		t.Fatalf("--new-run for web: exit %d\n%s", code, out)
	}
	if out, code := g.gogol("group", "land", g.id, "--merge", "--no-sandbox"); code != 0 {
		t.Fatalf("land: exit %d\n%s", code, out)
	}
	gr = g.state()
	if len(gr.Intents) != 2 || gr.Intents[1].Mode != "merge" || gr.Intents[1].State != group.IntentClosed || gr.Landing != group.LandingLanded {
		t.Errorf("intents %+v, landing %s", gr.Intents, gr.Landing)
	}
}

// --new-run after a failed run, after a failed launch, and again after a
// --new-run that was killed before its run existed: every earlier id stays
// on record.
func TestGroupNewRunChain(t *testing.T) {
	t.Parallel()
	g, first := failingWeb(t)
	if out, code := g.gogol("group", "resume", g.id, "--new-run"); code != 1 || g.run("web") == first {
		t.Fatalf("--new-run after a failed run: exit %d\n%s", code, out)
	}
	second := g.run("web")
	if out, code := g.hook("group:op:recorded:launch:web=kill", "group", "resume", g.id, "--new-run"); code != -1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	third := g.run("web")
	g.write("flag", "")
	out, code := g.gogol("group", "resume", g.id, "--new-run")
	if code != 0 {
		t.Fatalf("--new-run after a failed launch: exit %d\n%s", code, out)
	}
	gr := g.state()
	l := g.launches("web")
	if len(l) != 4 || l[0] != first || l[1] != second || l[2] != third || third == second || l[3] == third {
		t.Fatalf("launches %v", l)
	}
	var web []group.Operation
	for _, op := range gr.Operations {
		if op.Member == "web" && op.Kind == group.KindLaunch {
			web = append(web, op)
		}
	}
	// The killed launch made no run: the fourth replaces the run the third
	// was to replace.
	if web[1].Replaces != first || web[2].Replaces != second || web[2].Outcome != group.OutcomeLaunchFailed || web[3].Replaces != second {
		t.Errorf("replaced runs: %q %q %q, third launch %q", web[1].Replaces, web[2].Replaces, web[3].Replaces, web[2].Outcome)
	}
	sec := g.section("web")
	g.has(t, sec, "launch 1: run "+first+", replaced", "launch 2: run "+second+", replaced", "launch 3: run "+third+", launch failed", "launch 4: run "+l[3])
	if list, _ := g.in("web", "list"); strings.Contains(list, third) || !strings.Contains(list, first) || !strings.Contains(list, second) {
		t.Errorf("runs of web:\n%s", list)
	}
}
