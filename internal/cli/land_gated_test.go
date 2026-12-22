//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gogol-ai/gogol/internal/sandbox"
)

// Squash and merge landings through the CLI and the real gate.

var (
	sandboxProbe   sync.Once
	sandboxProbeOK bool
)

// gateSandboxNote is what status adds after a gate's verdict when the gate
// could not sandbox its checks: inside a sandbox (nesting is unavailable) or
// on a machine without one.
func gateSandboxNote(t *testing.T) string {
	t.Helper()
	sandboxProbe.Do(func() { sandboxProbeOK = sandbox.Check() == nil })
	if sandboxProbeOK {
		return ""
	}
	return ", gate unsandboxed: no sandbox available"
}

// gatedProject is verifyProject whose implement task has a second check
// that fails once a file named broken exists.
func gatedProject(t *testing.T) (dir, state string) {
	t.Helper()
	dir, state = verifyProject(t)
	wf := filepath.Join(dir, "ci", "wf.yaml")
	data, _ := os.ReadFile(wf)
	body := strings.Replace(string(data), `      - {name: tests, command: "sh test.sh"}`,
		"      - {name: tests, command: \"sh test.sh\"}\n      - {name: clean, command: \"test ! -e broken\"}", 1)
	if err := os.WriteFile(wf, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	opCommit(t, dir, "clean check")
	return dir, state
}

func gatedRunID(t *testing.T, dir, state string) string {
	t.Helper()
	out, errOut, code := gogol(t, dir, "run", "ci/wf.yaml", "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	return landRunID(t, out)
}

func TestLandSquashCommand(t *testing.T) {
	t.Parallel()
	dir, state := gatedProject(t)
	id := gatedRunID(t, dir, state)
	os.WriteFile(filepath.Join(dir, "other.txt"), []byte("op\n"), 0o644)
	opCommit(t, dir, "op")
	head := git(t, dir, "rev-parse", "main")
	tip := git(t, dir, "rev-parse", "gogol/"+id)

	_, errOut, code := gogol(t, dir, "land", id, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "gogol land "+id+" --squash") || !strings.Contains(errOut, "gogol land "+id+" --merge") {
		t.Fatalf("ff with a moved base: %d %s", code, errOut)
	}
	out, errOut, code := gogol(t, dir, "land", id, "--squash", "--state-dir", state)
	if code != 0 {
		t.Fatalf("squash: %d\n%s\n%s", code, out, errOut)
	}
	main := git(t, dir, "rev-parse", "main")
	for _, want := range []string{
		"Gate:      verified run at branch tip " + tip[:12] + " (2 reproduced); candidate " + main[:12] + " on main: 2 reproduced   Sandbox: ",
		"Landed run " + id + " into main by squash: " + head[:7] + ".." + main[:7] + " (1 squash commit of gogol/" + id + " at " + tip[:7] + ")",
		"Journal: ", "gogol worktree remove " + id} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if got := git(t, dir, "log", "-1", "--format=%P|%an|%B", "main"); !strings.HasPrefix(got, head+"|gogol|gogol: squash run "+id) ||
		!strings.Contains(got, "Gogol-Run: "+id) || !strings.Contains(got, "Gogol-Kind: squash") || !strings.Contains(got, "Gogol-Tree-SHA256: ") {
		t.Errorf("squash commit: %s", got)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "Landed:   into main at "+main[:7]+" (squash, gate verified"+gateSandboxNote(t)+"), ") ||
		!strings.Contains(st, "Verified: verified at "+main[:12]+" (land gate candidate) (2 reproduced; candidate: 2 reproduced), ") {
		t.Errorf("status:\n%s", st)
	}
	if out, _, code := gogol(t, dir, "land", id, "--merge", "--state-dir", state); code != 0 || !strings.Contains(out, "already landed into main at "+main[:7]) ||
		!strings.Contains(out, "by squash") {
		t.Errorf("again: %d %s", code, out)
	}
	// A path the run changed changed again on main: the record still proves it.
	os.WriteFile(filepath.Join(dir, "impl.txt"), []byte("changed on main\n"), 0o644)
	opCommit(t, dir, "again")
	out, errOut, code = gogol(t, dir, "worktree", "remove", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Deleted branch gogol/"+id+" (landed into main by squash at "+main[:7]+")") || hasBranch(t, dir, "gogol/"+id) {
		t.Errorf("remove: %d %s %s", code, out, errOut)
	}
	out, errOut, code = gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "landed commit "+tip[:12]) {
		t.Errorf("verify after the squash: %d\n%s\n%s", code, out, errOut)
	}
}

func TestLandGateFailureAndOverride(t *testing.T) {
	t.Parallel()
	dir, state := gatedProject(t)
	id := gatedRunID(t, dir, state)
	os.WriteFile(filepath.Join(dir, "broken"), []byte("b\n"), 0o644)
	opCommit(t, dir, "break")
	head := git(t, dir, "rev-parse", "main")
	tip := git(t, dir, "rev-parse", "gogol/"+id)
	out, errOut, code := gogol(t, dir, "land", id, "--merge", "--state-dir", state)
	if code != 2 || !strings.Contains(out, "Candidate checks on ") || !strings.Contains(out, "diverged") || !strings.Contains(out, "Journal: ") ||
		!strings.Contains(errOut, "gogol: land "+id+" refused: the gate did not pass: run verified (2 reproduced); candidate ") ||
		!strings.Contains(errOut, "candidate: task implement, check clean: diverged") || !strings.Contains(errOut, "logs/candidate.implement.clean.") ||
		!strings.Contains(errOut, "gogol land "+id+" --merge --accept-unverified --reason <text>") {
		t.Fatalf("gate failure: %d\n%s\n%s", code, out, errOut)
	}
	if git(t, dir, "rev-parse", "main") != head || git(t, dir, "rev-parse", "gogol/"+id) != tip {
		t.Fatal("a refused gate moved something")
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "Verified: mismatch at ") || !strings.Contains(st, "(land gate candidate)") || strings.Contains(st, "Landed:") {
		t.Errorf("status after the refusal:\n%s", st)
	}
	out, errOut, code = gogol(t, dir, "land", id, "--merge", "--accept-unverified", "--reason", "main is red, fixing in #12", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Gate:      overridden: verified run at branch tip") ||
		!strings.Contains(out, "Landed run "+id+" into main by merge: ") || !strings.Contains(out, `Gate overridden with --accept-unverified: "main is red, fixing in #12"`) {
		t.Fatalf("override: %d\n%s\n%s", code, out, errOut)
	}
	if got := git(t, dir, "log", "-1", "--format=%P", "main"); got != head+" "+tip {
		t.Errorf("merge parents %s", got)
	}
	if msg := git(t, dir, "log", "-1", "--format=%B", "main"); strings.Contains(msg, "red") {
		t.Errorf("reason in the commit: %s", msg)
	}
	st, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "(merge, gate overridden"+gateSandboxNote(t)+"), ") {
		t.Errorf("status:\n%s", st)
	}
	db := stateDB(t, state)
	var payload string
	if err := db.QueryRow(`SELECT payload FROM execution_events WHERE run_id = ? AND type = 'run.landed'`, id).Scan(&payload); err != nil ||
		!strings.Contains(payload, `"reason":"main is red, fixing in #12"`) || !strings.Contains(payload, `"accepted_unverified":true`) ||
		!strings.Contains(payload, `"overridden":true`) {
		t.Errorf("event %s %v", payload, err)
	}
}

func TestListShowsLandMode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string // extra land arguments
		brk  bool     // make the gate fail before landing
		move bool     // move main so a fast-forward is impossible
		want string
	}{
		{"squash", []string{"--squash"}, false, true, "succeeded (landed, squash)"},
		{"merge", []string{"--merge"}, false, true, "succeeded (landed, merge)"},
		{"squash gate overridden", []string{"--squash", "--accept-unverified", "--reason", "main is red"}, true, true,
			"succeeded (landed, squash, gate overridden)"},
		{"fast-forward", nil, false, false, "succeeded (landed)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir, state := gatedProject(t)
			id := gatedRunID(t, dir, state)
			if c.move {
				os.WriteFile(filepath.Join(dir, "other.txt"), []byte("op\n"), 0o644)
				opCommit(t, dir, "op")
			}
			if c.brk {
				os.WriteFile(filepath.Join(dir, "broken"), []byte("b\n"), 0o644)
				opCommit(t, dir, "break")
			}
			args := append([]string{"land", id}, c.args...)
			args = append(args, "--state-dir", state)
			if out, errOut, code := gogol(t, dir, args...); code != 0 {
				t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
			}
			list, errOut, code := gogol(t, dir, "list", "--state-dir", state)
			if code != 0 {
				t.Fatalf("list: %d\n%s\n%s", code, list, errOut)
			}
			var row string
			for _, line := range strings.Split(list, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), id) {
					row = line
				}
			}
			if row == "" {
				t.Fatalf("no row for %s in:\n%s", id, list)
			}
			if !strings.Contains(row, c.want) {
				t.Errorf("row %q lacks %q", row, c.want)
			}
			if c.want == "succeeded (landed)" && strings.Contains(row, "landed,") {
				t.Errorf("fast-forward row %q names a mode", row)
			}
		})
	}
}

