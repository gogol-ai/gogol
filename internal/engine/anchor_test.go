//go:build unix

package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Evidence anchors and run commits, on real git in temporary
// repositories. The tests leave no identity anywhere, so a run commit
// proves gogol's own identity is enough.

// noGitIdentity skips a test without git. TestMain has isolated git from
// the developer's configuration and from any identity in the environment.
func noGitIdentity(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

// gitOut runs git in dir and returns its trimmed output; identity, where
// a test commits by hand, is given on the command line only.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=op", "-c", "user.email=op@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// plainRepo is a repository with one commit holding files, no identity
// configured.
func plainRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	noGitIdentity(t)
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	gitOut(t, dir, "init", "-q", "-b", "main")
	for p, c := range files {
		writeIn(t, dir, p, c)
	}
	gitOut(t, dir, "add", "-A")
	gitOut(t, dir, "commit", "-q", "-m", "init")
	return dir
}

// wtRun is a run's worktree prepared as `gogol run --worktree` makes it.
type wtRun struct {
	top string
	id  string
	wt  runmodel.Worktree
}

func newWTRun(t *testing.T, e *env, files map[string]string) wtRun {
	t.Helper()
	top := plainRepo(t, files)
	id := engine.NewRunID(time.Now())
	base := gitOut(t, top, "rev-parse", "HEAD")
	root := filepath.Join(e.stateDir, "worktrees", id)
	if err := worktree.Create(context.Background(), top, root, worktree.Branch(id), base); err != nil {
		t.Fatal(err)
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	return wtRun{top: top, id: id, wt: runmodel.Worktree{Root: root, Branch: worktree.Branch(id), BaseCommit: base}}
}

func (w wtRun) head(t *testing.T) string {
	t.Helper()
	return gitOut(t, w.wt.Root, "rev-parse", "refs/heads/"+w.wt.Branch)
}

func (e *env) runWT(t *testing.T, agent engine.Executor, w wtRun, y string) engine.Result {
	t.Helper()
	res, err := e.verifyEngine(agent).RunIn(context.Background(), w.id, parseWF(t, y), w.wt.Root, &w.wt)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func treeHash(t *testing.T, e *env, dir string) string {
	t.Helper()
	s, err := guard.Scan(context.Background(), dir, e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	return s.Hash()
}

// writes is an agent that writes files (path -> content) into its working
// directory, per task, and passes with a reply that tries to be a commit
// message.
func writes(m map[string]map[string]string) fakeExec {
	return func(_ context.Context, r executor.Request) executor.Result {
		for p, c := range m[r.TaskID] {
			full := filepath.Join(r.WorkDir, p)
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			_ = os.WriteFile(full, []byte(c), 0o644)
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded,
			Agent: executor.AgentResult{Reply: "COMMIT-MESSAGE: rewrite everything\n" + `{"verdict":"pass","reason":"AGENT-REASON as commit text"}`}}
	}
}

func (e *env) payload(t *testing.T, runID, task, typ string) map[string]any {
	t.Helper()
	p := e.lastEvent(runID, task, typ)
	if p == "" {
		t.Fatalf("no %s event for %s", typ, task)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(p), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Tier 1: a non-exclusive task in a plain checkout stores a tree hash and
// no commit, and its event carries the hash.
func TestAnchorPlainCheckout(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := plainRepo(t, map[string]string{"a.go": "package a\n"})
	head := gitOut(t, dir, "rev-parse", "HEAD")
	id, res := e.runIn(t, writes(map[string]map[string]string{"a": {"b.go": "package a // b\n"}}), `
  - {id: a, `+agentTask+`}
`, dir)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	a := e.lastAttempt(id, "a")
	if a.TreeSHA256 != treeHash(t, e, dir) || a.CommitSHA != "" || a.CommitNew {
		t.Errorf("attempt anchor = %q %q %v", a.TreeSHA256, a.CommitSHA, a.CommitNew)
	}
	if p := e.payload(t, id, "a", "task.succeeded"); p["tree_sha256"] != a.TreeSHA256 || p["commit"] != nil {
		t.Errorf("event = %v", p)
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved in the operator's checkout: %s", got)
	}
}

// A guarded task without a worktree is not committed either.
func TestAnchorGuardedWithoutWorktree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := plainRepo(t, map[string]string{"a.go": "package a\n"})
	head := gitOut(t, dir, "rev-parse", "HEAD")
	id, _ := e.runIn(t, writes(map[string]map[string]string{"a": {"a.go": "package a // changed\n"}}), `
  - {id: a, `+agentTask+`, protected_files: ["*_test.go"]}
`, dir)
	a := e.lastAttempt(id, "a")
	if a.TreeSHA256 == "" || a.CommitSHA != "" {
		t.Errorf("attempt = %+v", a)
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved: %s", got)
	}
}

// NeedsHuman stores the tree hash its verdict was given on and the
// scanned tree; a failed attempt stores none.
func TestAnchorNeedsHumanAndFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := plainRepo(t, map[string]string{"a.go": "package a\n"})
	id, _ := e.runIn(t, replies(map[string]string{"h": `{"verdict":"human"}`, "f": `{"verdict":"fail"}`}), `
  - {id: h, `+agentTask+`}
  - {id: f, `+agentTask+`}
`, dir)
	e.wantStates(id, map[string]runmodel.TaskState{"h": runmodel.NeedsHuman, "f": runmodel.Failed})
	h := e.lastAttempt(id, "h")
	if h.TreeSHA256 != treeHash(t, e, dir) {
		t.Errorf("NeedsHuman anchor %q", h.TreeSHA256)
	}
	saved, err := guard.LoadFile(filepath.Join(e.stateDir, "runs", id, "anchors", "h.1.json"))
	if err != nil || saved.Hash() != h.TreeSHA256 {
		t.Errorf("saved judged tree: %v", err)
	}
	if p := e.payload(t, id, "h", "task.needs_human"); p["tree_sha256"] != h.TreeSHA256 {
		t.Errorf("event = %v", p)
	}
	if f := e.lastAttempt(id, "f"); f.TreeSHA256 != "" || f.CommitSHA != "" {
		t.Errorf("failed attempt anchored: %+v", f)
	}
}

// Outside a git work tree there is no anchor and no failure.
func TestAnchorNotAGitWorkTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, res, err := run(t, e, fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }), wf(t, 1, "id: a"))
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if a := e.lastAttempt(id, "a"); a.TreeSHA256 != "" || a.CommitSHA != "" {
		t.Errorf("attempt anchored outside git: %+v", a)
	}
}

