//go:build unix

package verify_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/adapters/verifyenv"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/forge"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// The driver, on real git in temporary repositories and runs made by the
// engine with shell tasks and a fake agent.

func noGitIdentity(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	// TestMain has isolated git from the developer's configuration.
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=op", "-c", "user.email=op@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, p, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func realTemp(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if r, err := filepath.EvalSymlinks(d); err == nil {
		d = r
	}
	return d
}

// fixture is a repository with a committed workflow file, a state
// directory, and the run made in it.
type fixture struct {
	t        *testing.T
	top      string
	state    string
	id       string
	wt       *runmodel.Worktree
	workDir  string
	ext      string // a directory outside everything, for checks' side files
	headSave string
}

const wfHeader = "version: v1\nname: v\ntasks:\n"

// newFixture commits files and wf.yaml (the trusted workflow) in a fresh
// repository.
func newFixture(t *testing.T, trusted string, files map[string]string) *fixture {
	t.Helper()
	noGitIdentity(t)
	f := &fixture{t: t, top: realTemp(t), state: realTemp(t), ext: realTemp(t)}
	git(t, f.top, "init", "-q", "-b", "main")
	for p, c := range files {
		write(t, f.top, p, c)
	}
	write(t, f.top, "wf.yaml", wfHeader+trusted)
	git(t, f.top, "add", "-A")
	git(t, f.top, "commit", "-q", "-m", "init")
	return f
}

func (f *fixture) store() *sqlite.Store {
	f.t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(f.state, "state.db"))
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func parseWF(t *testing.T, y string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader(wfHeader + y))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// passAgent passes every work and review, writing the files its task
// names (path -> content), with modes.
type passAgent struct {
	writes map[string]map[string]string
	modes  map[string]os.FileMode
}

func (a passAgent) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	if r.Started != nil {
		if err := r.Started(executor.Process{PGID: 1}); err != nil {
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error()}, nil
		}
	}
	if r.Agent.Review == "" {
		for p, c := range a.writes[r.TaskID] {
			full := filepath.Join(r.WorkDir, p)
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			_ = os.WriteFile(full, []byte(c), 0o644)
			if m, ok := a.modes[p]; ok {
				_ = os.Chmod(full, m)
			}
		}
	}
	now := time.Now()
	return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass","reason":"ok"}`}, StartedAt: now, FinishedAt: now}, nil
}

// run runs y (default: the trusted file) in a worktree of the repository,
// recording the committed wf.yaml as its source.
func (f *fixture) run(y string, agent engine.Executor) engine.Result {
	f.t.Helper()
	f.id = engine.NewRunID(time.Now())
	base := git(f.t, f.top, "rev-parse", "HEAD")
	root := filepath.Join(f.state, "worktrees", f.id)
	if err := worktree.Create(context.Background(), f.top, root, worktree.Branch(f.id), base); err != nil {
		f.t.Fatal(err)
	}
	f.wt = &runmodel.Worktree{Root: root, Branch: worktree.Branch(f.id), BaseCommit: base}
	f.workDir = root
	return f.runIn(y, agent, f.wt)
}

func (f *fixture) runIn(y string, agent engine.Executor, wt *runmodel.Worktree) engine.Result {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.top, "wf.yaml"))
	if err != nil {
		f.t.Fatal(err)
	}
	var w *workflow.Workflow
	if y == "" {
		if w, err = workflowfile.Parse(strings.NewReader(string(data))); err != nil {
			f.t.Fatal(err)
		}
	} else {
		w = parseWF(f.t, y)
	}
	sum := sha256.Sum256(data)
	src := runmodel.WorkflowSource{File: "wf.yaml", SHA256: hex.EncodeToString(sum[:])}
	s := f.store()
	defer s.Close()
	if agent == nil {
		agent = passAgent{}
	}
	eng := newEngine(s, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}, workflow.ExecutorAgent: agent}, f.state, nil)
	res, err := eng.RunFrom(context.Background(), f.id, w, f.workDir, wt, src)
	if err != nil {
		f.t.Fatal(err)
	}
	f.headSave = f.head()
	return res
}

