//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// landProject is a committed repository whose workflow wf.yaml has a
// guarded shell task (a run commit) and, unless guardedOnly, a
// non-exclusive one (an uncommitted change). No git identity exists
// anywhere: land needs none.
func landProject(t *testing.T, guardedOnly bool) (dir, wf, state string) {
	t.Helper()
	isolateGit(t)
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	body := `version: v1
name: land
tasks:
  - {id: build, executor: shell, command: "printf 'built\n' > build.txt", writes: ["build.txt"]}
`
	if !guardedOnly {
		body += `  - {id: notes, executor: shell, command: "printf 'notes\n' > notes.txt", depends_on: [build]}
`
	}
	wf = writeWF(t, dir, body)
	for p, c := range map[string]string{".gitignore": "state/\nwf.yaml\n", "a.txt": "a\n", "sub/b.txt": "b\n"} {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.name=op", "-c", "user.email=op@example.com", "commit", "-q", "-m", "init")
	return dir, wf, filepath.Join(dir, "state")
}

func landRunID(t *testing.T, out string) string {
	t.Helper()
	m := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no run id in %q", out)
	}
	return m[1]
}

func opCommit(t *testing.T, dir, msg string) {
	t.Helper()
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.name=op", "-c", "user.email=op@example.com", "commit", "-q", "-m", msg)
}

func TestLandCommand(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, false)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	review := strings.Index(out, "review with:")
	if hint := strings.Index(out, "land with: gogol land "+id); hint < 0 || hint < review {
		t.Errorf("no land hint after the review hint:\n%s", out)
	}
	if out, _, _ := gogol(t, dir, "status", id, "--state-dir", state); !strings.Contains(out, "land with: gogol land "+id) || strings.Contains(out, "Landed:") {
		t.Errorf("status before landing:\n%s", out)
	}
	wt := worktreeOf(state, id)
	os.WriteFile(filepath.Join(wt, "notes.txt"), []byte("edited by hand\n"), 0o644)
	_, errOut, code = gogol(t, dir, "land", id, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "gogol: land "+id+" refused: the tree changed") ||
		!strings.Contains(errOut, "gogol land "+id+" --accept-changes --reason <text>") {
		t.Fatalf("changed tree: %d %s", code, errOut)
	}
	if _, errOut, code = gogol(t, dir, "land", id, "--accept-changes", "--state-dir", state); code != 2 || !strings.Contains(errOut, "needs --reason") {
		t.Errorf("accept without reason: %d %s", code, errOut)
	}
	base := git(t, dir, "rev-parse", "main")
	out, errOut, code = gogol(t, dir, "land", id, "--accept-changes", "--reason", "fixed a typo", "--state-dir", state)
	if code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	tip := git(t, dir, "rev-parse", "main")
	for _, want := range []string{"Committed leftover changes on gogol/" + id + ": " + tip[:7] + " (1 path, tree ",
		"accepted (anchor ", "Landed run " + id + " into main by fast-forward: " + base[:7] + ".." + tip[:7] + " (1 run commit, 1 land commit)",
		"gogol worktree remove " + id} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if got := git(t, dir, "show", "main:notes.txt"); got != "edited by hand" {
		t.Errorf("landed notes.txt: %q", got)
	}
	if got := git(t, dir, "log", "-1", "--format=%an|%B", "main"); !strings.Contains(got, "gogol|gogol: land run "+id) || !strings.Contains(got, "Gogol-Kind: land") {
		t.Errorf("land commit: %s", got)
	}
	out, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(out, "Landed:   into main at "+tip[:7]+" (fast-forward, land commit "+tip[:7]+"), ") || strings.Contains(out, "land with:") {
		t.Errorf("status after landing:\n%s", out)
	}
	out, _, code = gogol(t, dir, "land", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "already landed into main at "+tip[:7]) {
		t.Errorf("second land: %d %s", code, out)
	}
	out, errOut, code = gogol(t, dir, "worktree", "remove", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Deleted branch gogol/"+id+" (landed into main at "+tip[:7]+")") {
		t.Errorf("remove: %d %s %s", code, out, errOut)
	}
	if hasBranch(t, dir, "gogol/"+id) || exists(wt) {
		t.Error("branch or worktree left")
	}
}