// A reviewed pass's anchor is its review's tree hash.
func TestAnchorReviewedPass(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := plainRepo(t, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(context.Context, executor.Request) executor.Result {
		writeIn(t, dir, "a.go", "package a // reviewed\n")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	id, res := e.runIn(t, agent, `
  - {id: a, `+agentTask+`, `+reviewSpec+`}
`, dir)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	a := e.lastAttempt(id, "a")
	if a.Review == nil || a.TreeSHA256 == "" || a.TreeSHA256 != a.Review.TreeSHA256 {
		t.Errorf("anchor %q, review %+v", a.TreeSHA256, a.Review)
	}
}

// An ignored file and an agent's own commit do not change the hash.
func TestAnchorIgnoresIgnoredFilesAndGitState(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	files := map[string]string{".gitignore": "bin/\n", "a.go": "package a\n"}
	dir := plainRepo(t, files)
	before := treeHash(t, e, dir)
	id, _ := e.runIn(t, writes(map[string]map[string]string{"a": {"bin/out": "build output"}}), `
  - {id: a, `+agentTask+`}
`, dir)
	if got := e.lastAttempt(id, "a").TreeSHA256; got != before {
		t.Errorf("ignored file changed the anchor: %s != %s", got, before)
	}

	plain, committed := plainRepo(t, files), plainRepo(t, files)
	change := map[string]map[string]string{"a": {"b.go": "package a // b\n"}}
	id1, _ := e.runIn(t, writes(change), "\n  - {id: a, "+agentTask+"}\n", plain)
	commits := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		res := writes(change)(ctx, r)
		gitOut(t, r.WorkDir, "add", "-A")
		gitOut(t, r.WorkDir, "commit", "-qm", "agent's commit")
		return res
	})
	id2, _ := e.runIn(t, commits, "\n  - {id: a, "+agentTask+"}\n", committed)
	if a, b := e.lastAttempt(id1, "a").TreeSHA256, e.lastAttempt(id2, "a").TreeSHA256; a == "" || a != b {
		t.Errorf("agent commit changed the anchor: %s vs %s", a, b)
	}
}

