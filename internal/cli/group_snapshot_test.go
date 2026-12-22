//go:build unix

package cli_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/guard"
)

// Dependency snapshots: what a dependent member is given of the members it
// depends on, how it is checked, and what is left when one is not made.

const (
	// apiFiles makes, in api's run directory, a file, an executable
	// script, an untracked .gitignore and a file it ignores.
	apiFiles = `echo made > out.txt; printf "#!/bin/sh\n" > run.sh; chmod 755 run.sh; printf "bin/\n" > .gitignore; mkdir -p bin; echo i > bin/ignored`
	// seesAPI records where a task of web finds api and whether it can
	// write there.
	seesAPI = `echo "$GOGOL_GROUP_DIR_API" > dir.txt; cat "$GOGOL_GROUP_DIR_API/out.txt" > web.txt; if (echo x > "$GOGOL_GROUP_DIR_API/new.txt") 2>/dev/null; then touch wrote; fi`
	// apiRunFile is api's out.txt in its run directory, for a hook or a
	// task of another member.
	apiRunFile = `ROOT/xdg/gogol/api-*/worktrees/*/out.txt`
)

func TestGroupSnapshotHoldsTheRecordedTree(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask(apiFiles)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(seesAPI)})
	g.mustStart()
	snap := g.snapshot("web", "api")
	tree := guard.DepTree(snap)
	if !strings.HasPrefix(snap, filepath.Join(g.stateOf(g.dir("web")), "group-deps", g.id, g.run("web"))+string(filepath.Separator)) {
		t.Errorf("the snapshot is not in web's state directory: %s", snap)
	}
	if got := strings.TrimSpace(fileText(t, filepath.Join(g.runDir("web"), "dir.txt"))); got != tree {
		t.Errorf("web sees api at %s, want %s", got, tree)
	}
	if exists(filepath.Join(g.runDir("web"), "wrote")) || exists(filepath.Join(tree, "new.txt")) {
		t.Error("a task of web wrote into its snapshot of api")
	}
	// The files the evidence anchor hashes, without .git and what is
	// ignored, and nothing writable.
	for _, p := range []string{"out.txt", "run.sh", ".gitignore", "wf.yaml"} {
		if !exists(filepath.Join(tree, p)) {
			t.Errorf("the snapshot lacks %s", p)
		}
	}
	for _, p := range []string{"bin", ".git"} {
		if _, err := os.Lstat(filepath.Join(tree, p)); err == nil {
			t.Errorf("the snapshot holds %s", p)
		}
	}
	if fi, err := os.Stat(filepath.Join(tree, "run.sh")); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("run.sh: %v %v", fi.Mode(), err)
	}
	filepath.WalkDir(snap, func(p string, d fs.DirEntry, err error) error {
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&fs.ModeSymlink == 0 && fi.Mode().Perm()&0o222 != 0 {
			t.Errorf("%s is writable: %v", p, fi.Mode())
		}
		return nil
	})
	if err := guard.VerifyDepSnapshot(snap, g.state().LatestResult("api").Tree); err != nil {
		t.Error(err)
	}
	// The launch records it, and status shows it.
	if d := g.state().LatestLaunch("web").Deps; len(d) != 1 || d[0].Snapshot != snap || d[0].Dir != g.runDir("api") {
		t.Errorf("recorded %+v", d)
	}
	g.has(t, g.section("web"), "run against api: run "+g.run("api"), "snapshot "+snap)
	if out, code := g.gogol("group", "journal", g.id); code != 0 {
		t.Errorf("journal: %d\n%s", code, out)
	}
	// Each member's landing requires its snapshots.
	out, code := g.gogol("group", "land", g.id)
	if code != 0 {
		t.Fatalf("land: exit %d\n%s", code, out)
	}
	g.has(t, out, "--require-snapshot "+snap+"="+g.state().LatestResult("api").Tree)
	// Later work on api's worktree does not change what web was given.
	os.WriteFile(filepath.Join(g.runDir("api"), "out.txt"), []byte("later\n"), 0o644)
	if fileText(t, filepath.Join(tree, "out.txt")) != "made\n" {
		t.Error("the snapshot follows api's worktree")
	}
}

func TestGroupSnapshotOfAnEmptyDependency(t *testing.T) {
	t.Parallel()
	// api's run directory lists no file: its only file is ignored.
	g := newGroup(t, mem{id: "api", tasks: shTask(`x=$(git rev-parse --git-path info/exclude) && mkdir -p "$(dirname "$x")" && echo "*" >> "$x" && git rm -q --cached wf.yaml a.txt`)},
		mem{id: "web", deps: []string{"api"}, tasks: shTask(`ls -A "$GOGOL_GROUP_DIR_API" > ls.txt`)})
	g.mustStart()
	if got := fileText(t, filepath.Join(g.runDir("web"), "ls.txt")); got != "" {
		t.Errorf("web sees %q", got)
	}
}

