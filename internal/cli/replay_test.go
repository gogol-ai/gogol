//go:build unix

package cli_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// replayProject is a committed git repository holding examples/replay.yaml
// with its runner, the stand-in agent and its prompts (copied from the
// repository's examples), plus replay-fail.yaml, the same workflow whose
// build's check never passes, so that its run fails. The stand-in agent is on
// PATH until noAgent is called.
func replayProject(t *testing.T) (dir, state string, noAgent func()) {
	t.Helper()
	isolateGit(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	for _, p := range []string{"examples/replay.yaml", "examples/runners/fake-agent.yaml", "examples/runners/gogol-fake-agent",
		"examples/prompts/replay-plan.md", "examples/prompts/replay-build.md", "examples/prompts/replay-review.md"} {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755)
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, "gogol-fake-agent") {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(dir, p), b, mode); err != nil {
			t.Fatal(err)
		}
	}
	wf := fileText(t, filepath.Join(dir, "examples", "replay.yaml"))
	os.WriteFile(filepath.Join(dir, "examples", "replay-fail.yaml"), []byte(strings.Replace(wf, "grep -qx ok replay-demo/build.txt", "grep -qx never replay-demo/build.txt", 1)), 0o644)
	os.WriteFile(filepath.Join(dir, "README"), []byte("demo\n"), 0o644)
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	path := getenv(t, "PATH")
	setenv(t, "PATH", filepath.Join(dir, "examples", "runners")+string(os.PathListSeparator)+path)
	return dir, t.TempDir(), func() { setenv(t, "PATH", path) }
}