// head is the journal's current head.
func (f *fixture) head() string {
	f.t.Helper()
	s := f.store()
	defer s.Close()
	es, err := s.ChainEntries(context.Background(), f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return journal.Verify(es).Head
}

func noSandbox() error { return errors.New("forced off by the test") }

// probed is this machine's sandbox with a probe of the test's.
type probed struct {
	verify.Sandbox
	check func() error
}

func (p probed) Check() error { return p.check() }

// probedSandbox is the sandbox of a machine whose probe answers as check
// does: everything else is this machine's.
func probedSandbox(check func() error) verify.Sandbox { return probed{verifyenv.Sandbox(), check} }

// verifyWith runs verify in the repository with a fresh store (a new gogol
// process), the sandbox off unless sb.
func (f *fixture) verifyWith(ctx context.Context, req verify.Request, deps func(*verify.Deps)) (*verify.Report, string, error) {
	f.t.Helper()
	s := f.store()
	defer s.Close()
	req.RunID = f.id
	if req.Dir == "" {
		req.Dir = f.top
	}
	d := verify.Deps{Store: s, StateDir: f.state, Shell: &shell.Executor{}, Sandbox: probedSandbox(noSandbox), Version: "test"}
	if deps != nil {
		deps(&d)
	}
	d = verifyenv.Fill(d) // a collaborator the test did not name is this machine's
	rep, err := verify.Verify(ctx, d, req)
	if err != nil {
		return nil, "", err
	}
	var b strings.Builder
	rep.Render(&b)
	return rep, b.String(), nil
}

func (f *fixture) verify(req verify.Request) (*verify.Report, string) {
	f.t.Helper()
	rep, out, err := f.verifyWith(context.Background(), req, nil)
	if err != nil {
		f.t.Fatalf("verify: %v", err)
	}
	return rep, out
}

func exitOf(rep *verify.Report) int {
	switch rep.Result() {
	case runmodel.VerifyVerified:
		return 0
	case runmodel.VerifyMismatch:
		return 1
	}
	return 2
}

func wantExit(t *testing.T, rep *verify.Report, out string, code int, contains ...string) {
	t.Helper()
	if got := exitOf(rep); got != code {
		t.Errorf("exit %d, want %d:\n%s", got, code, out)
	}
	for _, c := range contains {
		if !strings.Contains(out, c) {
			t.Errorf("report lacks %q:\n%s", c, out)
		}
	}
}

// sqlDB opens the state database for tampering.
func (f *fixture) sqlDB() *sql.DB {
	f.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.state, "state.db"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { db.Close() })
	return db
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.sqlDB().Exec(q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

// rechain recomputes every hash of the run's journal, as a forger who
// rewrote events would.
func (f *fixture) rechain() {
	f.t.Helper()
	db := f.sqlDB()
	rows, err := db.Query(`SELECT seq, task_id, type, payload, at FROM execution_events WHERE run_id = ? ORDER BY seq`, f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	var es []journal.Entry
	for rows.Next() {
		var e journal.Entry
		var task sql.NullString
		var payload string
		if err := rows.Scan(&e.Seq, &task, &e.Type, &payload, &e.At); err != nil {
			f.t.Fatal(err)
		}
		e.RunID, e.Payload = f.id, []byte(payload)
		if task.Valid {
			e.TaskID = &task.String
		}
		es = append(es, e)
	}
	rows.Close()
	prev := journal.Genesis(f.id)
	for _, e := range es {
		h := journal.Hash(e, prev)
		if _, err := db.Exec(`UPDATE execution_events SET prev_hash = ?, hash = ? WHERE seq = ?`, journal.Hex(prev), journal.Hex(h), e.Seq); err != nil {
			f.t.Fatal(err)
		}
		prev = h
	}
}

// dump is every record verify must not change.
func (f *fixture) dump() string {
	f.t.Helper()
	db := f.sqlDB()
	var b strings.Builder
	for _, tbl := range []string{"task_runs", "task_attempts", "attempt_checks", "attempt_reviews", "task_outputs", "workflow_snapshots", "workflow_runs"} {
		rows, err := db.Query("SELECT * FROM " + tbl + " ORDER BY 1")
		if err != nil {
			f.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				f.t.Fatal(err)
			}
			fmt.Fprintf(&b, "%s %v\n", tbl, vals)
		}
		rows.Close()
	}
	return b.String()
}

func (f *fixture) lastEvent(typ string) (map[string]any, bool) {
	f.t.Helper()
	s := f.store()
	defer s.Close()
	ev, ok, err := s.LastEvent(context.Background(), f.id, typ)
	if err != nil {
		f.t.Fatal(err)
	}
	var m map[string]any
	if ok {
		_ = json.Unmarshal([]byte(ev.Payload), &m)
	}
	return m, ok
}

func (f *fixture) worktreeListed() bool {
	f.t.Helper()
	return strings.Contains(git(f.t, f.top, "worktree", "list"), filepath.Join(f.state, "verify"))
}

func (f *fixture) attempt(task string) runmodel.AttemptRecord {
	f.t.Helper()
	s := f.store()
	defer s.Close()
	atts, err := s.Attempts(context.Background(), f.id, task)
	if err != nil || len(atts) == 0 {
		f.t.Fatalf("attempts of %s: %v", task, err)
	}
	return atts[len(atts)-1]
}

// tddWF: tests (guarded, writes the test) then implement (protected test,
// guarded writes, two checks).
const tddWF = `
  - id: tests
    executor: shell
    command: "printf 'grep -q done impl.txt\n' > test.sh"
    writes: ["test.sh"]
  - id: implement
    executor: shell
    depends_on: [tests]
    command: "printf 'done\n' > impl.txt"
    protected_files: ["test.sh"]
    writes: ["impl.txt"]
    checks:
      - {name: tests, command: "sh test.sh"}
      - {name: lint, command: "test -s impl.txt"}
`

func TestUntouchedRunVerifies(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, map[string]string{"README": "r\n"})
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	before := f.dump()
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "Journal:   ok", "(saved head matches)", "wf.yaml at base", "snapshot matches", "Sandbox: none",
		"Sandbox:   none (forced off by the test): checks ran unconfined",
		"implement  check tests", "reproduced", "verify: verified: 2 reproduced (run succeeded)")
	if !rep.Appended {
		t.Fatal("no event appended")
	}
	p, ok := f.lastEvent(runmodel.EventVerified)
	if !ok || p["result"] != "verified" || p["target"] != f.attempt("implement").CommitSHA || p["target_source"] != "branch" ||
		p["sandbox"] != "none" || p["expect_head"] != "matched" || p["definitions_match"] != true || p["journal_head"] != f.headSave {
		t.Errorf("event = %v", p)
	}
	if src, _ := p["workflow_source"].(map[string]any); src["kind"] != "base" || src["path"] != "wf.yaml" || src["base_commit"] != f.wt.BaseCommit {
		t.Errorf("workflow_source = %v", p["workflow_source"])
	}
	if c, _ := p["counts"].(map[string]any); c["reproduced"] != float64(2) || c["diverged"] != float64(0) {
		t.Errorf("counts = %v", p["counts"])
	}
	// The chain still verifies, the head saved before is still found, and
	// nothing else changed.
	s := f.store()
	es, _ := s.ChainEntries(context.Background(), f.id)
	s.Close()
	r := journal.Verify(es)
	if !r.OK() || es[len(es)-1].Type != runmodel.EventVerified {
		t.Errorf("chain: %+v", r.Break)
	}
	if _, found := r.Find(f.headSave); !found {
		t.Error("the saved head is no longer found")
	}
	if f.dump() != before {
		t.Error("records changed")
	}
	if f.worktreeListed() {
		t.Error("temporary worktree left")
	}
	logs, _ := filepath.Glob(filepath.Join(f.state, "verify", f.id, "*", "logs", "implement.tests.1.stdout.log"))
	if len(logs) != 1 {
		t.Errorf("logs: %v", logs)
	}
	// --task: rows only for that task, the event names it.
	rep, out = f.verify(verify.Request{Task: "implement"})
	wantExit(t, rep, out, 0, "task implement")
	for _, it := range rep.Items {
		if it.Task != "implement" && it.Task != "" {
			t.Errorf("row of another task: %+v", it)
		}
	}
	if p, _ := f.lastEvent(runmodel.EventVerified); p["task"] != "implement" {
		t.Errorf("event task = %v", p["task"])
	}
	// The run's worktree is untouched by verify: a test edited there has no
	// effect on the checks, and stays.
	write(t, f.wt.Root, "test.sh", "exit 1\n")
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 0)
	if b, _ := os.ReadFile(filepath.Join(f.wt.Root, "test.sh")); string(b) != "exit 1\n" {
		t.Error("the run's worktree was changed")
	}
}