func TestGroupSnapshotLinks(t *testing.T) {
	t.Parallel()
	t.Run("inside the tree", func(t *testing.T) {
		g := newGroup(t, mem{id: "api", tasks: shTask(`mkdir -p releases/v2 && echo a > releases/v2/app.yaml && ln -s releases/v2 current`)},
			mem{id: "web", deps: []string{"api"}, tasks: shTask(`cat "$GOGOL_GROUP_DIR_API/current/app.yaml" > app.txt`)})
		g.mustStart()
		if l, err := os.Readlink(filepath.Join(guard.DepTree(g.snapshot("web", "api")), "current")); err != nil || l != "releases/v2" {
			t.Errorf("link %q %v", l, err)
		}
		if fileText(t, filepath.Join(g.runDir("web"), "app.txt")) != "a\n" {
			t.Error("web did not read through the link")
		}
	})
	for _, c := range []struct{ name, links, want string }{
		{"absolute", `ln -s /tmp/config.yaml config.yaml`, `config.yaml: link to "/tmp/config.yaml": an absolute target`},
		{"leaves the tree", `ln -s ../shared shared`, "shared: "},
		{"through a linked directory", `ln -s . d && ln -s d/.. up`, "up: "},
		{"to an ignored file", `mkdir -p dist && echo a > dist/app && echo dist/ > .gitignore && ln -s dist/app build`, "build: "},
		{"a line break in a name", `printf a > "$(printf ''a\nb'')"`, `"a\nb": a line break or NUL in the path`},
		{"a line break in a link target", `ln -s "$(printf ''out.txt\nx'')" l`, `l: link to "out.txt\nx": a line break or NUL in its target`},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGroup(t, mem{id: "api", tasks: shTask(makes + "; " + c.links)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)})
			out, code := g.start("")
			if code != 2 || len(g.launches("web")) != 0 {
				t.Fatalf("exit %d, launches %v\n%s", code, g.launches("web"), out)
			}
			g.has(t, out, "member web is not started", "api (run "+g.run("api")+") cannot be given to it as a snapshot", c.want)
		})
	}
}

// A snapshot that cannot be made, or does not verify once made, starts no
// process: the launch is recorded as failed, with the snapshot left.
func TestGroupSnapshotNotMade(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, point, script, want string }{
		{"a file changed during the copy", "group:op:recorded:launch:web", "for f in " + apiRunFile + "; do echo changed > \"$f\"; done\n", "out.txt: "},
		{"damaged before the start", "group:snapshot:written:web", "for d in ROOT/xdg/gogol/web-*/group-deps/*/*/api/tree; do chmod u+w \"$d\"; touch \"$d/x\"; done\n",
			"x: a file the manifest does not hold"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGroup(t, mem{id: "api", tasks: shTask(makes)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)})
			g.write("hook.sh", strings.ReplaceAll(c.script, "ROOT", g.root))
			out, code := g.start(c.point + "=sh:. " + filepath.Join(g.root, "hook.sh"))
			if code != 1 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			gr := g.state()
			op := gr.LatestLaunch("web")
			if gr.Status != group.StatusLaunchFailed || op.Outcome != group.OutcomeLaunchFailed || !strings.Contains(op.Leftover, "snapshots ") || !strings.Contains(op.Leftover, c.want) {
				t.Fatalf("group %s, launch %+v\n%s", gr.Status, op, out)
			}
			g.has(t, out, "member web: the snapshot of api", c.want, "its run was not started")
			if list, _ := g.in("web", "list"); strings.Contains(list, op.RunID) {
				t.Errorf("a run was started:\n%s", list)
			}
			g.has(t, g.section("web"), "launch failed", "left behind: snapshots ", "chmod -R -- u+w ", "rm -rf -- ")
		})
	}
}