func TestLandConflictCommand(t *testing.T) {
	t.Parallel()
	dir, state := gatedProject(t)
	id := gatedRunID(t, dir, state)
	os.WriteFile(filepath.Join(dir, "impl.txt"), []byte("mine\n"), 0o644)
	opCommit(t, dir, "mine")
	head := git(t, dir, "rev-parse", "main")
	out, errOut, code := gogol(t, dir, "land", id, "--squash", "--state-dir", state)
	if code != 2 || out != "" || !strings.Contains(errOut, "conflicts in 1 path: impl.txt") || !strings.Contains(errOut, "gogol does not resolve conflicts") {
		t.Errorf("conflict: %d\n%s\n%s", code, out, errOut)
	}
	if git(t, dir, "rev-parse", "main") != head || git(t, dir, "status", "--porcelain") != "" {
		t.Error("a conflict changed the checkout")
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(st, "Verified:") {
		t.Errorf("a conflict recorded a verification:\n%s", st)
	}
}

func TestLandOverrideRefused(t *testing.T) {
	t.Parallel()
	t.Run("broken chain", func(t *testing.T) {
		dir, state := gatedProject(t)
		id := gatedRunID(t, dir, state)
		os.WriteFile(filepath.Join(dir, "broken"), []byte("b\n"), 0o644)
		opCommit(t, dir, "break")
		head := git(t, dir, "rev-parse", "main")
		db := stateDB(t, state)
		if _, err := db.Exec(`UPDATE execution_events SET payload = replace(payload, '"attempt":1', '"attempt":1,"x":1') WHERE run_id = ? AND type = 'task.succeeded'`, id); err != nil {
			t.Fatal(err)
		}
		_, errOut, code := gogol(t, dir, "land", id, "--squash", "--accept-unverified", "--reason", "x", "--state-dir", state)
		if code != 2 || !strings.Contains(errOut, "the journal's chain is broken") || !strings.Contains(errOut, "(not overridable)") ||
			git(t, dir, "rev-parse", "main") != head {
			t.Errorf("%d %s", code, errOut)
		}
	})
	t.Run("definition mismatch", func(t *testing.T) {
		dir, state := gatedProject(t)
		id := gatedRunID(t, dir, state)
		os.WriteFile(filepath.Join(dir, "broken"), []byte("b\n"), 0o644)
		opCommit(t, dir, "break")
		head := git(t, dir, "rev-parse", "main")
		data, _ := os.ReadFile(filepath.Join(dir, "ci", "wf.yaml"))
		other := filepath.Join(t.TempDir(), "wf.yaml")
		os.WriteFile(other, []byte(strings.Replace(string(data), "sh test.sh", "sh test.sh && true", 1)), 0o644)
		_, errOut, code := gogol(t, dir, "land", id, "--merge", "--workflow", other, "--accept-unverified", "--reason", "x", "--state-dir", state)
		if code != 2 || !strings.Contains(errOut, "definition") || !strings.Contains(errOut, "--accept-unverified covers only") ||
			git(t, dir, "rev-parse", "main") != head {
			t.Errorf("%d %s", code, errOut)
		}
	})
	t.Run("no trusted workflow", func(t *testing.T) {
		dir, wf, state := landProject(t, true)
		out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
		id := landRunID(t, out)
		os.WriteFile(filepath.Join(dir, "other.txt"), []byte("op\n"), 0o644)
		opCommit(t, dir, "op")
		_, errOut, code := gogol(t, dir, "land", id, "--squash", "--state-dir", state)
		if code != 2 || !strings.Contains(errOut, "--workflow") || !strings.Contains(errOut, "the gate cannot verify the run") {
			t.Errorf("%d %s", code, errOut)
		}
	})
}

func TestLandUsageErrors(t *testing.T) {
	t.Parallel()
	dir, state := gatedProject(t)
	id := gatedRunID(t, dir, state)
	head, tip := git(t, dir, "rev-parse", "main"), git(t, dir, "rev-parse", "gogol/"+id)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--squash", "--merge"}, "--squash and --merge exclude each other"},
		{[]string{"--accept-unverified", "--reason", "x"}, "--accept-unverified needs --squash or --merge"},
		{[]string{"--squash", "--accept-unverified"}, "--accept-unverified needs --reason"},
		{[]string{"--squash", "--reason", "x"}, "--reason needs --accept-changes or --accept-unverified"},
		{[]string{"--merge", "--accept-changes", "--reason", "typo"}, "--accept-changes cannot be combined with --squash or --merge"},
		{[]string{"--workflow", "ci/wf.yaml"}, "--workflow needs --squash or --merge"},
		{[]string{"--rebase"}, "rebase"},
	} {
		_, errOut, code := gogol(t, dir, append(append([]string{"land", id}, c.args...), "--state-dir", state)...)
		if code != 2 || !strings.Contains(errOut, c.want) || !strings.Contains(errOut, "gogol land") {
			t.Errorf("%v: %d %s", c.args, code, errOut)
		}
	}
	if git(t, dir, "rev-parse", "main") != head || git(t, dir, "rev-parse", "gogol/"+id) != tip {
		t.Error("a usage error changed something")
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(st, "Verified:") || strings.Contains(st, "Landed:") {
		t.Errorf("a usage error recorded something:\n%s", st)
	}
}

func TestLandSquashLeftoversCommand(t *testing.T) {
	t.Parallel()
	dir, state := verifyProject(t)
	wf := filepath.Join(dir, "ci", "wf.yaml")
	data, _ := os.ReadFile(wf)
	os.WriteFile(wf, append(data, []byte("  - {id: notes, executor: shell, command: \"printf 'n\\n' > notes.txt\", depends_on: [implement]}\n")...), 0o644)
	opCommit(t, dir, "notes")
	id := gatedRunID(t, dir, state)
	os.WriteFile(filepath.Join(dir, "other.txt"), []byte("op\n"), 0o644)
	opCommit(t, dir, "op")
	out, errOut, code := gogol(t, dir, "land", id, "--squash", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Gate:      verified run at snapshot ") || !strings.Contains(out, "Committed leftover changes on gogol/"+id) {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	l := git(t, dir, "rev-parse", "gogol/"+id)
	if !strings.Contains(out, "(1 squash commit of gogol/"+id+" at "+l[:7]+")") || git(t, dir, "show", "main:notes.txt") != "n" ||
		git(t, worktreeOf(state, id), "status", "--porcelain") != "" {
		t.Errorf("leftovers:\n%s", out)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "(squash, gate verified"+gateSandboxNote(t)+", land commit "+l[:7]+"), ") {
		t.Errorf("status:\n%s", st)
	}
}