// A stored accepted tree would replace the anchor of an attempt: without
// an approval in the journal it is a mismatch.
func TestForgedAcceptedTree(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", nil)
	write(t, f.top, "wf.yaml", wfHeader+`
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: tests, command: "test -f impl.txt"}
`)
	git(t, f.top, "commit", "-qam", "wf")
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	f.exec(`UPDATE task_attempts SET approved_tree_sha256 = ? WHERE run_id = ?`, strings.Repeat("ab", 32), f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "record accepted tree", "the attempt was not approved, and its record names an accepted tree")
}

// (a) Forged check outcome: the check fails on the committed tree (its
// side file is gone) while rows and journal say it passed, and the
// journal was rewritten and rechained.
func TestForgedCheckOutcome(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", nil)
	allow := filepath.Join(f.ext, "allow")
	write(t, f.ext, "allow", "")
	y := `
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: tests, command: "test -f '` + allow + `'"}
`
	write(t, f.top, "wf.yaml", wfHeader+y)
	git(t, f.top, "commit", "-qam", "wf")
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	saved := f.headSave
	os.Remove(allow)
	f.exec(`UPDATE execution_events SET payload = replace(payload, '"verdict":"pass"', '"verdict":"pass","forged":true') WHERE run_id = ? AND type = 'task.succeeded'`, f.id)
	f.rechain()
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "diverged", "pass 0", "fail 1 / fail 1", "logs/implement.tests.2.stderr.log")
	rep, out = f.verify(verify.Request{ExpectHead: saved})
	wantExit(t, rep, out, 1, "saved head not found", "nothing was recorded")
	if rep.Appended {
		t.Error("an event was appended to a rewritten journal")
	}
}