// With several dependencies, every snapshot is verified after the last was
// made: a change to the first while the others were copied starts nothing.
func TestGroupSnapshotsAllVerifiedBeforeTheStart(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask(makes)}, mem{id: "lib", tasks: shTask(makes)},
		mem{id: "web", deps: []string{"api", "lib"}, tasks: shTask(readsAPI)})
	g.write("hook.sh", strings.ReplaceAll("for d in ROOT/xdg/gogol/web-*/group-deps/*/*/api/tree; do chmod u+w \"$d\"; touch \"$d/x\"; done\n", "ROOT", g.root))
	out, code := g.start("group:snapshots:written:web=sh:. " + filepath.Join(g.root, "hook.sh"))
	if code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	op := g.state().LatestLaunch("web")
	if op.Outcome != group.OutcomeLaunchFailed || !strings.Contains(op.Leftover, "the snapshot of api") || !strings.Contains(op.Leftover, "x: a file the manifest does not hold") {
		t.Fatalf("launch %+v\n%s", op, out)
	}
	if list, _ := g.in("web", "list"); strings.Contains(list, op.RunID) {
		t.Errorf("a run was started:\n%s", list)
	}
}

// A group command killed while a launch's snapshots were made: the next
// command records the launch as failed, names what was left, and gives no
// task the snapshot.
func TestGroupSnapshotCrash(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, hook, leftover string }{
		{"before the manifest", "group:op:recorded:launch:web=kill", ""},
		{"after the manifest", "group:snapshot:written:web=kill", "snapshots "},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGroup(t, mem{id: "api", tasks: shTask(makes)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(seesAPI)})
			if out, code := g.start(c.hook); code != -1 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			first := g.launches("web")
			out, code := g.gogol("group", "resume", g.id)
			if code != 0 {
				t.Fatalf("resume: exit %d\n%s", code, out)
			}
			gr := g.state()
			var op group.Operation
			for _, o := range gr.Operations {
				if o.RunID == first[0] {
					op = o
				}
			}
			if op.Outcome != group.OutcomeLaunchFailed || !strings.Contains(op.Leftover, c.leftover) {
				t.Errorf("the killed launch: %+v", op)
			}
			if l := g.launches("web"); len(l) != 2 || l[1] == first[0] {
				t.Fatalf("launches %v", l)
			}
			if dir := fileText(t, filepath.Join(g.runDir("web"), "dir.txt")); strings.Contains(dir, first[0]) {
				t.Errorf("a task was given the killed launch's snapshot: %s", dir)
			}
		})
	}
}

// Before a resume every snapshot is verified; the worktree of the
// dependency is not needed.
func TestGroupSnapshotCheckedBeforeResume(t *testing.T) {
	t.Parallel()
	g, web := failingWeb(t)
	snap := g.snapshot("web", "api")
	tree := guard.DepTree(snap)
	recorded := g.state().LatestResult("api").Tree
	g.write("flag", "")

	if err := os.Chmod(filepath.Join(tree), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build")
	if code != 2 {
		t.Fatalf("a writable directory: exit %d\n%s", code, out)
	}
	g.has(t, out, "the snapshot of api", snap, "recorded tree "+recorded, "tree/: a directory with a write bit")
	os.Chmod(tree, 0o555)

	g.poison("web", "api")
	out, code = g.gogol("group", "resume", g.id, "--", "--retry", "build")
	if code != 2 {
		t.Fatalf("an added file: exit %d\n%s", code, out)
	}
	g.has(t, out, "the snapshot of api", snap, "poison.txt: a file the manifest does not hold")
	g.unpoison("web", "api")
	if g.run("web") != web || len(g.launches("web")) != 1 {
		t.Fatalf("a refused resume started something: %v", g.launches("web"))
	}

	git(t, g.dir("api"), "worktree", "remove", "--force", g.runDir("api"))
	out, code = g.gogol("group", "resume", g.id, "--", "--retry", "build")
	if code != 0 || g.run("web") != web {
		t.Fatalf("resume without api's worktree: exit %d\n%s", code, out)
	}
}

// After a run, the snapshots are checked, not the dependency's worktree.
func TestGroupSnapshotCheckedAfterRun(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask(makes)},
		mem{id: "web", deps: []string{"api"}, tasks: shTask(`for f in ` + apiRunFile + `; do echo z >> "$f"; done; ` + readsAPI)})
	out := g.mustStart()
	if r := g.state().LatestResult("web"); r.Marks.Any() {
		t.Errorf("web marked for api's worktree: %+v\n%s", r, out)
	}
	if fileText(t, filepath.Join(g.runDir("api"), "out.txt")) != "made\nz\n" {
		t.Fatal("the task did not change api's worktree")
	}
}