const guardedReviewed = `
  - {id: g, ` + agentTask + `, protected_files: ["*_test.go"], checks: [{name: ok, command: "true"}]}
  - {id: r, ` + agentTask + `, depends_on: [g], ` + reviewSpec + `}
`

// Tier 2: a guarded and a reviewed success each add one commit made by
// gogol whose tree holds the verified files and whose message holds only
// facts.
func TestRunCommitsForExclusiveSuccesses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n", "a_test.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(ctx context.Context, r executor.Request) executor.Result {
		return writes(map[string]map[string]string{"g": {"g.go": "package a // g\n"}, "r": {"r.go": "package a // r\n"}})(ctx, r)
	}
	res := e.runWT(t, agent, w, guardedReviewed)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	g, r := e.lastAttempt(w.id, "g"), e.lastAttempt(w.id, "r")
	if !g.CommitNew || !r.CommitNew || g.CommitSHA == "" || r.CommitSHA == "" {
		t.Fatalf("commits: g %+v r %+v", g, r)
	}
	if w.head(t) != r.CommitSHA || gitOut(t, w.wt.Root, "rev-parse", r.CommitSHA+"^") != g.CommitSHA ||
		gitOut(t, w.wt.Root, "rev-parse", g.CommitSHA+"^") != w.wt.BaseCommit {
		t.Errorf("branch history: head %s, r %s, g %s, base %s", w.head(t), r.CommitSHA, g.CommitSHA, w.wt.BaseCommit)
	}
	if got := gitOut(t, w.wt.Root, "ls-tree", "-r", "--name-only", g.CommitSHA); got != "a.go\na_test.go\ng.go" {
		t.Errorf("g's commit holds:\n%s", got)
	}
	if got := gitOut(t, w.wt.Root, "show", r.CommitSHA+":r.go"); got != "package a // r" {
		t.Errorf("r.go in r's commit: %q", got)
	}
	msg := gitOut(t, w.wt.Root, "log", "-1", "--format=%an <%ae>%n%cn <%ce>%n%B", r.CommitSHA)
	for _, want := range []string{"gogol <gogol@localhost.invalid>\ngogol <gogol@localhost.invalid>",
		"gogol: task r verified (run " + w.id + ", attempt 1, iteration 1)", "Gogol-Run: " + w.id, "Gogol-Task: r",
		"Gogol-Attempt: 1", "Gogol-Iteration: 1", "Gogol-Tree-SHA256: " + r.TreeSHA256} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	for _, bad := range []string{"COMMIT-MESSAGE", "AGENT-REASON", "looks right"} {
		if strings.Contains(msg, bad) {
			t.Errorf("message holds agent text %q:\n%s", bad, msg)
		}
	}
	if r.TreeSHA256 != r.Review.TreeSHA256 {
		t.Errorf("reviewed anchor %s, review %s", r.TreeSHA256, r.Review.TreeSHA256)
	}
	if p := e.payload(t, w.id, "r", "task.succeeded"); p["commit"] != r.CommitSHA || p["commit_new"] != true || p["tree_sha256"] != r.TreeSHA256 {
		t.Errorf("event = %v", p)
	}
	// The operator's checkout and main are untouched.
	if got := gitOut(t, w.top, "rev-parse", "main"); got != w.wt.BaseCommit {
		t.Errorf("main moved to %s", got)
	}
	if got := gitOut(t, w.top, "status", "--porcelain"); got != "" {
		t.Errorf("operator's checkout changed: %q", got)
	}
}

// Non-exclusive tasks are never committed, also at the end of a run: the
// branch stays at the base and their changes stay uncommitted.
func TestNoRunCommitForSharedTrees(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	res := e.runWT(t, writes(map[string]map[string]string{"x": {"x.go": "x"}, "y": {"y.go": "y"}}), w, `
  - {id: x, `+agentTask+`}
  - {id: y, `+agentTask+`}
`)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("branch moved to %s", w.head(t))
	}
	for _, task := range []string{"x", "y"} {
		if a := e.lastAttempt(w.id, task); a.TreeSHA256 == "" || a.CommitSHA != "" {
			t.Errorf("%s: %+v", task, a)
		}
	}
	if got := gitOut(t, w.wt.Root, "status", "--porcelain"); !strings.Contains(got, "x.go") || !strings.Contains(got, "y.go") {
		t.Errorf("changes not left uncommitted: %q", got)
	}
}