// (b) Swapped snapshot command: the run executed `true` as its check, the
// trusted workflow says `sh test.sh`, which fails on the tree.
func TestSwappedSnapshotCommand(t *testing.T) {
	t.Parallel()
	trusted := strings.Replace(tddWF, `printf 'done\n' > impl.txt`, `printf 'wip\n' > impl.txt`, 1)
	f := newFixture(t, trusted, nil)
	snapshot := strings.Replace(trusted, `{name: tests, command: "sh test.sh"}`, `{name: tests, command: "true"}`, 1)
	if res := f.run(snapshot, nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "definition check tests", "true", "sh test.sh", "diverged", "snapshot differs (1)")
	for _, it := range rep.Items {
		if it.What == "check tests" && it.Kind != verify.KindDiverged {
			t.Errorf("tests re-run: %+v", it)
		}
	}
}

// (c) Edited test file: protected_files removed from the snapshot, the
// work edits the test so that the check passes. The re-run reproduces the
// forged pass; the boundary finds the edit.
func TestEditedTestFile(t *testing.T) {
	t.Parallel()
	trusted := `
  - id: tests
    executor: shell
    command: "printf 'fail\n' > parse_test.go"
    writes: ["*_test.go"]
  - id: implement
    executor: agent
    runner: fake
    prompt: p.md
    depends_on: [tests]
    writes: ["*.go"]
    protected_files: ["**/*_test.go"]
    checks:
      - {name: tests, command: "grep -q pass parse_test.go"}
`
	f := newFixture(t, trusted, nil)
	snapshot := strings.Replace(trusted, `    protected_files: ["**/*_test.go"]`+"\n", "", 1)
	agent := passAgent{writes: map[string]map[string]string{"implement": {"parse_test.go": "pass\n", "parse.go": "package p\n"}}}
	if res := f.run(snapshot, agent); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "definition protected_files", "parse_test.go modified", "violation  (protected)", "forges its own result")
	for _, it := range rep.Items {
		if it.What == "check tests" && it.Kind != verify.KindReproduced {
			t.Errorf("the forged pass should reproduce: %+v", it)
		}
	}
}