// A done member whose snapshot was changed afterwards is not a dead end:
// group land refuses and names the way on, group resume marks the member,
// and a new run of it makes the group landable again.
func TestGroupSnapshotChangedAfterTheRun(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask(makes)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)})
	g.mustStart()
	web := g.run("web")
	g.poison("web", "api")
	out, code := g.gogol("group", "land", g.id)
	if code != 2 || len(g.state().Intents) != 0 {
		t.Fatalf("land: exit %d\n%s", code, out)
	}
	g.has(t, out, "the snapshot of api", "poison.txt", "run web again with: gogol group resume "+g.id+" --new-run")
	out, code = g.gogol("group", "resume", g.id)
	if code != 2 {
		t.Fatalf("resume: exit %d\n%s", code, out)
	}
	g.has(t, out, "its result is marked dependency_changed", "is marked dependency_changed (api)", "--new-run")
	if r := g.state().LatestResult("web"); r.RunID != web || !slices.Equal(r.Marks.ChangedDeps, []string{"api"}) {
		t.Fatalf("web's result %+v", r)
	}
	if out, code := g.gogol("group", "resume", g.id, "--new-run"); code != 0 || g.run("web") == web {
		t.Fatalf("--new-run: exit %d\n%s", code, out)
	}
	if out, code := g.gogol("group", "land", g.id); code != 0 {
		t.Fatalf("land after the new run: exit %d\n%s", code, out)
	}
}

// A new launch makes new snapshots and leaves those of the run it
// replaces.
func TestGroupSnapshotPerLaunch(t *testing.T) {
	t.Parallel()
	g := marked(t)
	old := g.snapshot("web", "api")
	g.unpoison("web", "api")
	os.Remove(filepath.Join(g.root, "poison"))
	if out, code := g.gogol("group", "resume", g.id, "--new-run"); code != 0 {
		t.Fatalf("--new-run: exit %d\n%s", code, out)
	}
	if now := g.snapshot("web", "api"); now == old || !exists(filepath.Join(old, guard.DepManifestName)) {
		t.Errorf("snapshot %s, was %s", now, old)
	}
}

// A launch recorded before snapshots keeps the old behavior: its tasks are
// given the run directory, which is checked by its tree hash.
func TestGroupLaunchWithoutSnapshots(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask(makes)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(`echo "$GOGOL_GROUP_DIR_API" > dir.txt; ` + needsFlag)})
	if out, code := g.start("group:launch:without-snapshots=on"); code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	api := g.runDir("api")
	if d := g.state().LatestLaunch("web").Deps; len(d) != 1 || d[0].Snapshot != "" {
		t.Fatalf("recorded %+v", d)
	}
	if strings.Contains(g.section("web"), "snapshot ") {
		t.Errorf("status:\n%s", g.section("web"))
	}
	if out, code := g.gogol("group", "journal", g.id); code != 0 {
		t.Errorf("journal: %d\n%s", code, out)
	}
	extra := filepath.Join(api, "extra.txt")
	os.WriteFile(extra, []byte("x\n"), 0o644)
	g.write("flag", "")
	out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build")
	if code != 2 {
		t.Fatalf("a changed run directory: exit %d\n%s", code, out)
	}
	g.has(t, out, "api changed since its run", "has tree ")
	os.Remove(extra)
	if out, code := g.gogol("group", "resume", g.id, "--", "--retry", "build"); code != 0 {
		t.Fatalf("resume: exit %d\n%s", code, out)
	}
	if got := strings.TrimSpace(fileText(t, filepath.Join(g.runDir("web"), "dir.txt"))); got != api {
		t.Errorf("the resumed run sees api at %s, want %s", got, api)
	}
	out, code = g.gogol("group", "land", g.id)
	if code != 0 {
		t.Fatalf("land: exit %d\n%s", code, out)
	}
	g.has(t, out, "--require-tree "+api+"=")
}

