//go:build unix

package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Landing, on real git in temporary repositories with no
// identity anywhere: the operator's fast-forward needs none, and the land
// commit is gogol's.

// landWF: a guarded shell task (a run commit) then a non-exclusive one
// (an uncommitted change).
const landWF = `
  - {id: g, executor: shell, command: "printf 'g\n' > g.txt", writes: ["g.txt"]}
  - {id: s, executor: shell, command: "printf 's\n' > s.txt", depends_on: [g]}
`

func noAgent() fakeExec {
	return func(context.Context, executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeFailed}
	}
}

// landedRun is a succeeded run of y in a worktree of a fresh repository.
func (e *env) landedRun(t *testing.T, y string) wtRun {
	t.Helper()
	w := newWTRun(t, e, map[string]string{"a.txt": "a\n", "sub/b.txt": "b\n"})
	if res := e.runWT(t, noAgent(), w, y); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	return w
}

func (e *env) land(w wtRun, dir string, accept bool, reason string) (land.Result, error) {
	return e.verifyEngine(noAgent()).Land(context.Background(), land.Request{RunID: w.id, CheckoutDir: dir, AcceptChanges: accept, Reason: reason})
}

// snapshot is what must not change when land refuses.
type snapshot struct{ tip, main, status, wtStatus string }

func (w wtRun) snap(t *testing.T) snapshot {
	t.Helper()
	s := snapshot{main: gitOut(t, w.top, "rev-parse", "refs/heads/main"), status: gitOut(t, w.top, "status", "--porcelain")}
	if _, err := os.Stat(w.wt.Root); err == nil {
		s.tip = gitOut(t, w.top, "rev-parse", "refs/heads/"+w.wt.Branch)
		s.wtStatus = gitOut(t, w.wt.Root, "status", "--porcelain")
	}
	return s
}

func refusedAs(t *testing.T, err error, kind string) *land.Refusal {
	t.Helper()
	var r *land.Refusal
	if !errors.As(err, &r) || !errors.Is(err, land.ErrRefused) || r.Kind != kind {
		t.Fatalf("err = %v, want refusal %s", err, kind)
	}
	return r
}

func (e *env) landedPayload(t *testing.T, id string) map[string]any {
	t.Helper()
	return e.payload(t, id, "", runmodel.EventLanded)
}

func TestLandWithLeftoverCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	g := e.lastAttempt(w.id, "g")
	s := e.lastAttempt(w.id, "s")
	if g.CommitSHA == "" || w.head(t) != g.CommitSHA {
		t.Fatalf("no run commit: %+v", g)
	}
	writeIn(t, w.top, "notes.txt", "untracked, untouched")
	res, err := e.land(w, w.top, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.LandCommit == "" || !res.LandCommitNew || res.Commit != res.LandCommit || res.Branch != "main" ||
		res.HeadBefore != w.wt.BaseCommit || res.Commits != 2 || res.LandPaths != 1 || res.TreeSHA256 != s.TreeSHA256 {
		t.Fatalf("result = %+v", res)
	}
	if got := gitOut(t, w.top, "rev-parse", "main"); got != res.Commit || w.head(t) != res.Commit {
		t.Errorf("main %s, branch %s, landed %s", got, w.head(t), res.Commit)
	}
	if gitOut(t, w.top, "rev-parse", "main^") != g.CommitSHA {
		t.Error("the run commit is not in main's history with its sha")
	}
	msg := gitOut(t, w.top, "log", "-1", "--format=%an <%ae>|%cn <%ce>%n%B", res.LandCommit)
	for _, want := range []string{"gogol <gogol@localhost.invalid>|gogol <gogol@localhost.invalid>", "Gogol-Run: " + w.id, "Gogol-Kind: land",
		"Gogol-Tree-SHA256: " + s.TreeSHA256} {
		if !strings.Contains(msg, want) {
			t.Errorf("land commit lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Gogol-Task") {
		t.Errorf("land commit attributed to a task:\n%s", msg)
	}
	if got := gitOut(t, w.top, "show", "main:s.txt"); got != "s" {
		t.Errorf("s.txt in main: %q", got)
	}
	if st := gitOut(t, w.top, "status", "--porcelain"); st != "?? notes.txt" {
		t.Errorf("operator checkout: %q", st)
	}
	if st := gitOut(t, w.wt.Root, "status", "--porcelain"); st != "" {
		t.Errorf("worktree not clean: %q", st)
	}
	// The landed tree is the verified tree.
	if gitOut(t, w.top, "rev-parse", "main^{tree}") != gitOut(t, w.wt.Root, "rev-parse", "HEAD^{tree}") {
		t.Error("trees differ")
	}
	p := e.landedPayload(t, w.id)
	if p["mode"] != "ff" || p["branch"] != "main" || p["head_before"] != w.wt.BaseCommit || p["commit"] != res.Commit ||
		p["land_commit"] != res.LandCommit || p["land_commit_new"] != true || p["tree_sha256"] != s.TreeSHA256 ||
		p["current_tree_sha256"] != s.TreeSHA256 || p["accepted_changes"] != false || p["already_contained"] != false ||
		p["git_tree"] != gitOut(t, w.top, "rev-parse", "main^{tree}") || p["base_commit"] != w.wt.BaseCommit {
		t.Errorf("event = %v", p)
	}
	if a, _ := p["anchor"].(map[string]any); a["task"] != "s" || a["attempt"] != float64(1) {
		t.Errorf("anchor = %v", p["anchor"])
	}
	// Worktree and branch remain.
	if _, err := os.Stat(w.wt.Root); err != nil {
		t.Error("worktree removed")
	}

	// Landing twice changes nothing.
	again, err := e.land(w, w.top, false, "")
	if err != nil || !again.AlreadyLanded || again.Commit != res.Commit || again.Branch != "main" || again.NoLongerIn {
		t.Fatalf("second land: %+v %v", again, err)
	}
	evs, _ := e.db.Events(context.Background(), w.id)
	n := 0
	for _, ev := range evs {
		if ev.Type == runmodel.EventLanded {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d landing events", n)
	}
	// After a reset of main the record says so, and nothing lands again.
	gitOut(t, w.top, "reset", "-q", "--hard", w.wt.BaseCommit)
	again, err = e.land(w, w.top, false, "")
	if err != nil || !again.AlreadyLanded || !again.NoLongerIn || gitOut(t, w.top, "rev-parse", "main") != w.wt.BaseCommit {
		t.Fatalf("after reset: %+v %v", again, err)
	}
}

func TestLandRunCommitsOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, `
  - {id: g, executor: shell, command: "printf 'g\n' > g.txt", writes: ["g.txt"]}
  - {id: h, executor: shell, command: "printf 'h\n' > h.txt", writes: ["h.txt"], depends_on: [g]}
`)
	tip := w.head(t)
	res, err := e.land(w, filepath.Join(w.top, "sub"), false, "")
	if err != nil || res.LandCommit != "" || res.Commit != tip || res.Commits != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if gitOut(t, w.top, "rev-parse", "main") != tip {
		t.Error("main not at the tip")
	}
	if p := e.landedPayload(t, w.id); p["land_commit"] != nil || p["land_commit_new"] != nil {
		t.Errorf("event = %v", p)
	}
}

func TestLandPartlyByHand(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	g := e.lastAttempt(w.id, "g").CommitSHA
	gitOut(t, w.top, "merge", "-q", "--ff-only", g)
	res, err := e.land(w, w.top, false, "")
	if err != nil || res.HeadBefore != g || gitOut(t, w.top, "rev-parse", "main") != res.Commit {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestLandRunWithoutRunCommits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.txt": "a\n"})
	e.createOldRun(t, w, "\n  - {id: g, executor: shell, command: \"printf 'g\\n' > g.txt\", writes: [\"g.txt\"]}\n", "g")
	if res, err := e.verifyEngine(noAgent()).Resume(context.Background(), w.id, engine.Decisions{}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Fatal("older run committed")
	}
	res, err := e.land(w, w.top, false, "")
	if err != nil || res.LandCommit == "" || res.Commits != 1 || gitOut(t, w.top, "show", "main:g.txt") != "g" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestLandAcceptChanges(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	anchor := e.lastAttempt(w.id, "s").TreeSHA256
	writeIn(t, w.wt.Root, "s.txt", "fixed by hand\n")
	before := w.snap(t)
	_, err := e.land(w, w.top, false, "")
	r := refusedAs(t, err, land.KindTreeChanged)
	cur := treeHash(t, e, w.wt.Root)
	for _, want := range []string{anchor, cur, "s.txt", "gogol land " + w.id + " --accept-changes --reason <text>"} {
		if !strings.Contains(r.Msg, want) {
			t.Errorf("message lacks %q:\n%s", want, r.Msg)
		}
	}
	if w.snap(t) != before {
		t.Fatal("refusal changed something")
	}
	res, err := e.land(w, w.top, true, "fixed a typo")
	if err != nil || !res.AcceptedChanges || res.CurrentTree != cur || res.TreeSHA256 != anchor {
		t.Fatalf("%+v %v", res, err)
	}
	if gitOut(t, w.top, "show", "main:s.txt") != "fixed by hand" {
		t.Error("accepted tree not landed")
	}
	tr, _ := worktree.HeadTrailers(context.Background(), w.top, res.LandCommit)
	if tr[worktree.TrailerAcceptedTree] != cur || tr[worktree.TrailerTree] != anchor {
		t.Errorf("trailers %v", tr)
	}
	if strings.Contains(gitOut(t, w.top, "log", "-1", "--format=%B", res.LandCommit), "typo") {
		t.Error("the reason is in the commit message")
	}
	p := e.landedPayload(t, w.id)
	if p["accepted_changes"] != true || p["reason"] != "fixed a typo" || p["tree_sha256"] != anchor || p["current_tree_sha256"] != cur {
		t.Errorf("event = %v", p)
	}
}

func TestLandAcceptChangesUnchangedTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	res, err := e.land(w, w.top, true, "just in case")
	if err != nil || res.AcceptedChanges {
		t.Fatalf("%+v %v", res, err)
	}
	if p := e.landedPayload(t, w.id); p["accepted_changes"] != false {
		t.Errorf("event = %v", p)
	}
}

func TestLandRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		kind  string
		setup func(t *testing.T, e *env, w wtRun) (dir string)
		want  string
	}{
		{"needs_human", land.KindRunStatus, func(t *testing.T, e *env, w wtRun) string {
			setStatus(t, e, w.id, runmodel.RunNeedsHuman)
			return w.top
		}, "needs_human"},
		{"failed", land.KindRunStatus, func(t *testing.T, e *env, w wtRun) string {
			setStatus(t, e, w.id, runmodel.RunFailed)
			return w.top
		}, "failed"},
		{"running crashed", land.KindRunStatus, func(t *testing.T, e *env, w wtRun) string {
			setStatus(t, e, w.id, runmodel.RunRunning)
			return w.top
		}, "gogol resume"},
		{"worktree deleted", land.KindWorktreeInvalid, func(t *testing.T, e *env, w wtRun) string {
			os.RemoveAll(w.wt.Root)
			return w.top
		}, "git worktree add"},
		{"worktree on another branch", land.KindWorktreeInvalid, func(t *testing.T, e *env, w wtRun) string {
			gitOut(t, w.wt.Root, "switch", "-q", "-c", "elsewhere")
			return w.top
		}, "elsewhere"},
		{"another repository", land.KindCheckout, func(t *testing.T, e *env, w wtRun) string {
			return plainRepo(t, map[string]string{"x": "x"})
		}, "(the run's repository)"},
		{"own worktree", land.KindCheckout, func(t *testing.T, e *env, w wtRun) string { return w.wt.Root }, "own worktree"},
		{"gogol branch", land.KindCheckout, func(t *testing.T, e *env, w wtRun) string {
			gitOut(t, w.top, "switch", "-q", "-c", "gogol/other")
			return w.top
		}, "gogol/other"},
		{"detached", land.KindCheckout, func(t *testing.T, e *env, w wtRun) string {
			gitOut(t, w.top, "switch", "-q", "--detach")
			return w.top
		}, "check out the branch"},
		{"dirty tracked", land.KindCheckout, func(t *testing.T, e *env, w wtRun) string {
			writeIn(t, w.top, "a.txt", "mine\n")
			return w.top
		}, "a.txt"},
		{"staged", land.KindCheckout, func(t *testing.T, e *env, w wtRun) string {
			writeIn(t, w.top, "sub/b.txt", "staged\n")
			gitOut(t, w.top, "add", "sub/b.txt")
			return w.top
		}, "sub/b.txt"},
		{"merge in progress", land.KindCheckout, func(t *testing.T, e *env, w wtRun) string {
			writeIn(t, w.top, ".git/MERGE_HEAD", w.wt.BaseCommit+"\n")
			return w.top
		}, "merge is in progress"},
		{"verify signatures", land.KindSignaturesRequired, func(t *testing.T, e *env, w wtRun) string {
			gitOut(t, w.top, "config", "merge.verifySignatures", "true")
			return w.top
		}, "merge.verifySignatures"},
		{"base moved", land.KindBaseMoved, func(t *testing.T, e *env, w wtRun) string {
			writeIn(t, w.top, "op.txt", "op\n")
			gitOut(t, w.top, "add", "op.txt")
			gitOut(t, w.top, "commit", "-q", "-m", "op")
			return w.top
		}, "git merge gogol/"},
		{"tree changed", land.KindTreeChanged, func(t *testing.T, e *env, w wtRun) string {
			writeIn(t, w.wt.Root, "a.txt", "edited\n")
			return w.top
		}, "--accept-changes --reason"},
		{"untracked at an incoming path", land.KindWouldOverwrite, func(t *testing.T, e *env, w wtRun) string {
			writeIn(t, w.top, "g.txt", "mine\n")
			return w.top
		}, "g.txt"},
		{"untracked at a leftover path", land.KindWouldOverwrite, func(t *testing.T, e *env, w wtRun) string {
			writeIn(t, w.top, "s.txt", "mine\n")
			return w.top
		}, "s.txt"},
		{"no anchor", land.KindNoAnchor, func(t *testing.T, e *env, w wtRun) string {
			db, err := sql.Open("sqlite", filepath.Join(e.stateDir, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`UPDATE task_attempts SET tree_sha256 = NULL`); err != nil {
				t.Fatal(err)
			}
			return w.top
		}, "never bound to evidence"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			w := e.landedRun(t, landWF)
			dir := c.setup(t, e, w)
			before := w.snap(t)
			_, err := e.land(w, dir, false, "")
			r := refusedAs(t, err, c.kind)
			want := c.want
			if c.name == "another repository" {
				want = w.top
			}
			if !strings.Contains(r.Msg, want) {
				t.Errorf("message lacks %q:\n%s", want, r.Msg)
			}
			if w.snap(t) != before {
				t.Errorf("refusal changed something: %+v -> %+v", before, w.snap(t))
			}
			if _, ok, _ := e.db.LastEvent(context.Background(), w.id, runmodel.EventLanded); ok {
				t.Error("landing recorded")
			}
		})
	}
}

