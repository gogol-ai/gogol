//go:build unix

package cli_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// The group tests run a gogol built with the testhooks tag: a group command
// starts os.Executable() for its members, and the crash tests stop or kill
// the processes at named points.
var hooked struct {
	once sync.Once
	path string
	err  error
}

func hookedBinary(t *testing.T) string {
	t.Helper()
	hooked.once.Do(func() {
		hooked.path = filepath.Join(filepath.Dir(binary), "gogol-hooks")
		if out, err := exec.Command("go", "build", "-tags", "testhooks", "-o", hooked.path, "github.com/gogol-ai/gogol/cmd/gogol").CombinedOutput(); err != nil {
			hooked.err = fmt.Errorf("build with testhooks: %v\n%s", err, out)
		}
	})
	if hooked.err != nil {
		t.Fatal(hooked.err)
	}
	return hooked.path
}

// grp is a group of members, each in a repository of its own under root.
type grp struct {
	t    *testing.T
	root string
	wd   string // holds group.yaml; group commands run here
	id   string
	env  []string
}

// mem is a member: its id, the members it depends on, and the tasks of its
// workflow as YAML list items.
type mem struct {
	id    string
	deps  []string
	tasks string
}

// shTask is a one-task workflow body.
func shTask(command string) string {
	return "  - id: build\n    executor: shell\n    command: '" + command + "'\n"
}

// envTask records the group variables a task sees and writes a file.
const envTask = `env | grep "^GOGOL_GROUP_" | sort > env.txt; echo made > out.txt`

func newGroup(t *testing.T, members ...mem) *grp {
	t.Helper()
	isolateGit(t)
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	// The snapshots of the members' dependencies have no write bits; give
	// them back so that the temporary directory can be removed.
	t.Cleanup(func() { _ = guard.OpenForRemoval(filepath.Join(root, "xdg")) })
	g := &grp{t: t, root: root, wd: filepath.Join(root, "grp")}
	g.env = []string{"XDG_STATE_HOME=" + filepath.Join(root, "xdg"), "HOME=" + filepath.Join(root, "home")}
	file := "version: v1\nname: test\nmembers:\n"
	for _, m := range members {
		g.repo(m.id, "version: v1\nname: "+m.id+"\ntasks:\n"+strings.ReplaceAll(m.tasks, "ROOT", root))
		file += fmt.Sprintf("  - {id: %s, dir: ../%s, workflow: wf.yaml, depends_on: [%s]}\n", m.id, m.id, strings.Join(m.deps, ", "))
	}
	g.write("grp/group.yaml", file)
	return g
}

// repo makes a committed repository root/<name> with a workflow.
func (g *grp) repo(name, wf string) string {
	g.t.Helper()
	dir := filepath.Join(g.root, name)
	g.write(name+"/wf.yaml", wf)
	g.write(name+"/a.txt", "orig\n")
	git(g.t, dir, "init", "-q", "-b", "main")
	git(g.t, dir, "config", "user.email", "t@example.com")
	git(g.t, dir, "config", "user.name", "t")
	git(g.t, dir, "add", "-A")
	git(g.t, dir, "commit", "-q", "-m", "init")
	return dir
}