// (d) Rewritten branch, and a recorded commit swapped in the database.
func TestRewrittenBranchAndSwappedCommit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	tests, impl := f.attempt("tests"), f.attempt("implement")

	// The recorded commit of implement replaced by the tests commit.
	f.exec(`UPDATE task_attempts SET commit_sha = ? WHERE id = ?`, tests.CommitSHA, impl.ID)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "record commit", "trailers name run", "does not hash to the attempt's anchor")
	f.exec(`UPDATE task_attempts SET commit_sha = ? WHERE id = ?`, impl.CommitSHA, impl.ID)

	// The branch reset past the tests commit, another tree committed.
	git(t, f.wt.Root, "reset", "-q", "--hard", f.wt.BaseCommit)
	write(t, f.wt.Root, "other.txt", "x\n")
	git(t, f.wt.Root, "add", "-A")
	git(t, f.wt.Root, "commit", "-q", "-m", "rewrite")
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "commit "+tests.CommitSHA[:12], "not in the target's history")
}

// (e) A check that alternates by a counter outside the tree.
func TestFlakyCheck(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", nil)
	counter := filepath.Join(f.ext, "count")
	y := `
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: alt, command: "n=$(cat '` + counter + `' 2>/dev/null || echo 0); n=$((n+1)); echo $n > '` + counter + `'; test $((n % 2)) -eq 1"}
`
	write(t, f.top, "wf.yaml", wfHeader+y)
	git(t, f.top, "commit", "-qam", "wf")
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 2, "flaky", "fail 1 / pass 0", "1 flaky")

	// A re-run that exceeds its timeout could not run.
	g := newFixture(t, "", nil)
	slow := filepath.Join(g.ext, "slow")
	y = `
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: slow, command: "test -f '` + slow + `' && sleep 300; true", timeout: 5s}
`
	write(t, g.top, "wf.yaml", wfHeader+y)
	git(t, g.top, "commit", "-qam", "wf")
	if res := g.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	write(t, g.ext, "slow", "")
	start := time.Now()
	rep, out = g.verify(verify.Request{})
	wantExit(t, rep, out, 2, "could not run  timeout")
	if time.Since(start) > 2*time.Minute { // a slow machine's time, far below the check's 300s
		t.Errorf("the timed out check was not stopped: %v", time.Since(start))
	}
}