func TestLandCommandRefusals(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, false)
	out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	id := landRunID(t, out)
	if _, errOut, code := gogol(t, dir, "land", "--state-dir", state); code != 2 || !strings.Contains(errOut, "usage: gogol land") {
		t.Errorf("no run id: %d %s", code, errOut)
	}
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("mine\n"), 0o644)
	if _, errOut, code := gogol(t, dir, "land", id, "--state-dir", state); code != 2 || !strings.Contains(errOut, "refused: tracked files") || !strings.Contains(errOut, "a.txt") {
		t.Errorf("dirty: %d %s", code, errOut)
	}
	git(t, dir, "checkout", "--", "a.txt")
	git(t, dir, "switch", "-q", "--detach")
	if _, errOut, code := gogol(t, dir, "land", id, "--state-dir", state); code != 2 || !strings.Contains(errOut, "detached") {
		t.Errorf("detached: %d %s", code, errOut)
	}
	git(t, dir, "switch", "-q", "main")
	os.WriteFile(filepath.Join(dir, "op.txt"), []byte("op\n"), 0o644)
	opCommit(t, dir, "op")
	_, errOut, code := gogol(t, dir, "land", id, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "the base moved") || !strings.Contains(errOut, "git merge gogol/"+id) {
		t.Errorf("base moved: %d %s", code, errOut)
	}
	if hasBranch(t, dir, "gogol/"+id) && git(t, dir, "rev-list", "--count", "main..gogol/"+id) != "1" {
		t.Error("a land commit was made by a refused land")
	}
}

func TestLandFromSubdirectory(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, false)
	out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	id := landRunID(t, out)
	sub := filepath.Join(dir, "sub")
	// Default state lookup from another directory finds no runs.
	if _, errOut, code := gogol(t, sub, "land", id); code != 1 || !strings.Contains(errOut, "no gogol runs recorded") ||
		!strings.Contains(errOut, "run gogol where the run started, or name its state with --state-dir") {
		t.Errorf("default state: %d %s", code, errOut)
	}
	if out, errOut, code := gogol(t, sub, "land", id, "--state-dir", state); code != 0 || !strings.Contains(out, "Landed run") {
		t.Errorf("from a subdirectory: %d %s %s", code, out, errOut)
	}
}

func TestLandNoLineForFailedOrPlainRuns(t *testing.T) {
	t.Parallel()
	dir, _, state := landProject(t, false)
	failing := writeWF(t, dir, "version: v1\nname: f\ntasks:\n  - {id: a, executor: shell, command: \"false\"}\n")
	out, _, _ := gogol(t, dir, "run", failing, "--worktree", "--state-dir", state)
	id := landRunID(t, out)
	if strings.Contains(out, "land with") {
		t.Errorf("hint after a failed run:\n%s", out)
	}
	if out, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(out, "Landed:") || strings.Contains(out, "land with") {
		t.Errorf("status of a failed run:\n%s", out)
	}
	plain := writeWF(t, dir, "version: v1\nname: p\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ = gogol(t, dir, "run", plain, "--state-dir", state)
	id = landRunID(t, out)
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(out+st, "land with") || strings.Contains(st, "Landed:") {
		t.Errorf("plain run:\n%s\n%s", out, st)
	}
	if _, errOut, code := gogol(t, dir, "land", id, "--state-dir", state); code != 2 || !strings.Contains(errOut, "did not run in a worktree") {
		t.Errorf("land a plain run: %d %s", code, errOut)
	}
}

func TestWorktreeRemoveAfterSquashMerge(t *testing.T) {
	t.Parallel()
	for _, changed := range []bool{false, true} {
		dir, wf, state := landProject(t, true)
		out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
		id := landRunID(t, out)
		git(t, dir, "merge", "--squash", "-q", "gogol/"+id)
		opCommit(t, dir, "squash")
		if changed {
			os.WriteFile(filepath.Join(dir, "build.txt"), []byte("changed on main\n"), 0o644)
			opCommit(t, dir, "change")
		}
		head := git(t, dir, "rev-parse", "main")
		out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--state-dir", state)
		if code != 0 {
			t.Fatalf("remove: %d %s %s", code, out, errOut)
		}
		if !changed {
			if !strings.Contains(out, "Deleted branch gogol/"+id+" (its 1 changed paths have the same content in main at "+head[:7]+"; e.g. squash-merged)") || hasBranch(t, dir, "gogol/"+id) {
				t.Errorf("squash-merged: %s", out)
			}
			continue
		}
		if !strings.Contains(out, "Kept branch gogol/"+id+": not merged into main at "+head[:7]+", not landed, and 1 of the 1 paths it changed differ there: build.txt") ||
			!strings.Contains(out, "git branch -D gogol/"+id) || !hasBranch(t, dir, "gogol/"+id) {
			t.Errorf("changed after squash: %s", out)
		}
	}
}

func TestWorktreeRemoveUnmergedKept(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, true)
	out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	id := landRunID(t, out)
	out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Kept branch gogol/"+id) || !strings.Contains(out, "build.txt") || !strings.Contains(out, "git branch -D gogol/"+id) || !hasBranch(t, dir, "gogol/"+id) {
		t.Errorf("%d %s %s", code, out, errOut)
	}
}

