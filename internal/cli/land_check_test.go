//go:build unix

package cli_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/guard"
)

// gogol land --check, --into and --require-tree through the CLI.

// repoState is what a check must leave as it was.
func repoState(t *testing.T, dir, id string) string {
	t.Helper()
	return strings.Join([]string{git(t, dir, "rev-parse", "HEAD"), git(t, dir, "symbolic-ref", "HEAD"), git(t, dir, "status", "--porcelain"),
		git(t, dir, "rev-parse", "gogol/"+id), git(t, dir, "write-tree")}, "|")
}

func TestLandCheckFastForwardCommand(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, false)
	out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	id := landRunID(t, out)
	wt := worktreeOf(state, id)
	before, wtBefore := repoState(t, dir, id), git(t, wt, "status", "--porcelain")
	if wtBefore == "" {
		t.Fatal("the run left no uncommitted change")
	}
	head, tip := git(t, dir, "rev-parse", "main"), git(t, dir, "rev-parse", "gogol/"+id)
	out, errOut, code := gogol(t, dir, "land", id, "--check", "--state-dir", state)
	if code != 0 {
		t.Fatalf("check: %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{"Check: run " + id + " would land into main by fast-forward: " + head[:7] + ".." + tip[:7] +
		", after committing leftover changes (1 path) on gogol/" + id, "Nothing was landed", "Journal: "} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if after := repoState(t, dir, id); after != before || git(t, wt, "status", "--porcelain") != wtBefore {
		t.Errorf("the check changed something:\n%s\n%s", before, after)
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(st, "Landed:") {
		t.Errorf("status after a check:\n%s", st)
	}

	// Bound to a target.
	for _, tc := range []struct {
		into string
		want []string
	}{
		{"release", []string{"is on main, not on release"}},
		{"main@" + strings.Repeat("1", 40), []string{head, strings.Repeat("1", 40)}},
	} {
		_, errOut, code := gogol(t, dir, "land", id, "--check", "--into", tc.into, "--state-dir", state)
		if code != 2 {
			t.Errorf("--into %s: %d %s", tc.into, code, errOut)
		}
		for _, want := range tc.want {
			if !strings.Contains(errOut, want) {
				t.Errorf("--into %s lacks %q: %s", tc.into, want, errOut)
			}
		}
	}
	for _, args := range [][]string{{"--into", "main@abc123"}, {"--into", "@" + head}, {"--require-tree", "sub"},
		{"--require-tree", "sub=abc123"}, {"--require-tree", "=" + strings.Repeat("a", 64)},
		{"--require-snapshot", "sub"}, {"--require-snapshot", "sub=abc123"}, {"--require-snapshot", "=" + strings.Repeat("a", 64)}} {
		_, errOut, code := gogol(t, dir, append([]string{"land", id, "--state-dir", state}, args...)...)
		if code != 2 || !strings.Contains(errOut, "usage: gogol land") {
			t.Errorf("%v: %d %s", args, code, errOut)
		}
	}
	_, errOut, code = gogol(t, dir, "land", id, "--require-tree", "gone="+strings.Repeat("a", 64), "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, filepath.Join(dir, "gone")) || !strings.Contains(errOut, "cannot be hashed") {
		t.Errorf("missing directory: %d %s", code, errOut)
	}
	// A directory that is not a snapshot is refused, never hashed instead.
	_, errOut, code = gogol(t, dir, "land", id, "--require-snapshot", "."+"="+strings.Repeat("a", 64), "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "is not a snapshot") {
		t.Errorf("not a snapshot: %d %s", code, errOut)
	}
	if after := repoState(t, dir, id); after != before {
		t.Errorf("a refused landing changed something:\n%s\n%s", before, after)
	}

	// The landing, bound to the branch and commit that were checked.
	out, errOut, code = gogol(t, dir, "land", id, "--into", "main@"+head, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Landed run "+id+" into main by fast-forward") {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	out, _, code = gogol(t, dir, "land", id, "--check", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "already landed into main") {
		t.Errorf("check of a landed run: %d %s", code, out)
	}
}

func TestLandCheckRefusedCommand(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, false)
	out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	id := landRunID(t, out)
	if out, errOut, code := gogol(t, dir, "land", id, "--check", "--state-dir", state); code != 0 {
		t.Fatalf("check: %d\n%s\n%s", code, out, errOut)
	}
	// The branch moves after a passed check: the landing is refused as it
	// would be without the check, and so is another check.
	os.WriteFile(filepath.Join(dir, "other.txt"), []byte("op\n"), 0o644)
	opCommit(t, dir, "op")
	before := repoState(t, dir, id)
	for _, args := range [][]string{{"land", id}, {"land", id, "--check"}} {
		_, errOut, code := gogol(t, dir, append(args, "--state-dir", state)...)
		if code != 2 || !strings.Contains(errOut, "gogol: land "+id+" refused: ") || !strings.Contains(errOut, "gogol land "+id+" --squash") {
			t.Errorf("%v: %d %s", args, code, errOut)
		}
	}
	if after := repoState(t, dir, id); after != before {
		t.Errorf("changed:\n%s\n%s", before, after)
	}
}