// (f) A run without a worktree: no re-run without --at; with --at of a
// commit holding the final tree, the checks reproduce.
func TestNoWorktreeRun(t *testing.T) {
	t.Parallel()
	y := `
  - id: build
    executor: shell
    command: "printf 'built\n' > out.txt"
    checks:
      - {name: built, command: "grep -q built out.txt"}
`
	f := newFixture(t, y, map[string]string{".gitignore": "state/\n"})
	f.id, f.workDir = engine.NewRunID(time.Now()), f.top
	if res := f.runIn("", nil, nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	wf := filepath.Join(f.top, "wf.yaml")
	if _, _, err := f.verifyWith(context.Background(), verify.Request{}, nil); err == nil || !strings.Contains(err.Error(), "--workflow") {
		t.Errorf("without --workflow: %v", err)
	}
	rep, out := f.verify(verify.Request{Workflow: wf})
	wantExit(t, rep, out, 2, "checks not re-run: the run has no commits; commit its results and give --at COMMIT")
	git(t, f.top, "add", "-A")
	git(t, f.top, "commit", "-q", "-m", "results")
	rep, out = f.verify(verify.Request{Workflow: wf, At: "HEAD"})
	wantExit(t, rep, out, 0, "build  check built", "reproduced", "holds the final anchor")
	// A commit that does not hold the judged tree.
	rep, out = f.verify(verify.Request{Workflow: wf, At: "HEAD~1"})
	wantExit(t, rep, out, 1, "judged tree not at")
}

// (g) The sandbox absent, and present where the machine has one.
func TestSandbox(t *testing.T) {
	f := newFixture(t, tddWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "checks ran unconfined")
	if p, _ := f.lastEvent(runmodel.EventVerified); p["sandbox"] != "none" {
		t.Errorf("sandbox = %v", p["sandbox"])
	}

	// A check that writes the state directory, under a real sandbox.
	g := newFixture(t, "", nil)
	y := `
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: sneaky, command: "echo x > '` + filepath.Join(g.state, "planted") + `' 2>/dev/null; true"}
      - {name: env, command: "echo \"$PWD|$KEEP|$DROP\" > '` + filepath.Join(g.ext, "env") + `'"}
    env: [PATH, KEEP]
`
	write(t, g.top, "wf.yaml", wfHeader+y)
	git(t, g.top, "commit", "-qam", "wf")
	if res := g.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	os.Remove(filepath.Join(g.state, "planted"))
	t.Setenv("KEEP", "kept")
	t.Setenv("DROP", "dropped")
	rep, out, err := g.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) { d.Sandbox = nil })
	if err != nil {
		t.Fatal(err)
	}
	env, _ := os.ReadFile(filepath.Join(g.ext, "env"))
	parts := strings.Split(strings.TrimSpace(string(env)), "|")
	if len(parts) != 3 || !strings.HasSuffix(parts[0], "/tree") || !strings.Contains(parts[0], filepath.Join(g.state, "verify")) || parts[1] != "kept" || parts[2] != "" {
		t.Errorf("check environment: %q", env)
	}
	if strings.Contains(out, "Sandbox: none") {
		t.Skipf("no sandbox on this machine:\n%s", out)
	}
	wantExit(t, rep, out, 0)
	if _, err := os.Stat(filepath.Join(g.state, "planted")); err == nil {
		t.Error("a re-run check wrote the state directory under the sandbox")
	}
}