// A guarded task that changes nothing records the head, not made by gogol.
func TestRunCommitUnchangedTreeRecordsHead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	e.runWT(t, writes(nil), w, "\n  - {id: g, "+agentTask+", protected_files: [\"*_test.go\"]}\n")
	a := e.lastAttempt(w.id, "g")
	if a.CommitSHA != w.wt.BaseCommit || a.CommitNew || w.head(t) != w.wt.BaseCommit {
		t.Errorf("attempt %+v, head %s", a, w.head(t))
	}
	if p := e.payload(t, w.id, "g", "task.succeeded"); p["commit_new"] != false {
		t.Errorf("event = %v", p)
	}
}

// A failing check or a review asking for a person makes no commit.
func TestNoRunCommitWithoutPassedEvidence(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{review: reviewReply(`{"verdict":"human","reason":"unsure"}`)}
	agent.work = func(ctx context.Context, r executor.Request) executor.Result {
		return writes(map[string]map[string]string{"c": {"c.go": "c"}, "h": {"h.go": "h"}})(ctx, r)
	}
	e.runWT(t, agent, w, `
  - {id: c, `+agentTask+`, protected_files: ["*_test.go"], checks: [{name: no, command: "false"}]}
  - {id: h, `+agentTask+`, `+reviewSpec+`}
`)
	e.wantStates(w.id, map[string]runmodel.TaskState{"c": runmodel.Failed, "h": runmodel.NeedsHuman})
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("branch moved to %s", w.head(t))
	}
	if c := e.lastAttempt(w.id, "c"); c.CommitSHA != "" || c.TreeSHA256 != "" {
		t.Errorf("failed check anchored: %+v", c)
	}
	if h := e.lastAttempt(w.id, "h"); h.CommitSHA != "" || h.TreeSHA256 == "" {
		t.Errorf("review human: %+v", h)
	}
}

// An agent that checks out another branch: no commit on any branch, the
// attempt is anchor_failed, not retried and no iteration starts, and its
// evidence is kept.
func TestRunCommitBranchSwitchedIsAnchorFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		gitOut(t, r.WorkDir, "checkout", "-q", "-b", "elsewhere")
		return writes(map[string]map[string]string{"g": {"g.go": "g"}})(ctx, r)
	})
	e.runWT(t, agent, w, "\n  - {id: g, "+agentTask+", max_attempts: 3, max_iterations: 3, protected_files: [\"*_test.go\"], checks: [{name: ok, command: \"true\"}]}\n")
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Failed})
	atts := e.attempts(w.id, "g")
	if len(atts) != 1 {
		t.Fatalf("attempts = %d, want 1", len(atts))
	}
	a := atts[0]
	if a.Outcome != executor.OutcomeInfraError || a.ErrorClass != executor.ClassAnchorFailed || !strings.Contains(a.Error, "elsewhere") {
		t.Errorf("attempt = %+v", a)
	}
	if a.Verdict != runmodel.VerdictPass || len(e.checks(w.id, "g")) != 1 || a.CommitSHA != "" {
		t.Errorf("evidence not kept: %+v", a)
	}
	for _, b := range []string{w.wt.Branch, "elsewhere", "main"} {
		if got := gitOut(t, w.top, "rev-parse", b); got != w.wt.BaseCommit {
			t.Errorf("branch %s moved to %s", b, got)
		}
	}
}

// A read-only object store makes the run commit fail: anchor_failed, the
// task Failed, its evidence kept, its outputs not published.
func TestRunCommitObjectStoreReadOnly(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes read-only directories")
	}
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	objects := filepath.Join(w.top, ".git", "objects")
	var dirs []string
	_ = filepath.WalkDir(objects, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for _, d := range dirs {
		_ = os.Chmod(d, 0o555)
	}
	t.Cleanup(func() {
		for _, d := range dirs {
			_ = os.Chmod(d, 0o755)
		}
	})
	e.runWT(t, writes(map[string]map[string]string{"g": {"g.go": "package g // new content\n"}}), w,
		"\n  - {id: g, "+agentTask+", max_attempts: 3, protected_files: [\"*_test.go\"], outputs: {files: {code: g.go}}}\n")
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Failed})
	a := e.lastAttempt(w.id, "g")
	if a.Outcome != executor.OutcomeInfraError || a.ErrorClass != executor.ClassAnchorFailed || a.N != 1 {
		t.Errorf("attempt = %+v", a)
	}
	if a.TreeSHA256 == "" || a.Verdict != runmodel.VerdictPass {
		t.Errorf("evidence not kept: %+v", a)
	}
	if outs := e.outputs(a.ID); len(outs) != 0 {
		t.Errorf("outputs published: %v", outs)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("branch moved")
	}
}