func TestLandCheckSquashCommand(t *testing.T) {
	t.Parallel()
	dir, state := gatedProject(t)
	id := gatedRunID(t, dir, state)
	os.WriteFile(filepath.Join(dir, "other.txt"), []byte("op\n"), 0o644)
	opCommit(t, dir, "op")
	head, tip := git(t, dir, "rev-parse", "main"), git(t, dir, "rev-parse", "gogol/"+id)
	before := repoState(t, dir, id)
	verified := func() int {
		t.Helper()
		out, _, _ := gogol(t, dir, "journal", id, "--state-dir", state)
		m := regexp.MustCompile(`ok: (\d+) events`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("journal: %s", out)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	n := verified()

	out, errOut, code := gogol(t, dir, "land", id, "--squash", "--check", "--into", "main@"+head, "--state-dir", state)
	if code != 0 {
		t.Fatalf("check: %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{"Gate:      verified run at branch tip " + tip[:12] + " (2 reproduced); candidate ", " on main: 2 reproduced   Sandbox: ",
		"Check: run " + id + " would land into main at " + head[:7] + " by squash", "Nothing was landed", "Journal: "} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if after := repoState(t, dir, id); after != before {
		t.Errorf("the check changed something:\n%s\n%s", before, after)
	}
	if verified() <= n {
		t.Error("the gate of the check was not recorded")
	}
	n = verified()

	// Unconfined, as a landing says it.
	out, errOut, code = gogol(t, dir, "land", id, "--squash", "--check", "--no-sandbox", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Sandbox: none (--no-sandbox)") {
		t.Fatalf("unconfined check: %d\n%s\n%s", code, out, errOut)
	}
	n2 := verified()

	// The landing runs its own gate.
	out, errOut, code = gogol(t, dir, "land", id, "--squash", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Gate:      verified run") || !strings.Contains(out, "Landed run "+id+" into main by squash") {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	// The gate's verification and the landing itself.
	if verified() < n2+2 || n2 <= n {
		t.Error("the landing did not run and record its own gate")
	}
}

// A check re-run by the gate writes into a directory whose tree is
// required: nothing is moved.
func TestLandRequireTreeChangedByGate(t *testing.T) {
	t.Parallel()
	dir, state := verifyProject(t)
	dep := t.TempDir()
	if real, err := filepath.EvalSymlinks(dep); err == nil {
		dep = real
	}
	os.WriteFile(filepath.Join(dep, "lib.txt"), []byte("lib\n"), 0o644)
	git(t, dep, "init", "-q", "-b", "main")
	opCommit(t, dep, "init")
	wf := filepath.Join(dir, "ci", "wf.yaml")
	data, _ := os.ReadFile(wf)
	body := strings.Replace(string(data), `command: "sh test.sh"`, `command: "sh test.sh && mktemp `+dep+`/by-check.XXXXXX >/dev/null"`, 1)
	if body == string(data) {
		t.Fatal("the workflow's check was not found")
	}
	if err := os.WriteFile(wf, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	opCommit(t, dir, "a check that writes outside")
	id := gatedRunID(t, dir, state)
	hash := func() string {
		t.Helper()
		s, err := guard.Scan(context.Background(), dep, "")
		if err != nil {
			t.Fatal(err)
		}
		return s.Hash()
	}
	required := hash()
	before := repoState(t, dir, id)
	for _, extra := range [][]string{{"--check"}, nil} {
		args := append([]string{"land", id, "--squash", "--no-sandbox", "--require-tree", dep + "=" + required, "--state-dir", state}, extra...)
		out, errOut, code := gogol(t, dir, args...)
		if code != 2 || !strings.Contains(errOut, dep) || !strings.Contains(errOut, required) || !strings.Contains(errOut, hash()) {
			t.Fatalf("%v: %d\n%s\n%s", extra, code, out, errOut)
		}
		if after := repoState(t, dir, id); after != before {
			t.Errorf("%v changed something:\n%s\n%s", extra, before, after)
		}
		required = hash()
	}
	// A relative directory that hashes as required at the moment it is
	// looked at: a fast-forward runs no check.
	rel, err := filepath.Rel(dir, dep)
	if err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, dir, "land", id, "--require-tree", rel+"="+required, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Landed run "+id+" into main by fast-forward") {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
}