// recordAndExport runs wf, expecting exit code want, and exports the run.
func recordAndExport(t *testing.T, dir, state, wf string, want int) (id, cas string) {
	t.Helper()
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != want {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id = runID(t, out)
	cas = filepath.Join(t.TempDir(), "cas")
	out, errOut, code = gogol(t, dir, "cassette", "export", id, cas, "--state-dir", state)
	if code != 0 {
		t.Fatalf("export: %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "written to "+cas) || !strings.Contains(out, "review the cassette before you commit it") {
		t.Errorf("export output:\n%s", out)
	}
	return id, cas
}

var treeLine = regexp.MustCompile(`(?m)^# tree: sha256 (\S+)`)

func trees(t *testing.T, dir, state, id string, tasks ...string) []string {
	t.Helper()
	var out []string
	for _, task := range tasks {
		logs, _, _ := gogol(t, dir, "logs", id, task, "--state-dir", state)
		m := treeLine.FindStringSubmatch(logs)
		if m == nil {
			t.Fatalf("no tree in logs of %s:\n%s", task, logs)
		}
		out = append(out, m[1])
	}
	return out
}

// a run with a guarded agent task, a reviewed task that rolls
// back, and a shell task is exported and replayed with no agent on PATH:
// the same trees, checks and verdicts; the replayed run is labeled
// everywhere and never landed or resumed.
func TestReplayRoundTrip(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	src, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	for _, f := range []string{"cassette.json", "workflow.json", "attempts/plan.1/recording.json", "attempts/build.1/delta.json",
		"attempts/build.2/review/recording.json"} {
		if !exists(filepath.Join(cas, f)) {
			t.Errorf("cassette lacks %s", f)
		}
	}
	if strings.Contains(fileText(t, filepath.Join(cas, "attempts", "plan.1", "stdout.log")), dir) {
		t.Error("the worktree path was not replaced")
	}

	noAgent() // a replay that started an agent would fail
	// Uncommitted changes in the checkout do not matter: the replay starts
	// from the base commit.
	os.WriteFile(filepath.Join(dir, "README"), []byte("changed\n"), 0o644)
	defer git(t, dir, "checkout", "-q", "README")
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	for _, want := range []string{"no agent runs", "trusted executable configuration", "4 attempts and 1 review match the recording",
		"recorded in the cassette (replayed: nothing was spent)", "a replayed run is never landed or resumed"} {
		if !strings.Contains(out, want) {
			t.Errorf("replay output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "land with:") {
		t.Errorf("replay suggests landing:\n%s", out)
	}
	if a, b := trees(t, dir, state, src, "plan", "build", "show"), trees(t, dir, state, id, "plan", "build", "show"); strings.Join(a, " ") != strings.Join(b, " ") {
		t.Errorf("trees differ: recorded %v, replayed %v", a, b)
	}

	list, _, _ := gogol(t, dir, "list", "--state-dir", state)
	if !regexp.MustCompile(id + `\s+replay\s+succeeded \(replayed\)`).MatchString(list) {
		t.Errorf("list:\n%s", list)
	}
	if regexp.MustCompile(src + `\s+replay\s+succeeded \(replayed\)`).MatchString(list) {
		t.Errorf("the recorded run is labeled replayed:\n%s", list)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "build", "--state-dir", state)
	for _, want := range []string{"# replayed from cassette ", ": no agent process ran (review)", "# cost: $0.01 recorded in the cassette"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
	if logs, _, _ := gogol(t, dir, "logs", id, "show", "--state-dir", state); strings.Contains(logs, "replayed from cassette") {
		t.Errorf("a shell task is labeled replayed:\n%s", logs)
	}
	if _, _, code := gogol(t, dir, "journal", id, "--state-dir", state); code != 0 {
		t.Errorf("journal of the replayed run: %d", code)
	}

	// Its events say so; the recorded run's do not.
	s, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	for run, want := range map[string]bool{id: true, src: false} {
		evs, err := s.Events(context.Background(), run)
		if err != nil {
			t.Fatal(err)
		}
		var created, replayed bool
		for _, e := range evs {
			if e.Type == "run.created" {
				created = strings.Contains(e.Payload, `"replay":`)
			}
			if e.TaskID == "build" && strings.Contains(e.Payload, `"replayed":true`) && strings.Contains(e.Payload, `"review_replayed":true`) {
				replayed = true
			}
			if e.TaskID == "show" && strings.Contains(e.Payload, `"replayed"`) {
				t.Errorf("a shell task's event is marked replayed: %s", e.Payload)
			}
		}
		if created != want || replayed != want {
			t.Errorf("run %s: replay in run.created %v, replayed build events %v, want %v", run, created, replayed, want)
		}
	}
	s.Close()

	for _, args := range [][]string{{"land", id}, {"land", id, "--squash"}, {"land", id, "--merge"}, {"land", id, "--accept-changes", "--reason", "x"}} {
		_, errOut, code := gogol(t, dir, append(args, "--state-dir", state)...)
		if code != 2 || !strings.Contains(errOut, "was replayed from cassette") || !strings.Contains(errOut, "no agent produced its change") {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
	if _, errOut, code := gogol(t, dir, "resume", id, "--retry", "build", "--state-dir", state); code != 2 || !strings.Contains(errOut, "would start real agents") {
		t.Errorf("resume: %d %q", code, errOut)
	}
	out, errOut, _ = gogol(t, dir, "verify", id, "--workflow", "examples/replay.yaml", "--state-dir", state)
	for _, want := range []string{"agent work and reviews in this run are recordings", "nothing here shows that an agent did the work", "(replayed run)"} {
		if !strings.Contains(out, want) {
			t.Errorf("verify lacks %q:\n%s\n%s", want, out, errOut)
		}
	}
	// Nothing was landed.
	if n := git(t, dir, "rev-list", "--count", "HEAD"); n != "1" {
		t.Errorf("the checkout has %s commits after the refused landings", n)
	}
}

// an edited prompt fails its attempt as stale unless drift is
// allowed; an edited check makes the replay differ (exit 1).
func TestReplayStalePromptDriftAndDivergence(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	noAgent()
	os.WriteFile(filepath.Join(dir, "examples", "prompts", "replay-plan.md"), []byte("A changed prompt.\n"), 0o644)
	out, _, code := gogol(t, dir, "run", "--replay", cas, "examples/replay.yaml", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "replay: cassette stale: task plan attempt 1: prompt sha256 ") || !strings.Contains(out, "facts differ from the recording") {
		t.Errorf("stale: %d\n%s", code, out)
	}
	out, _, code = gogol(t, dir, "run", "--replay", cas, "examples/replay.yaml", "--allow-prompt-drift", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "prompt drift accepted: task plan attempt 1") || !strings.Contains(out, "(prompt drift allowed)") {
		t.Errorf("drift allowed: %d\n%s", code, out)
	}
	id := runID(t, out)
	notes := fileText(t, filepath.Join(state, "runs", id, "artifacts", "plan", "1", "notes.txt"))
	if !strings.Contains(notes, "replayed from cassette") || !strings.Contains(notes, "served anyway (--allow-prompt-drift)") {
		t.Errorf("notes lack the replay and drift notes:\n%s", notes)
	}
	git(t, dir, "checkout", "-q", "examples/prompts/replay-plan.md")

	wf := fileText(t, filepath.Join(dir, "examples", "replay.yaml"))
	os.WriteFile(filepath.Join(dir, "examples", "replay.yaml"), []byte(strings.Replace(wf, "grep -qx ok replay-demo/build.txt", "grep -qx done replay-demo/build.txt", 1)), 0o644)
	// The check's command is in build 2's prompt (its earlier attempts), so
	// drift is allowed to reach the check.
	out, _, code = gogol(t, dir, "run", "--replay", cas, "examples/replay.yaml", "--allow-prompt-drift", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "another workflow snapshot than the recording") || !strings.Contains(out, "build attempt 2: checks built succeeded (exit 0) recorded, built failed (exit 1) replayed") {
		t.Errorf("divergence: %d\n%s", code, out)
	}
	// The diverged check is shown below its fact with both commands, both
	// results and where the replayed logs are (it printed nothing), and
	// those lines are not counted as facts.
	id = runID(t, out)
	logs := filepath.Join(state, "runs", id, "logs", "build.2.check-built")
	mustContain(t, "diverged check", out,
		"    check built:\n",
		"      recorded command: grep -qx ok replay-demo/build.txt\n",
		"      replayed command: grep -qx done replay-demo/build.txt\n",
		"      recorded succeeded (exit 0), replayed failed (exit 1)\n",
		"      replayed output: empty ("+logs+".stdout.log, "+logs+".stderr.log)\n")
	facts := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") {
			facts++
		}
	}
	if m := regexp.MustCompile(`Replay: (\d+) facts? differs? from the recording`).FindStringSubmatch(out); m == nil || m[1] != fmt.Sprint(facts) {
		t.Errorf("the count %v is not the %d facts listed:\n%s", m, facts, out)
	}
	if strings.Contains(out, "check planned") {
		t.Errorf("a check that did not diverge is shown:\n%s", out)
	}
}

// "Check command and output recorded", "Export without a
// check's log" and "Recorded check output is replaced like the streams":
// export writes each check's command and the end of both logs under
// checks/, for a shell task too, with the run's values and --scrub values
// replaced, an empty file for a silent stream, the end of a long log, and
// no file but a warning for a log that is gone; the cassette replays.
func TestExportCheckOutput(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	os.WriteFile(filepath.Join(dir, "checks.yaml"), []byte(`version: v1
name: checks
execution:
  worktree: true
tasks:
  - id: loud.v2
    executor: shell
    command: "true"
    checks:
      - name: path.cwd
        command: echo "in $PWD"; echo warned >&2
      - name: big
        command: awk 'BEGIN { for (i = 0; i < 30000; i++) print "line " i " of the big output" }'
      - name: secret
        command: echo host build-7.corp
      - name: silent
        command: "true"
      - name: grow
        command: awk 'BEGIN { for (i = 0; i < 12000; i++) print "qzqz" }'
`), 0o644)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "checks")
	out, errOut, code := gogol(t, dir, "run", "checks.yaml", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if err := os.Remove(filepath.Join(state, "runs", id, "logs", "loud.v2.1.check-path.cwd.stderr.log")); err != nil {
		t.Fatal(err)
	}
	cas := filepath.Join(t.TempDir(), "cas")
	out, errOut, code = gogol(t, dir, "cassette", "export", id, cas, "--scrub", "build-7.corp", "--scrub", "qzqz", "--state-dir", state)
	if code != 0 {
		t.Fatalf("export: %d\n%s\n%s", code, out, errOut)
	}
	mustContain(t, "export output", out, "0 agent attempt(s), 0 review(s), 0 blob(s), 9 check output(s)",
		"Scrubbed 2 values from prompts, stdout, stderr and check output", "the output of checks are included as", "what the checks printed (checks/)")
	mustContain(t, "export warnings", errOut, "gogol: warning: check output not recorded: loud.v2 attempt 1: check path.cwd: its stderr log is missing")
	read := func(name string) string {
		return fileText(t, filepath.Join(cas, "checks", "loud.v2.1", filepath.FromSlash(name)))
	}
	if got := read("path.cwd/stdout.log"); got != "in @@GOGOL_WORKTREE@@\n" {
		t.Errorf("path stdout: %q", got)
	}
	if exists(filepath.Join(cas, "checks", "loud.v2.1", "path.cwd", "stderr.log")) {
		t.Error("a file was written for the missing log")
	}
	big := read("big/stdout.log")
	if len(big) > 65536 || len(big) < 65000 || !strings.HasPrefix(big, "line ") || !strings.HasSuffix(big, "line 29999 of the big output\n") {
		t.Errorf("big stdout: %d bytes, starts %q", len(big), big[:min(len(big), 30)])
	}
	// 60 kB of log that the scrub makes 228 kB: the limit is that of the
	// file as written.
	grow := read("grow/stdout.log")
	if len(grow) > 65536 || len(grow) < 65000 || strings.Trim(grow, "\n") != strings.TrimSuffix(strings.Repeat("@@GOGOL_SCRUBBED@@\n", strings.Count(grow, "\n")), "\n") {
		t.Errorf("grow stdout: %d bytes, starts %q", len(grow), grow[:min(len(grow), 40)])
	}
	if got := read("secret/stdout.log"); got != "host @@GOGOL_SCRUBBED@@\n" {
		t.Errorf("secret stdout: %q", got)
	}
	for _, name := range []string{"big/stderr.log", "secret/stderr.log", "silent/stdout.log", "silent/stderr.log", "grow/stderr.log"} {
		if got := read(name); got != "" {
			t.Errorf("%s: %q, want an empty file", name, got)
		}
	}
	m := fileText(t, filepath.Join(cas, "cassette.json"))
	mustContain(t, "manifest", m, `"command": "echo \"in $PWD\"; echo warned \u003e\u00262"`, `"command": "echo host @@GOGOL_SCRUBBED@@"`,
		`"stdout_cut": true`, `"checks/loud.v2.1/big/stdout.log"`, `"checks/loud.v2.1/silent/stderr.log"`)
	if strings.Count(m, `"stdout_cut": true`) != 2 || strings.Contains(m, "stderr_cut") || strings.Contains(m, "checks/loud.v2.1/path.cwd/stderr.log") {
		t.Errorf("manifest:\n%s", m)
	}
	filepath.WalkDir(filepath.Join(cas, "checks"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(fileText(t, p), "build-7.corp") {
			t.Errorf("%s still holds the scrubbed value", p)
		}
		return err
	})
	noAgent()
	out, errOut, code = gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "match the recording") {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
}

// a failed run replays as the same failure, exit 0.
func TestReplayFailedRunMatches(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay-fail.yaml", 1)
	noAgent()
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Status:   failed") || !strings.Contains(out, "match the recording") {
		t.Errorf("%d\n%s\n%s", code, out, errOut)
	}
}

// Refusals of export and replay, each before anything is
// written or created.
func TestReplayAndExportRefusals(t *testing.T) {
	t.Parallel()
	dir, state, _ := replayProject(t)
	src, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	runs := func() int { e, _ := os.ReadDir(filepath.Join(state, "runs")); return len(e) }
	before := runs()

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "examples/replay.yaml", "--allow-prompt-drift"}, "--allow-prompt-drift"},
		{[]string{"run", "--replay", cas, "--no-worktree"}, "--replay"},
		{[]string{"run", "--replay", cas, "--sandbox"}, "--replay"},
		{[]string{"run", "--replay", filepath.Join(t.TempDir(), "none")}, "cassette"},
		{[]string{"cassette"}, "usage"},
		{[]string{"cassette", "export", src}, "usage"},
		{[]string{"cassette", "export", "nope", filepath.Join(t.TempDir(), "x")}, "nope"},
		{[]string{"cassette", "export", src, cas}, "not empty"},
	} {
		_, errOut, code := gogol(t, dir, append(tc.args, "--state-dir", state)...)
		if code != 2 || !strings.Contains(errOut, tc.want) {
			t.Errorf("%v: %d %q", tc.args, code, errOut)
		}
	}

	// A cassette changed after export.
	edited := filepath.Join(t.TempDir(), "edited")
	os.CopyFS(edited, os.DirFS(cas))
	os.WriteFile(filepath.Join(edited, "attempts", "plan.1", "stdout.log"), []byte("{}\n"), 0o644)
	if _, errOut, code := gogol(t, dir, "run", "--replay", edited, "--state-dir", state); code != 2 || !strings.Contains(errOut, "attempts/plan.1/stdout.log was changed after export") {
		t.Errorf("edited: %d %q", code, errOut)
	}
	// Replayed in a repository without the base commit.
	other := t.TempDir()
	gitInit(t, other, map[string]string{"x": "y"})
	git(t, other, "commit", "-q", "-m", "other")
	if _, errOut, code := gogol(t, other, "run", "--replay", cas, "--state-dir", state); code != 2 || !strings.Contains(errOut, "base commit") {
		t.Errorf("base commit missing: %d %q", code, errOut)
	}
	if n := runs(); n != before {
		t.Errorf("a refused replay created a run (%d runs, %d before)", n, before)
	}

	// Writing fails: nothing is left.
	ro := t.TempDir()
	os.Chmod(ro, 0o555)
	defer os.Chmod(ro, 0o755)
	if _, errOut, code := gogol(t, dir, "cassette", "export", src, filepath.Join(ro, "cas"), "--state-dir", state); code != 1 {
		t.Errorf("write failure: %d %q", code, errOut)
	}
	if e, _ := os.ReadDir(ro); len(e) != 0 {
		t.Errorf("left behind: %v", e)
	}

	// A run without a worktree.
	os.WriteFile(filepath.Join(dir, "examples", "plain.yaml"), []byte("version: v1\nname: plain\ntasks:\n  - id: a\n    executor: shell\n    command: \"true\"\n"), 0o644)
	out, errOut, _ := gogol(t, dir, "run", "examples/plain.yaml", "--no-worktree", "--state-dir", state)
	if !strings.Contains(out, "started") {
		t.Fatalf("--no-worktree run: %s %s", out, errOut)
	}
	if _, errOut, code := gogol(t, dir, "cassette", "export", runID(t, out), filepath.Join(t.TempDir(), "c"), "--state-dir", state); code != 2 || !strings.Contains(errOut, "only worktree runs record a base commit") {
		t.Errorf("no worktree: %d %q", code, errOut)
	}
	git(t, dir, "clean", "-fdq")
}

// an attempt whose tree cannot be rebuilt makes export refuse;
// with --allow-incomplete it is written as not replayable, and a replay that
// reaches it fails with replay: (exit 1).
func TestExportIncomplete(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	src, _ := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	// The rollback evidence was the only record of build 1's tree.
	if err := os.RemoveAll(filepath.Join(state, "runs", src, "rollback", "build.1")); err != nil {
		t.Fatal(err)
	}
	cas := filepath.Join(t.TempDir(), "cas")
	_, errOut, code := gogol(t, dir, "cassette", "export", src, cas, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "build attempt 1: no record of the tree it left") || !strings.Contains(errOut, "--allow-incomplete") || exists(cas) {
		t.Fatalf("incomplete: %d %q", code, errOut)
	}
	out, errOut, code := gogol(t, dir, "cassette", "export", src, cas, "--allow-incomplete", "--state-dir", state)
	if code != 0 {
		t.Fatalf("--allow-incomplete: %d %s %s", code, out, errOut)
	}
	noAgent()
	out, _, code = gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "replay: ") || !strings.Contains(out, "task build attempt 1") {
		t.Errorf("replay of an incomplete cassette: %d\n%s", code, out)
	}
}