// Hooks in the repository are never run by a run commit, and a failing
// one does not stop it.
func TestRunCommitRunsNoHooks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	marker := filepath.Join(t.TempDir(), "hooks-ran")
	for _, h := range []string{"pre-commit", "commit-msg", "post-index-change", "post-commit", "reference-transaction"} {
		script := "#!/bin/sh\necho " + h + " >> " + marker + "\nexit 1\n"
		if err := os.WriteFile(filepath.Join(w.top, ".git", "hooks", h), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	res := e.runWT(t, writes(map[string]map[string]string{"g": {"g.go": "g"}}), w, "\n  - {id: g, "+agentTask+", protected_files: [\"*_test.go\"]}\n")
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v (%s)", res, e.lastAttempt(w.id, "g").Error)
	}
	if b, err := os.ReadFile(marker); err == nil {
		t.Errorf("hooks ran: %s", b)
	}
	if a := e.lastAttempt(w.id, "g"); !a.CommitNew || w.head(t) != a.CommitSHA {
		t.Errorf("attempt %+v", a)
	}
}

// An agent of a later task resets the branch away from an earlier run
// commit: the next commit builds on the current head and its event says
// the earlier commit is missing from it.
func TestRunCommitAfterAgentRewroteBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		if r.TaskID == "second" {
			gitOut(t, r.WorkDir, "reset", "-q", "--hard", w.wt.BaseCommit)
		}
		return writes(map[string]map[string]string{"first": {"one.go": "1"}, "second": {"two.go": "2"}})(ctx, r)
	})
	e.runWT(t, agent, w, `
  - {id: first, `+agentTask+`, protected_files: ["*_test.go"]}
  - {id: second, `+agentTask+`, depends_on: [first], protected_files: ["*_test.go"]}
`)
	first, second := e.lastAttempt(w.id, "first"), e.lastAttempt(w.id, "second")
	if first.CommitSHA == "" || second.CommitSHA == "" || w.head(t) != second.CommitSHA {
		t.Fatalf("first %+v second %+v", first, second)
	}
	if p := gitOut(t, w.wt.Root, "rev-parse", second.CommitSHA+"^"); p != w.wt.BaseCommit {
		t.Errorf("second's parent %s, want the base", p)
	}
	if in, _ := worktree.IsAncestor(context.Background(), w.wt.Root, first.CommitSHA, "refs/heads/"+w.wt.Branch); in {
		t.Error("first commit still on the branch")
	}
	if p := e.payload(t, w.id, "second", "task.succeeded"); p["previous_commit_missing"] != first.CommitSHA {
		t.Errorf("event = %v", p)
	}
}

