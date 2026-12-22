//go:build unix

package cli_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// verifyProject is a committed repository whose workflow ci/wf.yaml has a
// guarded shell task then a guarded one with a check; the state directory
// is outside it.
func verifyProject(t *testing.T) (dir, state string) {
	t.Helper()
	isolateGit(t)
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	state = t.TempDir()
	if real, err := filepath.EvalSymlinks(state); err == nil {
		state = real
	}
	files := map[string]string{
		"ci/wf.yaml": `version: v1
name: tdd
tasks:
  - {id: tests, executor: shell, command: "printf 'grep -q done impl.txt\n' > test.sh", writes: ["test.sh"]}
  - id: implement
    executor: shell
    depends_on: [tests]
    command: "printf 'done\n' > impl.txt"
    protected_files: ["test.sh"]
    writes: ["impl.txt"]
    checks:
      - {name: tests, command: "sh test.sh"}
`,
		"sub/keep.txt": "k\n",
	}
	for p, c := range files {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "init", "-q", "-b", "main")
	opCommit(t, dir, "init")
	return dir, state
}

func createdPayload(t *testing.T, state, id string) map[string]any {
	t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ev, ok, err := s.LastEvent(context.Background(), id, "run.created")
	if err != nil || !ok {
		t.Fatalf("run.created: %v", err)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(ev.Payload), &m)
	es, err := s.ChainEntries(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if r := journal.Verify(es); !r.OK() {
		t.Errorf("chain of %s: %v", id, r.Break)
	}
	return m
}

// run records where the workflow was read from.
func TestRunRecordsWorkflowSource(t *testing.T) {
	t.Parallel()
	dir, state := verifyProject(t)
	data, _ := os.ReadFile(filepath.Join(dir, "ci", "wf.yaml"))
	out, errOut, code := gogol(t, dir, "run", "ci/wf.yaml", "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	p := createdPayload(t, state, landRunID(t, out))
	sum := sha256hex(data)
	if p["workflow_file"] != "ci/wf.yaml" || p["workflow_file_sha256"] != sum {
		t.Errorf("from the top: %v", p)
	}
	out, errOut, code = gogol(t, filepath.Join(dir, "sub"), "run", "../ci/wf.yaml", "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run from sub: %d\n%s\n%s", code, out, errOut)
	}
	if p := createdPayload(t, state, landRunID(t, out)); p["workflow_file"] != "ci/wf.yaml" || p["workflow_file_sha256"] != sum {
		t.Errorf("from a subdirectory: %v", p)
	}
	// Outside any work tree: only the digest.
	plain := t.TempDir()
	wf := writeWF(t, plain, "version: v1\nname: p\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	wfData, _ := os.ReadFile(wf)
	out, errOut, code = gogol(t, plain, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run outside git: %d\n%s\n%s", code, out, errOut)
	}
	p = createdPayload(t, state, landRunID(t, out))
	if _, ok := p["workflow_file"]; ok || p["workflow_file_sha256"] != sha256hex(wfData) {
		t.Errorf("outside a work tree: %v", p)
	}
}

func TestVerifyCommand(t *testing.T) {
	t.Parallel()
	dir, state := verifyProject(t)
	out, errOut, code := gogol(t, dir, "run", "ci/wf.yaml", "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	head := regexp.MustCompile(`Journal: \d+ events, head ([0-9a-f]{64})`).FindStringSubmatch(out)
	if head == nil {
		t.Fatalf("no journal head:\n%s", out)
	}
	if out, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(out, "Verified:") {
		t.Errorf("status before verify:\n%s", out)
	}
	out, errOut, code = gogol(t, dir, "verify", id, "--expect-head", head[1], "--state-dir", state)
	if code != 0 {
		t.Fatalf("verify: %d\n%s\n%s", code, out, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[len(lines)-2], "verify: verified: 1 reproduced (run succeeded)") ||
		!strings.HasPrefix(lines[len(lines)-1], "Journal: ") || !strings.Contains(out, "TASK") || !strings.Contains(out, "(saved head matches)") {
		t.Errorf("verify output:\n%s", out)
	}
	status, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !regexp.MustCompile(`Verified: verified at [0-9a-f]{12} \(1 reproduced\), \d{4}-`).MatchString(status) {
		t.Errorf("status after verify:\n%s", status)
	}
	if strings.Index(status, "Verified:") < strings.Index(status, "Worktree:") {
		t.Errorf("Verified line before the worktree line:\n%s", status)
	}
	listBefore, _, _ := gogol(t, dir, "list", "--state-dir", state)

	// A mismatch: the check's command replaced in the snapshot.
	db := filepath.Join(state, "state.db")
	sqlExec(t, db, `UPDATE workflow_snapshots SET definition = replace(definition, '"command":"sh test.sh"', '"command":"true"')`)
	out, _, code = gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "verify: not verified") || !strings.Contains(out, "definition check tests") {
		t.Errorf("mismatch: %d\n%s", code, out)
	}
	status, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(status, "Verified: mismatch at ") || !strings.Contains(status, "1 definition mismatch") {
		t.Errorf("status after a mismatch:\n%s", status)
	}
	if listAfter, _, _ := gogol(t, dir, "list", "--state-dir", state); listAfter != listBefore {
		t.Errorf("list changed:\n%s\n%s", listBefore, listAfter)
	}

	// Usage and refusals: exit 2.
	for _, args := range [][]string{
		{"verify"},
		{"verify", "nope"},
		{"verify", id, "--expect-head", "abc"},
		{"verify", id, "--task", "nope"},
		{"verify", id, "--at", "no-such-rev"},
	} {
		if _, errOut, code := gogol(t, dir, append(args, "--state-dir", state)...); code != 2 || errOut == "" {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
}

func TestVerifyInUsage(t *testing.T) {
	out, _, code := inproc(t, "--help")
	if code != 0 {
		t.Fatal(code)
	}
	for _, want := range []string{"gogol verify <run-id>", "--workflow FILE", "--expect-head HASH", "--at COMMIT", "--task T",
		"temporary", "never in your checkout or the run's worktree", "trusts neither the state directory nor the run's worktree",
		"For verify: 0 verified, 1 mismatch found", "2 cannot verify"} {
		if !strings.Contains(strings.Join(strings.Fields(out), " "), want) {
			t.Errorf("usage lacks %q", want)
		}
	}
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func sqlExec(t *testing.T, path, q string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// Verify, land, remove the worktree, verify the landed commit; then a
// forged check row on a copy of the state directory.
func TestVerifyAfterLand(t *testing.T) {
	t.Parallel()
	dir, state := verifyProject(t)
	out, errOut, code := gogol(t, dir, "run", "ci/wf.yaml", "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	if out, errOut, code := gogol(t, dir, "land", id, "--state-dir", state); code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	if out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--state-dir", state); code != 0 {
		t.Fatalf("worktree remove: %d\n%s\n%s", code, out, errOut)
	}
	out, errOut, code = gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Target:    landed commit") {
		t.Fatalf("verify after land: %d\n%s\n%s", code, out, errOut)
	}
	// A copy of the state directory with a check row edited.
	copyState := filepath.Join(t.TempDir(), "state")
	if err := os.CopyFS(copyState, os.DirFS(state)); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, filepath.Join(copyState, "state.db"), `UPDATE attempt_checks SET outcome = 'failed', exit_code = 1`)
	out, _, code = gogol(t, dir, "verify", id, "--state-dir", copyState)
	if code != 1 || !strings.Contains(out, "record check tests") {
		t.Errorf("forged row: %d\n%s", code, out)
	}
}

// A run whose last task leaves its change uncommitted verifies before land
// at a snapshot of the worktree, and status says so.
func TestVerifyUncommittedSnapshot(t *testing.T) {
	t.Parallel()
	dir, state := verifyProject(t)
	wf := filepath.Join(dir, "ci", "wf.yaml")
	data, _ := os.ReadFile(wf)
	data = append(data, "  - {id: notes, executor: shell, depends_on: [implement], command: \"printf 'n\\n' > notes.txt\"}\n"...)
	if err := os.WriteFile(wf, data, 0o644); err != nil {
		t.Fatal(err)
	}
	opCommit(t, dir, "notes")
	out, errOut, code := gogol(t, dir, "run", "ci/wf.yaml", "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	out, errOut, code = gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 0 || !regexp.MustCompile(`Target:    snapshot [0-9a-f]{12} of the worktree \(uncommitted, 1 path\) on branch gogol/`+id+` tip [0-9a-f]{12}`).MatchString(out) ||
		!regexp.MustCompile(`verify: verified at [0-9a-f]{12}, uncommitted: 1 reproduced \(run succeeded\)`).MatchString(out) {
		t.Fatalf("verify: %d\n%s\n%s", code, out, errOut)
	}
	status, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !regexp.MustCompile(`Verified: verified at [0-9a-f]{12} \(uncommitted snapshot\) \(1 reproduced\), \d{4}-`).MatchString(status) {
		t.Errorf("status:\n%s", status)
	}
	if out, errOut, code := gogol(t, dir, "land", id, "--state-dir", state); code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
}