// stateHash hashes every path and file of a state directory but its
// worktrees.
func stateHash(t *testing.T, state string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(state, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "worktrees" {
			return filepath.SkipDir
		}
		fmt.Fprintln(h, p)
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			h.Write(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Export writes nothing into the state directory, and two
// exports of the same run are the same cassette.
func TestExportIsReadOnly(t *testing.T) {
	t.Parallel()
	dir, state, _ := replayProject(t)
	src, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	gogol(t, dir, "status", src, "--state-dir", state)
	before := stateHash(t, state)
	cas2 := filepath.Join(t.TempDir(), "cas2")
	if _, errOut, code := gogol(t, dir, "cassette", "export", src, cas2, "--state-dir", state); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if after := stateHash(t, state); after != before {
		t.Error("export changed the state directory")
	}
	if a, b := fileText(t, filepath.Join(cas, "cassette.json")), fileText(t, filepath.Join(cas2, "cassette.json")); a != b {
		t.Errorf("two exports differ:\n%s\n---\n%s", a, b)
	}
}

// "Replay in the usage text".
func TestReplayInUsage(t *testing.T) {
	out, _, _ := inproc(t, "--help")
	for _, want := range []string{"gogol cassette export <run-id> DIR", "--allow-incomplete", "gogol run --replay DIR [<workflow.yaml>]",
		"--allow-prompt-drift", "a replay starts\nno agent", "review the cassette before you commit it", "and is never\nlanded or resumed",
		"For run --replay: 0", "For cassette export: 0"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage lacks %q", want)
		}
	}
}

// "Known secret scrubbed", "Scrubbed text left in a blob" and
// "Unsafe scrub value": --scrub replaces the values in prompts, stdout and
// stderr, the manifest counts them, a blob that still holds one is named,
// and the scrubbed cassette replays matching (prompt hashes do not depend
// on the values).
func TestExportScrub(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := replayProject(t)
	out, errOut, code := gogol(t, dir, "run", "examples/replay.yaml", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	for _, bad := range []string{"ab", `a"bcd`, "x@@GOGOL_RUN@@"} {
		cas := filepath.Join(t.TempDir(), "bad")
		if _, errOut, code := gogol(t, dir, "cassette", "export", id, cas, "--scrub", bad, "--state-dir", state); code != 2 || !strings.Contains(errOut, "refused") || exists(cas) {
			t.Errorf("--scrub %q: %d %q", bad, code, errOut)
		}
	}
	values := []string{"short plan for the demo", "looks right", "plan of attempt"}
	cas := filepath.Join(t.TempDir(), "cas")
	out, errOut, code = gogol(t, dir, "cassette", "export", id, cas, "--scrub", values[0], "--scrub", values[1], "--scrub", values[2], "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Scrubbed 3 values from prompts, stdout, stderr and check output") {
		t.Fatalf("export: %d\n%s\n%s", code, out, errOut)
	}
	if !regexp.MustCompile(`a --scrub value still occurs in blobs/[0-9a-f]+`).MatchString(errOut) {
		t.Errorf("the blob holding a value is not named:\n%s", errOut)
	}
	var placeholders int
	filepath.WalkDir(filepath.Join(cas, "attempts"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch d.Name() {
		case "prompt.md", "stdout.log", "stderr.log":
			b := fileText(t, p)
			for _, v := range values {
				if strings.Contains(b, v) {
					t.Errorf("%s still holds %q", p, v)
				}
			}
			placeholders += strings.Count(b, "@@GOGOL_SCRUBBED@@")
		}
		return nil
	})
	if placeholders < 2 {
		t.Errorf("%d placeholders written", placeholders)
	}
	if !strings.Contains(fileText(t, filepath.Join(cas, "cassette.json")), `"scrubbed": 3`) {
		t.Error("the manifest does not count the scrubbed values")
	}

	plain := filepath.Join(t.TempDir(), "plain")
	if _, _, code := gogol(t, dir, "cassette", "export", id, plain, "--state-dir", state); code != 0 || strings.Contains(fileText(t, filepath.Join(plain, "cassette.json")), "scrubbed") {
		t.Error("an export without --scrub records scrubbing")
	}

	noAgent()
	out, errOut, code = gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "match the recording") {
		t.Fatalf("replay of the scrubbed cassette: %d\n%s\n%s", code, out, errOut)
	}
}

// "Logs show the history of an attempt": the block of a
// retried attempt as sent, the failure note of a failed one, neither for a
// first attempt that succeeded, and a note replaced by a link not shown.
func TestLogsShowHistory(t *testing.T) {
	t.Parallel()
	dir, state, _ := replayProject(t)
	out, errOut, code := gogol(t, dir, "run", "examples/replay.yaml", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	logs := func(task, n string) string {
		l, _, _ := gogol(t, dir, "logs", id, task, "--attempt", n, "--state-dir", state)
		return l
	}
	l := logs("build", "2")
	block := regexp.MustCompile(`(?s)==> earlier attempts \(as sent in the prompt\) <==\n--- gogol: earlier attempts of this task ---\n.*check built: failed.*--- end of gogol block ---\n`)
	if !block.MatchString(l) || strings.Contains(l, "==> failure note <==") {
		t.Errorf("attempt 2:\n%s", l)
	}
	l = logs("build", "1")
	if !regexp.MustCompile(`==> failure note <==\n## attempt 1 \(iteration 1\): succeeded, class unmet\n`).MatchString(l) || strings.Contains(l, "==> earlier attempts") {
		t.Errorf("attempt 1:\n%s", l)
	}
	if l := logs("plan", "1"); strings.Contains(l, "==> failure note") || strings.Contains(l, "==> earlier attempts") {
		t.Errorf("plan:\n%s", l)
	}

	note := filepath.Join(state, "runs", id, "artifacts", "build", "notes", "failure", "attempt-1.txt")
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("do not show\n"), 0o600)
	os.Remove(note)
	if err := os.Symlink(secret, note); err != nil {
		t.Fatal(err)
	}
	if l := logs("build", "1"); strings.Contains(l, "do not show") || !strings.Contains(l, "(the failure note is not a regular file: not shown)") {
		t.Errorf("linked note:\n%s", l)
	}
}