// createOldRun stores a worktree run as a binary before run commits did:
// RunCommits false.
func (e *env) createOldRun(t *testing.T, w wtRun, y string, tasks ...string) {
	t.Helper()
	wfl := parseWF(t, y)
	snap, _ := json.Marshal(wfl)
	sum := sha256.Sum256(snap)
	wt := w.wt
	if err := e.db.CreateRun(context.Background(), runmodel.NewRun{ID: w.id, Name: wfl.Name, WorkDir: w.wt.Root, Worktree: &wt,
		Snapshot: snap, SHA256: hex.EncodeToString(sum[:]), TaskIDs: tasks, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// A worktree run created before run commits makes none when resumed, but
// its attempts get tree anchors.
func TestOlderRunMakesNoRunCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	e.createOldRun(t, w, "\n  - {id: g, "+agentTask+", protected_files: [\"*_test.go\"]}\n", "g")
	res, err := e.verifyEngine(writes(map[string]map[string]string{"g": {"g.go": "g"}})).Resume(context.Background(), w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if a := e.lastAttempt(w.id, "g"); a.CommitSHA != "" || a.TreeSHA256 == "" {
		t.Errorf("attempt %+v", a)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("older run committed: %s", w.head(t))
	}
}

// When the result cannot be stored after its judgement, the run stops
// with the attempt open: its judgement keeps the tree and the published
// commit for the resume that completes it.
func TestRunCommitKeptWhenResultNotStored(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	var failed atomic.Bool
	e.store.set(func(tr runmodel.Transition) bool {
		return tr.FinishAttempt != nil && tr.To == runmodel.Succeeded && failed.CompareAndSwap(false, true)
	})
	const y = "\n  - {id: g, " + agentTask + ", protected_files: [\"*_test.go\"]}\n"
	if _, err := e.verifyEngine(writes(map[string]map[string]string{"g": {"g.go": "g"}})).RunIn(context.Background(), w.id, parseWF(t, y), w.wt.Root, &w.wt); err == nil {
		t.Fatal("expected the orchestration to fail")
	}
	e.store.set(nil)
	a := e.lastAttempt(w.id, "g")
	j, err := rules.ParseJudgement(a.Judgement)
	if a.Outcome != "" || err != nil || j.Anchor.Tree == "" || j.Anchor.Commit != w.head(t) {
		t.Errorf("attempt = %+v, judgement %+v, %v", a, j, err)
	}
}

// A binary before judgements died after a run commit and before the
// attempt's result was stored: on resume the task is Interrupted with the
// commit noted, not adopted; a retry records it again (same tree).
func TestCrashBetweenRunCommitAndRecord(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	e.store.set(func(tr runmodel.Transition) bool { return tr.FinishAttempt != nil })
	const y = "\n  - {id: g, " + agentTask + ", protected_files: [\"*_test.go\"]}\n"
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	if _, err := e.verifyEngine(agent).RunIn(context.Background(), w.id, parseWF(t, y), w.wt.Root, &w.wt); err == nil {
		t.Fatal("expected the orchestration to fail")
	}
	e.store.set(nil)
	forgetJudgements(t, e, w.id)
	made := w.head(t)
	if made == w.wt.BaseCommit {
		t.Fatal("no run commit was made before the crash")
	}
	res, err := e.verifyEngine(agent).Resume(context.Background(), w.id, engine.Decisions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != runmodel.RunInterrupted {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Interrupted})
	a := e.lastAttempt(w.id, "g")
	if a.Outcome != executor.OutcomeUnknown || a.CommitSHA != made || !strings.Contains(a.Error, "not adopted") {
		t.Errorf("interrupted attempt = %+v", a)
	}
	if p := e.payload(t, w.id, "g", "task.interrupted"); p["unrecorded_commit"] != made {
		t.Errorf("event = %v", p)
	}
	if w.head(t) != made {
		t.Errorf("commit not kept on the branch")
	}
	res, err = e.verifyEngine(agent).Resume(context.Background(), w.id, engine.Decisions{Retry: []string{"g"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v, %v", res, err)
	}
	if a := e.lastAttempt(w.id, "g"); a.N != 2 || a.CommitSHA != made || a.CommitNew {
		t.Errorf("retried attempt = %+v, want the unrecorded commit recorded as the head", a)
	}
}

// gogol dies after a guarded task's checks passed and before its run
// commit: the branch head is unchanged and the task is Interrupted.
func TestCrashBeforeRunCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	const y = "\n  - {id: g, " + agentTask + ", protected_files: [\"*_test.go\"]}\n"
	ctx := context.Background()
	wfl := parseWF(t, y)
	snap, _ := json.Marshal(wfl)
	sum := sha256.Sum256(snap)
	wt := w.wt
	if err := e.db.CreateRun(ctx, runmodel.NewRun{ID: w.id, Name: wfl.Name, WorkDir: w.wt.Root, Worktree: &wt, RunCommits: true,
		Snapshot: snap, SHA256: hex.EncodeToString(sum[:]), TaskIDs: []string{"g"}, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	attemptID, err := e.db.Transition(ctx, runmodel.Transition{RunID: w.id, TaskID: "g", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Take(ctx, w.wt.Root, e.stateDir, filepath.Join(e.stateDir, "runs", w.id, "guard", "g.1"), guard.Rules{Protected: []string{"*_test.go"}}); err != nil {
		t.Fatal(err)
	}
	writeIn(t, w.wt.Root, "g.go", "g")
	if err := e.db.SetAttemptProcess(ctx, attemptID, 1, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.verifyEngine(writes(nil)).Resume(ctx, w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Interrupted})
	if a := e.lastAttempt(w.id, "g"); a.CommitSHA != "" {
		t.Errorf("attempt = %+v", a)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("branch moved to %s", w.head(t))
	}
}

// humanReview runs a reviewed task in a run worktree whose reviewer asks
// for a person.
func (e *env) humanReview(t *testing.T) (wtRun, *reviewAgent) {
	t.Helper()
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n", "src/a.go": "package src\n"})
	agent := &reviewAgent{review: reviewReply(`{"verdict":"human","reason":"unsure"}`)}
	agent.work = func(ctx context.Context, r executor.Request) executor.Result {
		return writes(map[string]map[string]string{"impl": {"impl.go": "package a // impl\n"}})(ctx, r)
	}
	e.runWT(t, agent, w, "\n  - {id: impl, "+agentTask+", "+reviewSpec+"}\n")
	e.wantStates(w.id, map[string]runmodel.TaskState{"impl": runmodel.NeedsHuman})
	if w.head(t) != w.wt.BaseCommit {
		t.Fatal("NeedsHuman committed")
	}
	return w, agent
}

func (e *env) resume(t *testing.T, agent engine.Executor, id string, d engine.Decisions) (engine.Result, error) {
	t.Helper()
	return e.verifyEngine(agent).Resume(context.Background(), id, d)
}

// Approving an unchanged tree commits it with the decision named.
func TestApproveUnchangedTreeCommits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, agent := e.humanReview(t)
	judged := e.lastAttempt(w.id, "impl").TreeSHA256
	res, err := e.resume(t, agent, w.id, engine.Decisions{Approve: []string{"impl"}, Reason: "reads fine"})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	a := e.lastAttempt(w.id, "impl")
	if a.CommitSHA == "" || !a.CommitNew || w.head(t) != a.CommitSHA || a.ApprovedTreeSHA256 != "" {
		t.Fatalf("attempt = %+v", a)
	}
	tr, err := worktree.HeadTrailers(context.Background(), w.wt.Root, a.CommitSHA)
	if err != nil || tr[worktree.TrailerDecision] != "approve" || tr[worktree.TrailerTree] != judged || tr[worktree.TrailerAcceptedTree] != "" {
		t.Errorf("trailers = %v, %v", tr, err)
	}
	p := e.payload(t, w.id, "impl", "task.approved")
	if p["tree_sha256"] != judged || p["current_tree_sha256"] != judged || p["tree_changed"] != false ||
		p["commit"] != a.CommitSHA || p["commit_new"] != true || p["operator_reason"] != "reads fine" {
		t.Errorf("event = %v", p)
	}
}

// A changed tree refuses the approval and changes nothing.
func TestApproveChangedTreeRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, agent := e.humanReview(t)
	judged := e.lastAttempt(w.id, "impl").TreeSHA256
	writeIn(t, w.wt.Root, "src/a.go", "package src // edited by hand\n")
	_, err := e.resume(t, agent, w.id, engine.Decisions{Approve: []string{"impl"}})
	if !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("err = %v", err)
	}
	cur := treeHash(t, e, w.wt.Root)
	for _, want := range []string{"impl", judged, cur, "src/a.go", "--approve impl --accept-changes impl --reason", "--retry impl"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q:\n%v", want, err)
		}
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"impl": runmodel.NeedsHuman})
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("refused approval committed")
	}
	if r, _ := e.db.GetRun(context.Background(), w.id); r.Status != runmodel.RunNeedsHuman {
		t.Errorf("run status %s", r.Status)
	}
}

// Accepting the changes with a reason approves and records both trees.
func TestApproveAcceptChanges(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, agent := e.humanReview(t)
	judged := e.lastAttempt(w.id, "impl").TreeSHA256
	writeIn(t, w.wt.Root, "src/a.go", "package src // formatter\n")
	cur := treeHash(t, e, w.wt.Root)
	res, err := e.resume(t, agent, w.id, engine.Decisions{Approve: []string{"impl"}, AcceptChanges: []string{"impl"}, Reason: "formatter ran"})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	a := e.lastAttempt(w.id, "impl")
	if a.ApprovedTreeSHA256 != cur || a.TreeSHA256 != judged || a.CommitSHA != w.head(t) {
		t.Errorf("attempt = %+v", a)
	}
	if got := gitOut(t, w.wt.Root, "show", a.CommitSHA+":src/a.go"); got != "package src // formatter" {
		t.Errorf("accepted tree not committed: %q", got)
	}
	tr, _ := worktree.HeadTrailers(context.Background(), w.wt.Root, a.CommitSHA)
	if tr[worktree.TrailerAcceptedTree] != cur || tr[worktree.TrailerDecision] != "approve" {
		t.Errorf("trailers = %v", tr)
	}
	p := e.payload(t, w.id, "impl", "task.approved")
	if p["tree_sha256"] != judged || p["current_tree_sha256"] != cur || p["tree_changed"] != true || p["accepted_changes"] != true ||
		p["changed_paths"] != float64(1) || p["operator_reason"] != "formatter ran" {
		t.Errorf("event = %v", p)
	}
}

// --accept-changes needs --approve for the task and a reason.
func TestAcceptChangesDecisionRules(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, agent := e.humanReview(t)
	for _, d := range []engine.Decisions{
		{AcceptChanges: []string{"impl"}, Reason: "x"},
		{Reject: []string{"impl"}, AcceptChanges: []string{"impl"}, Reason: "x"},
		{Approve: []string{"impl"}, AcceptChanges: []string{"impl"}},
	} {
		if _, err := e.resume(t, agent, w.id, d); !errors.Is(err, engine.ErrBadDecision) {
			t.Errorf("%+v: err = %v", d, err)
		}
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"impl": runmodel.NeedsHuman})
}

// Retry and reject are never refused for a changed tree; their events
// carry the anchor they override.
func TestRetryAndRejectAfterChanges(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"retry", "reject"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			w, agent := e.humanReview(t)
			judged := e.lastAttempt(w.id, "impl").TreeSHA256
			writeIn(t, w.wt.Root, "src/a.go", "package src // edited\n")
			d, event := engine.Decisions{Retry: []string{"impl"}}, "task.pending"
			if kind == "reject" {
				d, event = engine.Decisions{Reject: []string{"impl"}}, "task.rejected"
			}
			if _, err := e.resume(t, agent, w.id, d); err != nil {
				t.Fatal(err)
			}
			if p := e.payload(t, w.id, "impl", event); p["tree_sha256"] != judged {
				t.Errorf("event = %v", p)
			}
		})
	}
}