func setStatus(t *testing.T, e *env, id string, s runmodel.RunStatus) {
	t.Helper()
	if err := e.db.SetRunStatus(context.Background(), id, s, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestLandRefusesOwnedRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	release, err := rundir.Lock(e.stateDir, w.id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before := w.snap(t)
	_, err = e.land(w, w.top, false, "")
	refusedAs(t, err, land.KindRunOwned)
	if w.snap(t) != before {
		t.Error("changed")
	}
}

func TestLandRefusesBranchBehindBase(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	top := plainRepo(t, map[string]string{"a.txt": "a\n"})
	writeIn(t, top, "f.txt", "feature\n")
	gitOut(t, top, "switch", "-q", "-c", "feature")
	gitOut(t, top, "add", "-A")
	gitOut(t, top, "commit", "-q", "-m", "feature")
	id := engine.NewRunID(time.Now())
	base := gitOut(t, top, "rev-parse", "HEAD")
	root := filepath.Join(e.stateDir, "worktrees", id)
	if err := worktree.Create(context.Background(), top, root, worktree.Branch(id), base); err != nil {
		t.Fatal(err)
	}
	root, _ = filepath.EvalSymlinks(root)
	w := wtRun{top: top, id: id, wt: runmodel.Worktree{Root: root, Branch: worktree.Branch(id), BaseCommit: base}}
	if res := e.runWT(t, noAgent(), w, landWF); res.Status != runmodel.RunSucceeded {
		t.Fatal(res)
	}
	gitOut(t, top, "switch", "-q", "main")
	before := w.snap(t)
	_, err := e.land(w, top, false, "")
	r := refusedAs(t, err, land.KindBaseMoved)
	if !strings.Contains(r.Msg, "commits the run did not make") || w.snap(t) != before {
		t.Errorf("%s", r.Msg)
	}
}

func TestLandRefusesBranchWithoutBase(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	// The run's branch rewritten so that it no longer contains its base.
	writeIn(t, w.top, "op.txt", "op\n")
	gitOut(t, w.top, "add", "op.txt")
	gitOut(t, w.top, "commit", "-q", "-m", "op")
	orphan := gitOut(t, w.wt.Root, "commit-tree", gitOut(t, w.wt.Root, "rev-parse", "HEAD^{tree}"), "-m", "orphan")
	gitOut(t, w.wt.Root, "update-ref", "refs/heads/"+w.wt.Branch, orphan)
	gitOut(t, w.wt.Root, "reset", "-q", "--soft", orphan)
	_, err := e.land(w, w.top, true, "x")
	if r := refusedAs(t, err, land.KindBaseMoved); !strings.Contains(r.Msg, "no longer contains its base") {
		t.Errorf("%s", r.Msg)
	}
}

func TestLandRefusesChangeOutsideSubdirectory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.txt": "a\n", "sub/b.txt": "b\n"})
	res, err := e.verifyEngine(noAgent()).RunIn(context.Background(), w.id, parseWF(t, landWF), filepath.Join(w.wt.Root, "sub"), &w.wt)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
	writeIn(t, w.wt.Root, "outside.txt", "nobody judged me\n")
	before := w.snap(t)
	_, err = e.land(w, w.top, false, "")
	if r := refusedAs(t, err, land.KindTreeChanged); !strings.Contains(r.Msg, "outside.txt") {
		t.Errorf("%s", r.Msg)
	}
	if w.snap(t) != before {
		t.Error("changed")
	}
	os.Remove(filepath.Join(w.wt.Root, "outside.txt"))
	if res, err := e.land(w, w.top, false, ""); err != nil || gitOut(t, w.top, "show", "main:sub/s.txt") != "s" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestLandNoWorktree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	top := plainRepo(t, map[string]string{"a.txt": "a\n"})
	id := engine.NewRunID(time.Now())
	if res, err := e.verifyEngine(noAgent()).Run(context.Background(), id, parseWF(t, landWF), top); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
	_, err := e.verifyEngine(noAgent()).Land(context.Background(), land.Request{RunID: id, CheckoutDir: top})
	refusedAs(t, err, land.KindNoWorktree)
}

// finalAnchor: the anchor of the decision recorded last.
func TestLandFinalAnchor(t *testing.T) {
	t.Parallel()
	t.Run("parallel non-exclusive", func(t *testing.T) {
		e := newEnv(t)
		w := e.landedRun(t, `
  - {id: x, executor: shell, command: "printf x > x.txt"}
  - {id: y, executor: shell, command: "sleep 0.3; printf y > y.txt"}
`)
		res, err := e.land(w, w.top, false, "")
		if err != nil || res.TreeSHA256 != e.lastAttempt(w.id, "y").TreeSHA256 {
			t.Fatalf("%+v %v (x %s)", res, err, e.lastAttempt(w.id, "x").TreeSHA256)
		}
		if a, _ := e.landedPayload(t, w.id)["anchor"].(map[string]any); a["task"] != "y" {
			t.Errorf("anchor %v", a)
		}
	})
	t.Run("approval with accepted changes", func(t *testing.T) {
		e := newEnv(t)
		w, agent := e.humanReview(t)
		writeIn(t, w.wt.Root, "src/a.go", "package src // formatter\n")
		cur := treeHash(t, e, w.wt.Root)
		if _, err := e.resume(t, agent, w.id, engine.Decisions{Approve: []string{"impl"}, AcceptChanges: []string{"impl"}, Reason: "fmt"}); err != nil {
			t.Fatal(err)
		}
		res, err := e.land(w, w.top, false, "")
		if err != nil || res.TreeSHA256 != cur || res.LandCommit != "" {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

// Crash recovery.
func TestLandAfterCrashAfterLandCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	// An earlier land made its commit and died before the fast-forward.
	anchor := e.lastAttempt(w.id, "s").TreeSHA256
	sha, made, err := worktree.Commit(context.Background(), w.wt.Root, w.wt.Branch, worktree.LandMessage{Run: w.id, TreeSHA256: anchor}, time.Now())
	if err != nil || !made {
		t.Fatal(err)
	}
	res, err := e.land(w, w.top, false, "")
	if err != nil || res.Commit != sha || res.LandCommit != sha || res.LandCommitNew || w.head(t) != sha {
		t.Fatalf("%+v %v", res, err)
	}
	if p := e.landedPayload(t, w.id); p["land_commit_new"] != false || p["land_commit"] != sha {
		t.Errorf("event %v", p)
	}
}

func TestLandAfterCrashAfterFastForward(t *testing.T) {
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	engine.SetLandHook(func(stage string) {
		if stage == "before-record" {
			panic("crash")
		}
	})
	func() {
		defer func() { recover() }()
		e.land(w, w.top, false, "")
	}()
	engine.SetLandHook(nil)
	tip := w.head(t)
	if gitOut(t, w.top, "rev-parse", "main") != tip {
		t.Fatal("the fast-forward did not happen")
	}
	res, err := e.land(w, w.top, false, "")
	if err != nil || !res.AlreadyContained || res.Commit != tip || res.LandCommit != tip || gitOut(t, w.top, "rev-parse", "main") != tip {
		t.Fatalf("%+v %v", res, err)
	}
	if p := e.landedPayload(t, w.id); p["already_contained"] != true || p["head_before"] != tip {
		t.Errorf("event %v", p)
	}
}

// failAppend is a store whose run events cannot be written.
type failAppend struct{ engine.Store }

func (failAppend) AppendRunEvent(context.Context, string, string, map[string]any, time.Time) error {
	return errors.New("disk full")
}

func TestLandRecordFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	eng := newEngine(failAppend{e.store}, map[string]engine.Executor{"shell": noAgent()}, e.stateDir, nil)
	_, err := eng.Land(context.Background(), land.Request{RunID: w.id, CheckoutDir: w.top})
	if err == nil || errors.Is(err, land.ErrRefused) || !strings.Contains(err.Error(), "landed into main at") ||
		!strings.Contains(err.Error(), "not recorded") || !strings.Contains(err.Error(), "gogol land "+w.id) {
		t.Fatalf("err = %v", err)
	}
	// The next land records it.
	res, err := e.land(w, w.top, false, "")
	if err != nil || !res.AlreadyContained {
		t.Fatalf("%+v %v", res, err)
	}
}

// Concurrency.
func TestLandConcurrent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	results := make([]land.Result, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = e.land(w, w.top, false, "")
		}()
	}
	wg.Wait()
	landed, other := 0, 0
	for i, err := range errs {
		var r *land.Refusal
		switch {
		case err == nil && !results[i].AlreadyLanded:
			landed++
		case err == nil && results[i].AlreadyLanded, errors.As(err, &r) && r.Kind == land.KindRunOwned:
			other++
		default:
			t.Errorf("land %d: %v", i, err)
		}
	}
	if landed != 1 || other != 1 {
		t.Errorf("landed %d, other %d", landed, other)
	}
}

func TestLandBranchMovedDuringLand(t *testing.T) {
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	engine.SetLandHook(func(stage string) {
		if stage == "before-fast-forward" {
			writeIn(t, w.top, "late.txt", "late\n")
			gitOut(t, w.top, "add", "late.txt")
			gitOut(t, w.top, "commit", "-q", "-m", "late")
		}
	})
	defer engine.SetLandHook(nil)
	_, err := e.land(w, w.top, false, "")
	if err == nil || errors.Is(err, land.ErrRefused) {
		t.Fatalf("err = %v", err)
	}
	land := w.head(t)
	if !strings.Contains(err.Error(), "land commit "+land[:7]) || !strings.Contains(err.Error(), "gogol land "+w.id+" again") {
		t.Errorf("message: %v", err)
	}
	if gitOut(t, w.top, "log", "-1", "--format=%s", "main") != "late" {
		t.Error("main moved by gogol")
	}
	if _, ok, _ := e.db.LastEvent(context.Background(), w.id, runmodel.EventLanded); ok {
		t.Error("recorded")
	}
}

func TestLandWorktreeWrittenDuringLand(t *testing.T) {
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	engine.SetLandHook(func(stage string) {
		if stage == "before-commit" {
			writeIn(t, w.wt.Root, "agent.txt", "late write\n")
		}
	})
	defer engine.SetLandHook(nil)
	_, err := e.land(w, w.top, false, "")
	if err == nil || errors.Is(err, land.ErrRefused) || !strings.Contains(err.Error(), "worktree changed while landing") {
		t.Fatalf("err = %v", err)
	}
	if gitOut(t, w.top, "rev-parse", "main") != w.wt.BaseCommit {
		t.Error("main moved")
	}
}

// The repository's hooks do not run during land.
func TestLandRunsNoHooks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	marker := filepath.Join(t.TempDir(), "ran")
	for _, h := range []string{"pre-commit", "post-commit", "post-merge", "reference-transaction", "post-checkout"} {
		p := filepath.Join(w.top, ".git", "hooks", h)
		os.WriteFile(p, []byte("#!/bin/sh\necho "+h+" >> "+marker+"\n"), 0o755)
	}
	if _, err := e.land(w, w.top, false, ""); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(marker); err == nil {
		t.Errorf("hooks ran: %s", b)
	}
}