// An agent of web under the sandbox cannot write its snapshot of api, even
// after trying to give it its write bit back.
func TestGroupSnapshotOutOfTheSandbox(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	g := newGroup(t, mem{id: "api", tasks: shTask(makes)}, mem{id: "web", deps: []string{"api"}, tasks: "  - id: build\n    executor: agent\n    runner: fake\n    prompt: p.md\n"})
	agent := filepath.Join(g.root, "fake-agent")
	g.write("fake-agent", `#!/bin/sh
cat > /dev/null
chmod u+w "$GOGOL_GROUP_DIR_API" 2>/dev/null
if [ -z "$GOGOL_GROUP_DIR_API" ]; then touch "$PWD/no.dir"
elif (echo x > "$GOGOL_GROUP_DIR_API/evil") 2>/dev/null; then touch "$PWD/write.ok"
else touch "$PWD/write.denied"; fi
printf '{"result":"done\\n{\\"verdict\\":\\"pass\\",\\"reason\\":\\"ok\\"}","session_id":"s"}\n'
`)
	if err := os.Chmod(agent, 0o755); err != nil {
		t.Fatal(err)
	}
	g.write("web/runners/fake.yaml", "name: fake\nprompt_via: stdin\ncustom_program: true\ncommand: ["+agent+"]\noutput: {format: json, text: result, session: session_id}\n")
	g.write("web/p.md", "do it\n")
	wf := fileText(t, filepath.Join(g.dir("web"), "wf.yaml"))
	g.write("web/wf.yaml", strings.Replace(wf, "tasks:\n", "execution:\n  sandbox: true\ntasks:\n", 1))
	git(t, g.dir("web"), "add", "-A")
	git(t, g.dir("web"), "commit", "-q", "-m", "agent")
	out := g.mustStart()
	web := g.runDir("web")
	if !exists(filepath.Join(web, "write.denied")) || exists(filepath.Join(web, "write.ok")) || exists(filepath.Join(web, "no.dir")) {
		t.Fatalf("the agent wrote its snapshot of api, or did not see it:\n%s", out)
	}
	if err := guard.VerifyDepSnapshot(g.snapshot("web", "api"), g.state().LatestResult("api").Tree); err != nil {
		t.Error(err)
	}
}

// group's usage states what a member is given of its dependencies and the
// limits of a group.
func TestGroupUsageStatesSnapshots(t *testing.T) {
	out, _, code := inproc(t, "--help")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	text := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{
		"checks every member before it lands any", "Landing is not atomic across repositories",
		"the same command continues it into the same branches",
		"a read-only snapshot of the run tree of every member it depends on", "without .git and ignored files",
		"gogol removes none", "a snapshot is checked against its recorded tree before and after each use",
		"reproduces only through the group, while the snapshot exists", "gogol group resume <group-id> --new-run",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

// The command status gives to remove a failed launch's snapshots removes
// those snapshots only, whatever characters the path holds.
func TestGroupSnapshotLeftoverCommand(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask(makes)}, mem{id: "web", deps: []string{"api"}, tasks: shTask(readsAPI)})
	// The path also holds the words that name other leftovers: only the
	// snapshots exist, so only they are removed.
	state := filepath.Join(g.root, "st a'te $(touch pwned);* branch worktree ")
	t.Cleanup(func() { _ = guard.OpenForRemoval(state) })
	g.env = append(g.env, "XDG_STATE_HOME="+state)
	g.write("hook.sh", "for d in \"$XDG_STATE_HOME\"/gogol/web-*/group-deps/*/*/api/tree; do chmod u+w \"$d\"; touch \"$d/x\"; done\n")
	if out, code := g.start("group:snapshot:written:web=sh:. " + filepath.Join(g.root, "hook.sh")); code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	// The test's helpers read the state under ROOT/xdg; look for the
	// launch's snapshots directly.
	snaps, _ := filepath.Glob(filepath.Join(state, "gogol", "web-*", "group-deps", g.id, "*"))
	if len(snaps) != 1 {
		t.Fatalf("snapshots of the launch: %v", snaps)
	}
	// Another group's directory for the same run id is not touched.
	decoy := filepath.Join(filepath.Dir(filepath.Dir(snaps[0])), "group-other", filepath.Base(snaps[0]))
	if err := os.MkdirAll(decoy, 0o755); err != nil {
		t.Fatal(err)
	}
	section, _ := g.gogol("group", "status", g.id)
	_, hint, ok := strings.Cut(section, "; remove with: ")
	if !ok {
		t.Fatalf("no command:\n%s", section)
	}
	hint, _, _ = strings.Cut(hint, "\n")
	if strings.Contains(hint, "git ") {
		t.Errorf("a command for a leftover that does not exist: %s", hint)
	}
	cmd := command(t, "sh", "-c", hint)
	cmd.Dir = g.root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", hint, err, b)
	}
	if exists(snaps[0]) || !exists(decoy) || exists(filepath.Join(g.root, "pwned")) {
		t.Errorf("after %s: snapshots there %v, decoy there %v, pwned %v", hint, exists(snaps[0]), exists(decoy), exists(filepath.Join(g.root, "pwned")))
	}
	// Once removed, status gives no command for it.
	if out, _ := g.gogol("group", "status", g.id); !strings.Contains(out, "nothing of it is left now") || strings.Contains(out, "remove with:") {
		t.Errorf("status after the removal:\n%s", out)
	}
}