// An attempt stored before anchors existed is approved as before, and the
// journal says it had none.
func TestApproveWithoutAnchor(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _, _ := e.runVerify(t, replies(map[string]string{"h": `{"verdict":"human"}`}), parseWF(t, "\n  - {id: h, "+agentTask+"}\n"))
	if _, err := e.resume(t, replies(nil), id, engine.Decisions{Approve: []string{"h"}}); err != nil {
		t.Fatal(err)
	}
	if p := e.payload(t, id, "h", "task.approved"); p["anchor"] != "none" || p["tree_sha256"] != nil {
		t.Errorf("event = %v", p)
	}
}

// An approve whose run commit was made but whose transition was not
// stored is repeated: the commit is reused, not made twice, and still
// counts as gogol's.
func TestApproveRepeatedAfterCrash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, agent := e.humanReview(t)
	e.store.set(func(tr runmodel.Transition) bool { return tr.Event == "task.approved" })
	if _, err := e.resume(t, agent, w.id, engine.Decisions{Approve: []string{"impl"}}); err == nil {
		t.Fatal("expected the approval to fail")
	}
	e.store.set(nil)
	made := w.head(t)
	if made == w.wt.BaseCommit {
		t.Fatal("no commit before the crash")
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"impl": runmodel.NeedsHuman})
	if _, err := e.resume(t, agent, w.id, engine.Decisions{Approve: []string{"impl"}}); err != nil {
		t.Fatal(err)
	}
	a := e.lastAttempt(w.id, "impl")
	if a.CommitSHA != made || !a.CommitNew || w.head(t) != made {
		t.Errorf("attempt %+v, head %s, want the commit %s reused", a, w.head(t), made)
	}
	if n := gitOut(t, w.wt.Root, "rev-list", "--count", w.wt.BaseCommit+"..refs/heads/"+w.wt.Branch); n != "1" {
		t.Errorf("%s commits on the branch, want 1", n)
	}
}