func TestTrustedSource(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	refused := func(req verify.Request, want string) {
		t.Helper()
		_, _, err := f.verifyWith(context.Background(), req, nil)
		var ve *verify.Error
		if !errors.As(err, &ve) || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	bad := filepath.Join(f.ext, "bad.yaml")
	write(t, f.ext, "bad.yaml", "version: v1\nname: x\ntasks: []\n")
	refused(verify.Request{Workflow: bad}, "not valid")
	refused(verify.Request{Task: "nope"}, `task "nope" is not in the run's workflow`)
	refused(verify.Request{At: "nonexistent-rev"}, "names no commit")
	refused(verify.Request{Dir: realTemp(t)}, "checkout")
	// Another repository that lacks the base commit.
	other := realTemp(t)
	git(t, other, "init", "-q", "-b", "main")
	write(t, other, "x", "x")
	git(t, other, "add", "-A")
	git(t, other, "commit", "-q", "-m", "x")
	refused(verify.Request{Dir: other}, f.wt.BaseCommit)

	// The recorded digest differs from the committed file: it had
	// uncommitted edits at start.
	f.exec(`UPDATE execution_events SET payload = replace(payload, '"workflow_file_sha256":"', '"workflow_file_sha256":"0') WHERE run_id = ? AND type = 'run.created'`, f.id)
	refused(verify.Request{}, "was not the committed one")
	// No recorded path (an older binary).
	f.exec(`UPDATE execution_events SET payload = '{"workflow":"v","sha256":"x"}' WHERE run_id = ? AND type = 'run.created'`, f.id)
	refused(verify.Request{}, "give --workflow FILE")
	// --workflow still works (the journal is now broken: a mismatch).
	rep, out := f.verify(verify.Request{Workflow: filepath.Join(f.top, "wf.yaml")})
	wantExit(t, rep, out, 1, "broken at")

	// An untracked workflow file at start.
	g := newFixture(t, tddWF, nil)
	write(t, g.top, "untracked.yaml", wfHeader+tddWF)
	if res := g.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	g.exec(`UPDATE execution_events SET payload = replace(payload, '"workflow_file":"wf.yaml"', '"workflow_file":"untracked.yaml"') WHERE run_id = ? AND type = 'run.created'`, g.id)
	g.rechain()
	_, _, err := g.verifyWith(context.Background(), verify.Request{}, nil)
	if err == nil || !strings.Contains(err.Error(), "not in the run's base commit") {
		t.Errorf("untracked: %v", err)
	}
}

// A non-guarded last task leaves its change uncommitted: verify judges a
// snapshot of the worktree; after land and worktree remove, the
// landed commit is the target.
func TestLeftoversThenLanded(t *testing.T) {
	t.Parallel()
	y := tddWF + `  - {id: notes, executor: shell, command: "printf 'n\n' > notes.txt", depends_on: [implement]}
`
	f := newFixture(t, y, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "Target:    snapshot ", "holds the final anchor (uncommitted)")
	s := f.store()
	eng := newEngine(s, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, f.state, nil)
	if _, err := eng.Land(context.Background(), land.Request{RunID: f.id, CheckoutDir: f.top}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := worktree.RemoveWith(context.Background(), f.wt.Root, f.wt.Branch, worktree.RemoveOptions{BaseCommit: f.wt.BaseCommit, From: f.top}); err != nil {
		t.Fatal(err)
	}
	if git(t, f.top, "branch", "--list", f.wt.Branch) != "" {
		t.Fatal("branch not deleted")
	}
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "landed commit", "holds the final anchor")
	if p, _ := f.lastEvent(runmodel.EventVerified); p["target_source"] != "landed" {
		t.Errorf("target_source = %v", p["target_source"])
	}
}

// Permission bits git cannot store: a reviewed task's tree.json decomposes
// the difference; a guarded-only task has no manifest.
func TestPermissionBits(t *testing.T) {
	t.Parallel()
	for _, reviewed := range []bool{true, false} {
		extra := ""
		if reviewed {
			extra = "    review: {runner: fake, prompt: r.md}\n"
		}
		y := `
  - id: implement
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["secret.txt"]
` + extra
		f := newFixture(t, y, nil)
		agent := passAgent{writes: map[string]map[string]string{"implement": {"secret.txt": "s\n"}}, modes: map[string]os.FileMode{"secret.txt": 0o600}}
		if res := f.run("", agent); res.Status != runmodel.RunSucceeded {
			t.Fatalf("reviewed=%v run: %+v", reviewed, res)
		}
		rep, out := f.verify(verify.Request{})
		if reviewed {
			wantExit(t, rep, out, 0, "reproduced (permission bits differ)", "tree matches anchor; journal records pass")
		} else {
			wantExit(t, rep, out, 1, "does not hash to the attempt's anchor")
		}
	}
}

func TestOrchestration(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	impl := f.attempt("implement")

	// A check rewriting the database while verify runs: the in-memory copy
	// is what is judged.
	once := sync.Once{}
	rep, out, err := f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) {
		d.Hook = func(stage, task, check string) {
			if stage == "check" {
				once.Do(func() {
					f.exec(`UPDATE attempt_checks SET outcome = 'failed', exit_code = 1 WHERE attempt_id = ?`, impl.ID)
				})
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 0)
	f.exec(`UPDATE attempt_checks SET outcome = 'succeeded', exit_code = 0 WHERE attempt_id = ?`, impl.ID)

	// The journal appended to during verify: nothing is appended.
	rep, out, err = f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) {
		d.Hook = func(stage, _, _ string) {
			if stage == "append" {
				return
			}
			if stage == "check" {
				once2.Do(func() {
					s := f.store()
					defer s.Close()
					if err := s.AppendRunEvent(context.Background(), f.id, "run.limits", map[string]any{}, time.Now()); err != nil {
						t.Error(err)
					}
				})
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 1, "the journal changed while verifying")
	if rep.Appended {
		t.Error("appended after the journal changed")
	}

	// Ctrl-C during a check: stopped, worktree removed, nothing appended.
	g := newFixture(t, "", nil)
	y := `
  - id: implement
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: slow, command: "test -f '` + filepath.Join(g.ext, "go") + `' && sleep 30; true"}
`
	write(t, g.top, "wf.yaml", wfHeader+y)
	git(t, g.top, "commit", "-qam", "wf")
	if res := g.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	write(t, g.ext, "go", "")
	head := g.head()
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	_, _, err = g.verifyWith(ctx, verify.Request{}, func(d *verify.Deps) {
		d.Hook = func(stage, _, _ string) {
			if stage == "check" {
				time.AfterFunc(300*time.Millisecond, cancel)
			}
		}
	})
	if !errors.Is(err, verify.ErrInterrupted) {
		t.Errorf("err = %v", err)
	}
	if time.Since(start) > 20*time.Second {
		t.Error("the check was not stopped")
	}
	if g.worktreeListed() || g.head() != head {
		t.Error("worktree left or event appended after Ctrl-C")
	}
	trees, _ := filepath.Glob(filepath.Join(g.state, "verify", g.id, "*", "tree"))
	if len(trees) != 0 {
		t.Errorf("trees left: %v", trees)
	}

	// A panic in a check runner still removes the worktree.
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		_, _, _ = f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) {
			d.Hook = func(stage, _, _ string) {
				if stage == "check" {
					panic("boom")
				}
			}
		})
	}()
	if f.worktreeListed() {
		t.Error("worktree left after a panic")
	}

	// A killed earlier verify's tree/ is removed by the next one.
	left := filepath.Join(f.state, "verify", f.id, "killed", "tree")
	if err := worktree.AddDetached(context.Background(), f.top, left, impl.CommitSHA); err != nil {
		t.Fatal(err)
	}
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 0)
	if _, err := os.Stat(left); err == nil || f.worktreeListed() {
		t.Error("leftover not removed")
	}
}