func (g *grp) write(rel, text string) {
	g.t.Helper()
	p := filepath.Join(g.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

func (g *grp) dir(member string) string { return filepath.Join(g.root, member) }

// command is gogol in dir with the group's environment and test hooks.
func (g *grp) command(dir, hooks string, args ...string) *exec.Cmd {
	cmd := command(g.t, hookedBinary(g.t), args...)
	cmd.Dir = dir
	cmd.Env = append(childEnv(g.t), g.env...)
	if hooks != "" {
		cmd.Env = append(cmd.Env, "GOGOL_TEST_HOOK="+strings.ReplaceAll(hooks, "ROOT", g.root))
	}
	return cmd
}

// capture sends a command's output to a file, not a pipe: a process the
// command leaves behind would keep a pipe open, and waiting for the
// command would wait for that process too. The returned function reads it.
func (g *grp) capture(cmd *exec.Cmd) func() string {
	g.t.Helper()
	f, err := os.CreateTemp(g.root, "out-*.txt")
	if err != nil {
		g.t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = f, f
	return func() string {
		data, _ := os.ReadFile(f.Name())
		return string(data)
	}
}

// exec runs a command to its end; killed by a signal is exit code -1.
func (g *grp) exec(cmd *exec.Cmd) (string, int) {
	g.t.Helper()
	out := g.capture(cmd)
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return out(), ee.ExitCode()
	} else if err != nil {
		g.t.Fatal(err)
	}
	return out(), 0
}

// gogol runs a command in the group's directory.
func (g *grp) gogol(args ...string) (string, int) {
	g.t.Helper()
	return g.exec(g.command(g.wd, "", args...))
}

// hook is gogol with test hooks set.
func (g *grp) hook(hooks string, args ...string) (string, int) {
	g.t.Helper()
	return g.exec(g.command(g.wd, hooks, args...))
}

// in runs gogol in a member's directory.
func (g *grp) in(member string, args ...string) (string, int) {
	g.t.Helper()
	cmd := g.command(g.dir(member), "", args...)
	cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "GOGOL_STATE_DIR=") })
	return g.exec(cmd)
}

var groupIDRe = regexp.MustCompile(`group-[0-9]{8}-[0-9]{6}-[0-9a-f]{6}`)

// start runs group run and remembers the group id.
func (g *grp) start(hooks string) (string, int) {
	g.t.Helper()
	out, code := g.hook(hooks, "group", "run", "group.yaml")
	if g.id = groupIDRe.FindString(out); g.id == "" {
		if list, _ := g.gogol("group", "list"); groupIDRe.MatchString(list) {
			g.id = groupIDRe.FindString(list)
		}
	}
	return out, code
}

// mustStart is start that must succeed.
func (g *grp) mustStart() string {
	g.t.Helper()
	out, code := g.start("")
	if code != 0 {
		g.t.Fatalf("group run: exit %d\n%s", code, out)
	}
	return out
}

func (g *grp) status() string {
	g.t.Helper()
	out, code := g.gogol("group", "status", g.id)
	if code != 0 {
		g.t.Fatalf("group status: exit %d\n%s", code, out)
	}
	return out
}