func TestListShowsLandedRuns(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, true)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	landed := landRunID(t, out)
	if out, errOut, code := gogol(t, dir, "land", landed, "--state-dir", state); code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	out, _, _ = gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	unlanded := landRunID(t, out)
	plain := writeWF(t, dir, "version: v1\nname: p\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ = gogol(t, dir, "run", plain, "--state-dir", state)
	noWorktree := landRunID(t, out)

	list, errOut, code := gogol(t, dir, "list", "--state-dir", state)
	if code != 0 {
		t.Fatalf("list: %d\n%s\n%s", code, list, errOut)
	}
	row := func(t *testing.T, id string) string {
		t.Helper()
		for _, line := range strings.Split(list, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), id) {
				return line
			}
		}
		t.Fatalf("no row for %s in:\n%s", id, list)
		return ""
	}
	t.Run("landed", func(t *testing.T) {
		if r := row(t, landed); !strings.Contains(r, "succeeded (landed)") {
			t.Errorf("row %q lacks %q", r, "succeeded (landed)")
		}
	})
	t.Run("not landed", func(t *testing.T) {
		if r := row(t, unlanded); !strings.Contains(r, "succeeded") || strings.Contains(r, "(landed)") {
			t.Errorf("row %q should read plain succeeded", r)
		}
	})
	t.Run("no worktree", func(t *testing.T) {
		if r := row(t, noWorktree); !strings.Contains(r, "succeeded") || strings.Contains(r, "(landed)") {
			t.Errorf("row %q should read plain succeeded", r)
		}
	})
}

func TestHelpListsLand(t *testing.T) {
	out, _, code := inproc(t, "--help")
	if code != 0 || !strings.Contains(out, "gogol land <run-id>") || !strings.Contains(out, "--accept-changes --reason TEXT") {
		t.Errorf("help:\n%s", out)
	}
	for _, want := range []string{"gogol land <run-id> --squash|--merge", "--workflow FILE", "--accept-unverified --reason TEXT",
		"by fast-forward unless --squash or --merge is given", "re-run on the merged tree", "never resolves them", "never rebases, resolves conflicts or pushes",
		"[--require-snapshot DIR=HASH]...", "--require-snapshot DIR=HASH refuses unless DIR is an intact dependency snapshot of a group of that tree, checked against its manifest without git"} {
		if !strings.Contains(strings.Join(strings.Fields(out), " "), want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

// "Land checks a saved journal head": the saved head lands; a
// journal rewritten since (consistently, as a forger would) or broken
// refuses with exit 2 before anything else, changing nothing; a short hash
// is a usage error.
func TestLandExpectHead(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, false)
	out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	forged := landRunID(t, out)
	out, _, _ = gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	good := landRunID(t, out)
	forgedHead, goodHead := journalHead(t, dir, state, forged), journalHead(t, dir, state, good)

	if _, errOut, code := gogol(t, dir, "land", good, "--expect-head", "3f9a", "--state-dir", state); code != 2 || !strings.Contains(errOut, "--expect-head needs the full 64-digit hash") {
		t.Errorf("short hash: %d %s", code, errOut)
	}

	db := stateDB(t, state)
	exec1(t, db, `UPDATE execution_events SET payload = '{"forged":true}' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, forged)
	main := git(t, dir, "rev-parse", "main")
	_, errOut, code := gogol(t, dir, "land", forged, "--expect-head", forgedHead, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "refused: the journal of run "+forged+" is broken") {
		t.Errorf("broken: %d %s", code, errOut)
	}
	forgeChain(t, db, forged)
	_, errOut, code = gogol(t, dir, "land", forged, "--expect-head", strings.ToUpper(forgedHead), "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "saved head "+forgedHead[:12]+" is not in the journal of run "+forged) {
		t.Errorf("rewritten: %d %s", code, errOut)
	}
	if git(t, dir, "rev-parse", "main") != main {
		t.Error("a refused land moved main")
	}

	out, errOut, code = gogol(t, dir, "land", good, "--expect-head", goodHead, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Landed run "+good+" into main by fast-forward") {
		t.Errorf("good head: %d\n%s\n%s", code, out, errOut)
	}
}