var once2 sync.Once

// The run is owned by another process: refused, nothing appended.
func TestOwnedRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	release, err := rundir.Lock(f.state, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	head := f.head()
	_, _, err = f.verifyWith(context.Background(), verify.Request{}, nil)
	var ve *verify.Error
	if !errors.As(err, &ve) || !strings.Contains(err.Error(), "owned") {
		t.Errorf("err = %v", err)
	}
	if f.head() != head {
		t.Error("appended")
	}
}

// A broken chain: a mismatch, and no event.
func TestBrokenChain(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	f.exec(`UPDATE execution_events SET payload = replace(payload, '"to":"succeeded"', '"to":"succeeded" ') WHERE run_id = ? AND type = 'task.succeeded' AND task_id = 'tests'`, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "broken at seq", "task.succeeded, task tests")
	if rep.Appended {
		t.Error("appended to a broken journal")
	}
	if _, ok := f.lastEvent(runmodel.EventVerified); ok {
		t.Error("run.verified recorded")
	}
}

// An input copy altered after its record: a mismatch, and the check still
// runs with the copy.
func TestAlteredInputCopy(t *testing.T) {
	t.Parallel()
	y := `
  - id: design
    executor: shell
    command: "printf 'ok\n' > plan.txt"
    writes: ["plan.txt"]
    outputs:
      files: {plan: plan.txt}
  - id: use
    executor: shell
    depends_on: [design]
    command: "printf 'x\n' > use.txt"
    writes: ["use.txt"]
    inputs:
      plan: design.files.plan
    checks:
      - {name: plan, command: "grep -q ok \"$GOGOL_INPUT_PLAN\""}
`
	f := newFixture(t, y, nil)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "use     check plan", "reproduced")
	t.Cleanup(func() {
		filepath.WalkDir(f.state, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0o755)
			}
			return nil
		})
	})
	var stored string
	if err := f.sqlDB().QueryRow(`SELECT path FROM task_outputs WHERE name = 'plan'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(stored) {
		stored = filepath.Join(f.state, stored)
	}
	os.Chmod(stored, 0o644)
	if err := os.WriteFile(stored, []byte("forged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "input plan", "diverged")
}

// newEngine is engine.New with the commands gogol runs itself on the shell
// executor of execs and reviews on its agent executor, as the CLI wires
// them.
func newEngine(store engine.Store, execs map[string]engine.Executor, stateDir string, log *slog.Logger) *engine.Engine {
	e := engine.New(store, engine.Executors{ByType: execs, Checks: execs[workflow.ExecutorShell], Reviewer: execs[workflow.ExecutorAgent]},
		stateDir, log, local.Collaborators(forge.NewRegistry()))
	return e
}