// section is a member's part of group status.
func (g *grp) section(member string) string {
	g.t.Helper()
	var out []string
	in := false
	for _, line := range strings.Split(g.status(), "\n") {
		switch {
		case strings.HasPrefix(line, "  "+member+" "):
			in = true
		case in && !strings.HasPrefix(line, "      "):
			in = false
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// state reads the group as stored.
func (g *grp) state() *group.Group {
	g.t.Helper()
	s := g.store()
	defer s.Close()
	gr, err := s.GetGroup(context.Background(), g.id)
	if err != nil {
		g.t.Fatal(err)
	}
	return gr
}

// stateDir is the group's state directory.
func (g *grp) stateDir() string {
	g.t.Helper()
	for _, kv := range g.env {
		if v, ok := strings.CutPrefix(kv, "GOGOL_STATE_DIR="); ok {
			return v
		}
	}
	return g.stateOf(g.wd)
}

// stateOf finds the default state directory of a working directory.
func (g *grp) stateOf(dir string) string {
	g.t.Helper()
	m, _ := filepath.Glob(filepath.Join(g.root, "xdg", "gogol", filepath.Base(dir)+"-*"))
	if len(m) != 1 {
		g.t.Fatalf("state directory of %s: %v", dir, m)
	}
	return m[0]
}

func (g *grp) store() *sqlite.Store {
	g.t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(g.stateDir(), "state.db"))
	if err != nil {
		g.t.Fatal(err)
	}
	return s
}

// events are the types of the group's events, in order, each with its
// member: "type" or "type:member".
func (g *grp) events() []string {
	g.t.Helper()
	s := g.store()
	defer s.Close()
	es, err := s.GroupChainEntries(context.Background(), g.id)
	if err != nil {
		g.t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		if e.TaskID != nil && *e.TaskID != "" {
			out = append(out, e.Type+":"+*e.TaskID)
		} else {
			out = append(out, e.Type)
		}
	}
	return out
}

// run is the member's current run id, runDir its directory.
func (g *grp) run(member string) string {
	g.t.Helper()
	id := g.state().Run(member)
	if id == "" {
		g.t.Fatalf("member %s has no run\n%s", member, g.status())
	}
	return id
}

// snapshot is the root of member's snapshot of dep in its latest launch.
func (g *grp) snapshot(member, dep string) string {
	g.t.Helper()
	if l := g.state().LatestLaunch(member); l != nil {
		for _, d := range l.Deps {
			if d.Member == dep && d.Snapshot != "" {
				return d.Snapshot
			}
		}
	}
	g.t.Fatalf("member %s has no snapshot of %s", member, dep)
	return ""
}

// poison changes member's snapshot of dep as a task with the user's
// privileges can; unpoison puts it back.
func (g *grp) poison(member, dep string) {
	g.t.Helper()
	tree := guard.DepTree(g.snapshot(member, dep))
	if err := os.Chmod(tree, 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "poison.txt"), []byte("x\n"), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

func (g *grp) unpoison(member, dep string) {
	g.t.Helper()
	tree := guard.DepTree(g.snapshot(member, dep))
	if err := os.Remove(filepath.Join(tree, "poison.txt")); err != nil {
		g.t.Fatal(err)
	}
	if err := os.Chmod(tree, 0o555); err != nil {
		g.t.Fatal(err)
	}
}

func (g *grp) runDir(member string) string {
	g.t.Helper()
	r := g.state().LatestResult(member)
	if r == nil {
		g.t.Fatalf("member %s has no result\n%s", member, g.status())
	}
	return r.Dir
}

// launches are the run ids of a member's launches.
func (g *grp) launches(member string) []string {
	g.t.Helper()
	var out []string
	for _, o := range g.state().Operations {
		if o.Member == member && o.Kind == group.KindLaunch {
			out = append(out, o.RunID)
		}
	}
	return out
}

// memberDB opens a member's state database for a test that rewrites it.
func (g *grp) memberDB(member string) *sql.DB {
	g.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(g.stateOf(g.dir(member)), "state.db"))
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { db.Close() })
	return db
}

// cutJournal removes the last event of a member's run: the journal still
// verifies, with another head.
func (g *grp) cutJournal(member string) {
	g.t.Helper()
	if _, err := g.memberDB(member).Exec(`DELETE FROM execution_events WHERE seq = (SELECT MAX(seq) FROM execution_events WHERE run_id = ?)`, g.run(member)); err != nil {
		g.t.Fatal(err)
	}
}

func (g *grp) has(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

// waitFree waits until a group command is no longer refused because an
// operation of a member is alive.
func (g *grp) waitFree(args ...string) (string, int) {
	g.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, code := g.gogol(args...)
		if !strings.Contains(out, "is still alive") || time.Now().After(deadline) {
			return out, code
		}
		time.Sleep(50 * time.Millisecond)
	}
}

var _ = syscall.SIGKILL

func headOf(t *testing.T, dir string) string { return git(t, dir, "rev-parse", "HEAD") }

// --- group run, status, list ------------------------------------------------

// Two chains of members succeed: each sees the directories of the members
// it depends on, directly or through others, and no other; the runs are
// ordinary runs of the members' own state directories; the group lands by
// fast-forward in order under a recorded intent.
func TestGroupRunAndLand(t *testing.T) {
	t.Parallel()
	g := newGroup(t,
		mem{id: "docs", deps: []string{"web"}, tasks: shTask(envTask)},
		mem{id: "web", deps: []string{"api-v2"}, tasks: shTask(envTask)},
		// An env allowlist does not drop the group's variables.
		mem{id: "side", deps: []string{"api-v2"}, tasks: shTask(envTask) + "    env: [PATH]\n"},
		mem{id: "api-v2", tasks: shTask(envTask)})
	groupState := filepath.Join(g.root, "gstate")
	g.env = append(g.env, "GOGOL_STATE_DIR="+groupState, "GOGOL_GROUP_DIR_OTHER=/nowhere", "GOGOL_GROUP_ID=outer")
	out := g.mustStart()
	g.has(t, out, "): succeeded", "gogol group land "+g.id, "Group journal: ", "Save the head outside the state directory")
	if !strings.Contains(out, "order: api-v2, web, docs, side") {
		t.Errorf("order:\n%s", out)
	}
	if !exists(filepath.Join(groupState, "state.db")) {
		t.Error("the group's state is not in GOGOL_STATE_DIR")
	}
	web := g.runDir("web")
	env := func(member string) string { return fileText(t, filepath.Join(g.runDir(member), "env.txt")) }
	// Each member sees its own snapshots, in its own state directory.
	snap := func(member, dep string) string {
		s := g.snapshot(member, dep)
		if !strings.HasPrefix(s, g.stateOf(g.dir(member))+string(filepath.Separator)) {
			t.Errorf("%s's snapshot of %s is not in its state directory: %s", member, dep, s)
		}
		return guard.DepTree(s)
	}
	for member, want := range map[string]string{
		"api-v2": "GOGOL_GROUP_ID=" + g.id + "\nGOGOL_GROUP_MEMBER=api-v2\n",
		"web":    "GOGOL_GROUP_DIR_API_V2=" + snap("web", "api-v2") + "\nGOGOL_GROUP_ID=" + g.id + "\nGOGOL_GROUP_MEMBER=web\n",
		"docs":   "GOGOL_GROUP_DIR_API_V2=" + snap("docs", "api-v2") + "\nGOGOL_GROUP_DIR_WEB=" + snap("docs", "web") + "\nGOGOL_GROUP_ID=" + g.id + "\nGOGOL_GROUP_MEMBER=docs\n",
		"side":   "GOGOL_GROUP_DIR_API_V2=" + snap("side", "api-v2") + "\nGOGOL_GROUP_ID=" + g.id + "\nGOGOL_GROUP_MEMBER=side\n",
	} {
		if got := env(member); got != want {
			t.Errorf("%s sees\n%s, want\n%s", member, got, want)
		}
	}
	// The member's run is an ordinary run of its own state directory, with
	// the id the launch reserved.
	list, _ := g.in("web", "list")
	if id := g.run("web"); !strings.Contains(list, id) || !strings.HasPrefix(web, g.stateOf(g.dir("web"))) || strings.Contains(web, groupState) {
		t.Errorf("web's run %s is not in web's own state:\n%s", id, list)
	}
	if st, code := g.in("web", "status", g.run("web")); code != 0 || !strings.Contains(st, "build") {
		t.Errorf("status in the member: %d\n%s", code, st)
	}
	st := g.status()
	g.has(t, st, "Status:   succeeded", "run against api-v2: run "+g.run("api-v2")+", tree "+g.state().LatestResult("api-v2").Tree, "Group journal: ")
	if list, code := g.gogol("group", "list"); code != 0 || !strings.Contains(list, g.id) || !strings.Contains(list, "succeeded") {
		t.Errorf("list: %d\n%s", code, list)
	}
	if out, code := g.gogol("group", "journal", g.id); code != 0 || strings.Count(out, "verifies and holds") != 4 {
		t.Errorf("journal: %d\n%s", code, out)
	}
	if out, code := g.gogol("group", "resume", g.id); code != 2 || !strings.Contains(out, "every member of group") || !strings.Contains(out, "gogol group land "+g.id) {
		t.Errorf("resume with nothing left: %d\n%s", code, out)
	}

	before := map[string]string{}
	for _, m := range []string{"api-v2", "web", "docs", "side"} {
		before[m] = headOf(t, g.dir(m))
	}
	out, code := g.gogol("group", "land", g.id)
	if code != 0 {
		t.Fatalf("land: exit %d\n%s", code, out)
	}
	g.has(t, out, "is landed: every member was landed by the landing intent")
	evs := g.events()
	intended := slices.Index(evs, group.EventLandingIntended)
	firstStart := slices.Index(evs, group.EventMemberLandingStarted+":api-v2")
	if intended < 0 || firstStart < intended || slices.Index(evs, group.EventMemberLanded+":api-v2") > slices.Index(evs, group.EventMemberLandingStarted+":web") ||
		slices.Index(evs, group.EventMemberLanded+":web") > slices.Index(evs, group.EventMemberLandingStarted+":docs") || evs[len(evs)-1] != group.EventLanded {
		t.Errorf("order of the landing events:\n%s", strings.Join(evs, "\n"))
	}
	if n := strings.Count(strings.Join(evs[:intended], " "), group.EventOperationStarted); n != 8 { // four launches, four checks
		t.Errorf("%d operations before the intent, want every member launched and checked", n)
	}
	gr := g.state()
	for m, was := range before {
		l := gr.LandingOf(m)
		if l == nil || !l.Conforms || l.HeadBefore != was || l.Commit != headOf(t, g.dir(m)) || l.Commit == was || l.Branch != "main" {
			t.Errorf("%s: landing %+v, HEAD %s, was %s", m, l, headOf(t, g.dir(m)), was)
		}
		if fileText(t, filepath.Join(g.dir(m), "out.txt")) != "made\n" {
			t.Errorf("%s: the run's file is not in the checkout", m)
		}
	}
	st = g.status()
	g.has(t, st, "Landing:  landed", "landed into main: "+before["web"][:7]+".."+headOf(t, g.dir("web"))[:7], "by the landing intent", "Landing intent 1 (closed)")
	if strings.Contains(st, "not yet recorded") {
		t.Errorf("a landed member shows as not recorded:\n%s", st)
	}
	if out, code := g.gogol("group", "journal", g.id); code != 0 {
		t.Errorf("journal after the landing: %d\n%s", code, out)
	}
	// Landing twice changes nothing and runs nothing.
	n := len(g.events())
	if out, code := g.gogol("group", "land", g.id, "--squash"); code != 0 || !strings.Contains(out, "already landed") || len(g.events()) != n {
		t.Errorf("landing twice: %d\n%s", code, out)
	}
	if out, code := g.gogol("group", "resume", g.id, "--new-run"); code != 2 {
		t.Errorf("resume of a landed group: %d\n%s", code, out)
	}
}

func TestGroupCommandUsage(t *testing.T) {
	t.Parallel()
	g := newGroup(t, mem{id: "api", tasks: shTask("true")})
	for _, args := range [][]string{{"group"}, {"group", "frobnicate"}} {
		if out, code := g.gogol(args...); code != 2 || !strings.Contains(out, "gogol group validate") || !strings.Contains(out, "gogol group land") {
			t.Errorf("%v: %d\n%s", args, code, out)
		}
	}
	if out, code := g.gogol("group", "list"); code != 0 || strings.TrimSpace(out) != "no groups" {
		t.Errorf("list: %d %q", code, out)
	}
	for _, cmd := range []string{"status", "journal", "resume", "land"} {
		if out, code := g.gogol("group", cmd, "group-20261215-101500-ab12cd"); code != 2 || !strings.Contains(out, "is not a group of this working directory") {
			t.Errorf("%s of an unknown group: %d\n%s", cmd, code, out)
		}
	}
	if out, code := g.gogol("group", "validate", "group.yaml"); code != 0 || !strings.Contains(out, "1. api") {
		t.Errorf("validate: %d\n%s", code, out)
	}
	g.mustStart()
	for _, args := range [][]string{
		{"--squash", "--accept-unverified", "--reason", "x"}, {"--accept-changes", "--reason", "x"}, {"--squash", "--merge"}, {"--no-sandbox"}, {"--expect-head", "abc"},
	} {
		out, code := g.gogol(append([]string{"group", "land", g.id}, args...)...)
		if code != 2 || len(g.state().Intents) != 0 {
			t.Errorf("land %v: %d\n%s", args, code, out)
		}
		if strings.Contains(strings.Join(args, " "), "--accept") {
			g.has(t, out, "gogol land <run-id>")
		}
	}
	if out, code := g.gogol("group", "resume", g.id, "--new-run", "--", "--retry", "build"); code != 2 {
		t.Errorf("--new-run with RESUME-ARGS: %d\n%s", code, out)
	}
	// A saved head that the group's journal does not hold.
	wrong := strings.Repeat("ab", 32)
	if out, code := g.gogol("group", "journal", g.id, "--expect-head", wrong); code != 1 || !strings.Contains(out, "saved head not found") {
		t.Errorf("journal with a wrong head: %d\n%s", code, out)
	}
	if out, code := g.gogol("group", "land", g.id, "--expect-head", wrong); code != 2 || len(g.state().Intents) != 0 {
		t.Errorf("land with a wrong head: %d\n%s", code, out)
	}
	s := g.store()
	entries, _ := s.GroupChainEntries(context.Background(), g.id)
	s.Close()
	saved := *entries[len(entries)-1].Hash
	if out, code := g.gogol("group", "journal", g.id, "--expect-head", saved); code != 0 || !strings.Contains(out, "saved head found") {
		t.Errorf("journal with the saved head: %d\n%s", code, out)
	}
	if out, code := g.gogol("group", "land", g.id, "--expect-head", saved); code != 0 {
		t.Errorf("land with the saved head: %d\n%s", code, out)
	}
}

// Every refusal of the start checks leaves no group, run or worktree.
func TestGroupStartChecks(t *testing.T) {
	t.Parallel()
	nothing := func(t *testing.T, g *grp, out string, code int, wants ...string) {
		t.Helper()
		if code != 2 {
			t.Errorf("exit %d\n%s", code, out)
		}
		g.has(t, out, wants...)
		if list, _ := g.gogol("group", "list"); strings.TrimSpace(list) != "no groups" {
			t.Errorf("a group was created:\n%s", list)
		}
		if m, _ := filepath.Glob(filepath.Join(g.root, "xdg", "gogol", "*", "worktrees", "*")); len(m) != 0 {
			t.Errorf("worktrees were made: %v", m)
		}
		for _, d := range []string{"api", "web"} {
			if exists(filepath.Join(g.dir(d), ".git")) && len(git(t, g.dir(d), "branch", "--list", "gogol/*")) != 0 {
				t.Errorf("%s has a run branch", d)
			}
		}
	}
	two := func(t *testing.T) *grp {
		return newGroup(t, mem{id: "api", tasks: shTask("true")}, mem{id: "web", deps: []string{"api"}, tasks: shTask("true")})
	}
	t.Run("dirty member", func(t *testing.T) {
		g := two(t)
		g.write("web/a.txt", "changed\n")
		out, code := g.start("")
		nothing(t, g, out, code, "member web", "a.txt", "no group, run or worktree was created")
	})
	t.Run("one repository", func(t *testing.T) {
		g := two(t)
		os.RemoveAll(g.dir("web"))
		git(t, g.dir("api"), "worktree", "add", "-q", g.dir("web"), "-b", "linked")
		out, code := g.start("")
		nothing(t, g, out, code, "members api and web are in the same repository")
	})
	t.Run("not a repository", func(t *testing.T) {
		g := two(t)
		os.RemoveAll(filepath.Join(g.dir("web"), ".git"))
		out, code := g.start("")
		nothing(t, g, out, code, "member web", "git")
	})
	t.Run("invalid workflow", func(t *testing.T) {
		g := two(t)
		g.write("web/wf.yaml", "version: v1\nname: web\ntasks:\n  - {id: a, executor: shell, command: 'true', depends_on: [nope]}\n")
		git(t, g.dir("web"), "commit", "-qam", "wf")
		out, code := g.start("")
		nothing(t, g, out, code, "member web", "nope")
		if out, code := g.gogol("group", "validate", "group.yaml"); code != 2 || !strings.Contains(out, "member web") {
			t.Errorf("validate: %d\n%s", code, out)
		}
	})
	t.Run("invalid file", func(t *testing.T) {
		g := two(t)
		g.write("grp/group.yaml", "version: v1\nname: x\nmembers:\n  - {id: a, dir: ../api, workflow: wf.yaml, depends_on: [b]}\n  - {id: b, dir: ../web, workflow: wf.yaml, depends_on: [a]}\n")
		out, code := g.start("")
		nothing(t, g, out, code, "cycle", "group.yaml")
	})
	t.Run("uncommitted workflow", func(t *testing.T) {
		g := two(t)
		git(t, g.dir("web"), "rm", "-q", "--cached", "wf.yaml")
		git(t, g.dir("web"), "commit", "-qm", "untrack")
		out, code := g.start("")
		if code != 0 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.has(t, out, "member web: the workflow file", "is not committed at HEAD", "reads the workflow from the run's base commit")
	})
}

// exec_kill kills a process by the pid a task wrote.
func exec_kill(pid string) error { return exec.Command("kill", "-9", pid).Run() }
