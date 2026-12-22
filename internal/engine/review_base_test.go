//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The diff of a review is of the task since it started. These
// tests use real git repositories with no system or global configuration.

func baseRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := gitRepo(t, files)
	gitIn(t, dir, "commit", "-qm", "init")
	return dir
}

const humanReply = `{"verdict":"human","reason":"not sure"}`

// section returns the lines of the block under heading "## name" up to the
// next heading or the end of the block.
func section(block, name string) string {
	_, rest, ok := strings.Cut(block, "## "+name+"\n")
	if !ok {
		return "<missing>"
	}
	if i := strings.Index(rest, "## "); i >= 0 {
		rest = rest[:i]
	}
	return strings.TrimSuffix(rest, "--- end of gogol block ---\n")
}

func wantSection(t *testing.T, block, name, want string) {
	t.Helper()
	if got := section(block, name); got != want {
		t.Errorf("section %q = %q, want %q\nblock:\n%s", name, got, want, block)
	}
}

func baseHash(t *testing.T, e *env, id, task string, attempt int) string {
	t.Helper()
	s, err := guard.Load(filepath.Join(e.stateDir, "runs", id, "guard", fmt.Sprintf("%s.%d", task, attempt)))
	if err != nil {
		t.Fatal(err)
	}
	return s.Hash()
}

// A review after a retry sees the whole change: attempt 1 does the work (a commit and an untracked
// file) and its worker answers human, so no review runs; after --retry,
// attempt 2 changes nothing. Its reviewer still gets the whole change,
// against the tree at the start of the task, and the record names the base.
func TestReviewRetryAfterHuman(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		if r.Attempt == 1 {
			writeIn(t, dir, "a.go", "package a\n\nfunc New() {}\n")
			gitIn(t, dir, "commit", "-qam", "worker commits")
			writeIn(t, dir, "b.go", "package a // untracked\n")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: humanReply}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	w := `
  - {id: a, ` + agentTask + `, ` + reviewSpec + `, checks: [{name: t, command: "true"}]}
`
	id, res := e.runIn(t, agent, w, dir)
	if res.Status != runmodel.RunNeedsHuman || agent.reviewCount() != 0 {
		t.Fatalf("res = %+v, reviews = %d", res, agent.reviewCount())
	}
	if _, err := os.Stat(filepath.Join(e.stateDir, "runs", id, "guard", "a.1", "end.json")); err != nil {
		t.Fatalf("attempt 1 left no end.json: %v", err)
	}
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded || agent.reviewCount() != 1 {
		t.Fatalf("res=%+v err=%v reviews=%d", res, err, agent.reviewCount())
	}
	block := agent.reviews[0].Agent.Review
	h1 := baseHash(t, e, id, "a", 1)
	for _, want := range []string{
		"task: a, attempt 2, iteration 1",
		"diff base: tree at the start of task a (taken in attempt 1, iteration 1), sha256 " + h1,
		"+func New() {}", "+package a // untracked", "## diff since the task started (",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}
	wantSection(t, block, "changed paths since the task started", "modified a.go\ncreated b.go\n")
	wantSection(t, block, "changed in this attempt", "none\n")
	wantSection(t, block, "changed between attempts of this task, not by it", "none\n")
	r := e.lastAttempt(id, "a").Review
	if r == nil || r.BaseAttempt != 1 || r.BaseTreeSHA256 != h1 || r.ChangedPaths != 2 || r.AttemptChangedPaths != 0 ||
		r.BetweenChangedPaths == nil || *r.BetweenChangedPaths != 0 || r.DiffBytes == 0 {
		t.Fatalf("review = %+v", r)
	}
	diff, err := os.ReadFile(filepath.Join(e.stateDir, r.DiffPath))
	if err != nil || !strings.Contains(string(diff), "+func New() {}") {
		t.Errorf("stored diff: %v\n%s", err, diff)
	}
	var bf struct {
		BaseAttempt int    `json:"base_attempt"`
		BaseTree    string `json:"base_tree_sha256"`
	}
	data, err := os.ReadFile(filepath.Join(e.stateDir, filepath.Dir(r.DiffPath), "base.json"))
	if err != nil || json.Unmarshal(data, &bf) != nil || bf.BaseAttempt != 1 || bf.BaseTree != h1 {
		t.Errorf("base.json = %s, %v", data, err)
	}
	ev := e.lastEvent(id, "a", "task.succeeded")
	if !strings.Contains(ev, `"review_base_attempt":1`) || !strings.Contains(ev, `"review_base_tree_sha256":"`+h1+`"`) {
		t.Errorf("event lacks the base: %s", ev)
	}
}

// The reviewer of iteration 2 of a loop gets the whole change of the task,
// not only the fix; the worker's feedback says what that review judged.
func TestReviewContinuedIteration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"c.go": "package a // c\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		if r.Iteration == 1 {
			writeIn(t, dir, "a.go", "package a\n\nfunc A() int { return 1 }\n")
		} else {
			writeIn(t, dir, "a.go", "package a\n\nfunc A() int { return 2 }\n")
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass, SessionID: "s"}}
	}
	agent.review = func(_ context.Context, r executor.Request) executor.Result {
		if r.Iteration == 1 {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"fail","reason":"wrong value"}`}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	id, res, _ := runWFIn(t, e, agent, parseWF(t, `
  - {id: a, `+followTask+`, max_iterations: 3, `+reviewSpec+`, checks: [{name: t, command: "true"}]}
`), dir)
	if res.Status != runmodel.RunSucceeded || agent.reviewCount() != 2 {
		t.Fatalf("res = %+v, reviews = %d", res, agent.reviewCount())
	}
	block := agent.reviews[1].Agent.Review
	for _, want := range []string{"task: a, attempt 2, iteration 2",
		"diff base: tree at the start of task a (taken in attempt 1, iteration 1)",
		"+func A() int { return 2 }"} {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}
	wantSection(t, block, "changed paths since the task started", "created a.go\n")
	wantSection(t, block, "changed in this attempt", "modified a.go\n")
	if r := e.lastAttempt(id, "a").Review; r.BaseAttempt != 1 || r.ChangedPaths != 1 || r.AttemptChangedPaths != 1 {
		t.Errorf("review = %+v", r)
	}
	if fb := agent.works[1].Agent.Feedback; !strings.Contains(fb, "review scope: the reviewer saw the diff of the whole task since it started (attempt 1), not only of attempt 1\n") {
		t.Errorf("feedback lacks the review scope:\n%s", fb)
	}
}

// A dependency's change before the task started is not in its diff.
func TestReviewDependencyChangedTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"x.go": "package x\n", "a.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "build" {
			writeIn(t, dir, "x.go", "package x // built\n")
		} else {
			writeIn(t, dir, "a.go", "package a // implemented\n")
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	_, res, _ := runWFIn(t, e, agent, parseWF(t, `
  - {id: build, `+agentTask+`}
  - {id: implement, `+agentTask+`, depends_on: [build], `+reviewSpec+`}
`), dir)
	if res.Status != runmodel.RunSucceeded || agent.reviewCount() != 1 {
		t.Fatalf("res = %+v", res)
	}
	block := agent.reviews[0].Agent.Review
	wantSection(t, block, "changed paths since the task started", "modified a.go\n")
	if strings.Contains(block, "x.go") {
		t.Errorf("the dependency's change is in the block:\n%s", block)
	}
}

// A file an earlier attempt created and a later one deleted is not in the
// diff; the later attempt's own paths name both of its changes.
func TestReviewChangeUndone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"c.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		if r.Attempt == 1 {
			writeIn(t, dir, "tmp.txt", "scratch\n")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"fail","reason":"not yet"}`, SessionID: "s"}}
		}
		os.Remove(filepath.Join(dir, "tmp.txt"))
		writeIn(t, dir, "a.go", "package a // new\n")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass, SessionID: "s"}}
	}
	_, res, _ := runWFIn(t, e, agent, parseWF(t, `
  - {id: a, `+followTask+`, max_iterations: 2, `+reviewSpec+`, checks: [{name: t, command: "true"}]}
`), dir)
	if res.Status != runmodel.RunSucceeded || agent.reviewCount() != 1 {
		t.Fatalf("res = %+v, reviews = %d", res, agent.reviewCount())
	}
	block := agent.reviews[0].Agent.Review
	wantSection(t, block, "changed paths since the task started", "created a.go\n")
	wantSection(t, block, "changed in this attempt", "created a.go\ndeleted tmp.txt\n")
	if _, d, _ := strings.Cut(block, "## diff since the task started ("); strings.Contains(d, "tmp.txt") || !strings.Contains(d, "+package a // new") {
		t.Errorf("diff:\n%s", d)
	}
}

// An independent task that ran between a NeedsHuman attempt and the retry
// changed README.md: the reviewer is told, apart from the task's own paths.
// A person's edit before the retry is told the same way.
func TestReviewChangedBetweenAttempts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"a.go": "package a\n", "README.md": "readme\n", "NOTES": "n\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		if r.Attempt == 1 {
			writeIn(t, dir, "a.go", "package a // T\n")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: humanReply}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	agent.review = reviewReply(humanReply)
	w := `
  - {id: a, ` + agentTask + `, ` + reviewSpec + `}
  - {id: x, executor: shell, command: "echo edited >> README.md"}
`
	id, res := e.runIn(t, agent, w, dir)
	if res.Status != runmodel.RunNeedsHuman || readIn(t, dir, "README.md") != "readme\nedited\n" {
		t.Fatalf("res = %+v", res)
	}
	if x := e.lastAttempt(id, "x"); !x.StartedAt.After(e.attempts(id, "a")[0].StartedAt) {
		t.Fatalf("x did not run after attempt 1 of a")
	}
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunNeedsHuman || agent.reviewCount() != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	block := agent.reviews[0].Agent.Review
	wantSection(t, block, "changed paths since the task started", "modified README.md\nmodified a.go\n")
	wantSection(t, block, "changed in this attempt", "none\n")
	wantSection(t, block, "changed between attempts of this task, not by it",
		"modified README.md (after attempt 1, before attempt 2)\n")
	if r := e.lastAttempt(id, "a").Review; r.BetweenChangedPaths == nil || *r.BetweenChangedPaths != 1 {
		t.Errorf("review = %+v", r)
	}

	// A person edits NOTES before the next retry.
	writeIn(t, dir, "NOTES", "changed by a person\n")
	agent.review = nil
	res, err = e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded || agent.reviewCount() != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	wantSection(t, agent.reviews[1].Agent.Review, "changed between attempts of this task, not by it",
		"modified README.md (after attempt 1, before attempt 2)\nmodified NOTES (after attempt 2, before attempt 3)\n")
}

// An attempt interrupted by a crash left no record of its final tree: the
// next review says the changes between them are unknown. Its review
// directory, from an older binary (no base.json), recovers as before.
func TestReviewInterruptedEarlierAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"a.go": "package a\n"})
	id := crashedInReview(t, e, `
  - {id: a, `+agentTask+`, `+reviewSpec+`}
`, dir)
	agent := &reviewAgent{}
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded || agent.reviewCount() != 1 {
		t.Fatalf("res=%+v err=%v reviews=%d", res, err, agent.reviewCount())
	}
	block := agent.reviews[0].Agent.Review
	wantSection(t, block, "changed paths since the task started", "modified a.go\n")
	wantSection(t, block, "changed between attempts of this task, not by it",
		"unknown after attempt 1 (no record of the tree it left)\n")
	if r := e.lastAttempt(id, "a").Review; r.BaseAttempt != 1 || r.BetweenChangedPaths != nil {
		t.Errorf("review = %+v", r)
	}
}

// A task that changed nothing is reviewed: the block states it, and a pass
// lets the attempt succeed.
func TestReviewEmptyDiff(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(context.Context, executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	id, res := e.runIn(t, agent, `
  - {id: a, `+agentTask+`, `+reviewSpec+`, checks: [{name: t, command: "true"}]}
`, dir)
	if res.Status != runmodel.RunSucceeded || agent.reviewCount() != 1 {
		t.Fatalf("res = %+v", res)
	}
	block := agent.reviews[0].Agent.Review
	wantSection(t, block, "changed paths since the task started", "none\n")
	wantSection(t, block, "diff since the task started",
		"no change since the task started: the reviewed tree equals the base tree\n")
	if r := e.lastAttempt(id, "a").Review; r.BaseAttempt != 1 || r.ChangedPaths != 0 || r.Verdict != runmodel.VerdictPass ||
		r.TreeSHA256 != r.BaseTreeSHA256 {
		t.Errorf("review = %+v", r)
	}
}

// A task-start copy altered in the state directory stops the review: no
// reviewer runs and the task waits for a person.
func TestReviewBaseCopyAltered(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		if r.Attempt == 1 {
			writeIn(t, dir, "a.go", "package a // work\n")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: humanReply}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	id, res := e.runIn(t, agent, `
  - {id: a, `+agentTask+`, `+reviewSpec+`}
`, dir)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	writeIn(t, filepath.Join(e.stateDir, "runs", id, "guard", "a.1", "files"), "a.go", "package a // forged base\n")
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunNeedsHuman || agent.reviewCount() != 0 {
		t.Fatalf("res=%+v err=%v reviews=%d", res, err, agent.reviewCount())
	}
	a := e.lastAttempt(id, "a")
	if a.Error != "review did not finish: the task-start copy of a.go does not match its record" || a.Review != nil {
		t.Errorf("attempt = %+v", a)
	}
}

// A reviewer that deletes a file attempt 1 created and attempt 2 left alone
// gets it restored from the task-start side of the review: live here, and
// after a crash in TestRecoverRetriedReview.
func TestReviewerDeleteRestoredFromBase(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"c.go": "package a\n", "keep.go": "package a // keep\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		if r.Attempt == 1 {
			writeIn(t, dir, "a.go", "package a // attempt 1\n")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: humanReply}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	agent.review = func(_ context.Context, r executor.Request) executor.Result {
		os.Remove(filepath.Join(dir, "a.go"))
		os.Remove(filepath.Join(dir, "keep.go"))
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	id, _ := e.runIn(t, agent, `
  - {id: a, `+agentTask+`, `+reviewSpec+`}
`, dir)
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	a := e.lastAttempt(id, "a")
	if a.ErrorClass != executor.ClassViolation || a.Review == nil || len(a.Review.Violations) != 2 {
		t.Fatalf("attempt = %+v", a)
	}
	for _, v := range a.Review.Violations {
		if !v.Restored || v.Rule != guard.RuleReadOnly {
			t.Errorf("violation = %+v", v)
		}
	}
	if readIn(t, dir, "a.go") != "package a // attempt 1\n" || readIn(t, dir, "keep.go") != "package a // keep\n" {
		t.Error("not restored to the reviewed tree")
	}
}

// The orchestrator died while the reviewer of attempt 2 ran, after it
// deleted a.go, which attempt 1 created: resume restores a.go from the
// copies its review recorded (base.json names attempt 1), records the
// violation, and keeps the base in the record.
func TestRecoverRetriedReview(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	dir := baseRepo(t, map[string]string{"c.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		writeIn(t, dir, "a.go", "package a // attempt 1\n")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: humanReply}}
	}
	w := `
  - {id: a, ` + agentTask + `, ` + reviewSpec + `}
`
	id, res := e.runIn(t, agent, w, dir)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	// Attempt 2 as it stood when the orchestrator died during its review:
	// its snapshot, its review directory as prepareInput writes it, and
	// the reviewer's deletion.
	for _, tr := range []runmodel.Transition{
		{RunID: id, TaskID: "a", From: runmodel.NeedsHuman, To: runmodel.Pending, Event: "task.pending", At: time.Now()},
		{RunID: id, TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: time.Now(),
			StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}},
	} {
		if _, err := e.db.Transition(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	run := filepath.Join(e.stateDir, "runs", id)
	if err := guard.TakeAll(ctx, dir, e.stateDir, filepath.Join(run, "guard", "a.2"), guard.Rules{}); err != nil {
		t.Fatal(err)
	}
	base, _ := guard.Load(filepath.Join(run, "guard", "a.1"))
	after, _ := guard.Scan(ctx, dir, e.stateDir)
	rdir := filepath.Join(run, "review", "a.2")
	if err := guard.CopyFiles(dir, filepath.Join(rdir, "after"), after, []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	bf, _ := json.Marshal(map[string]any{"base_attempt": 1, "base_tree_sha256": base.Hash(),
		"between": []map[string]any{{"after_attempt": 1, "before_attempt": 2}}})
	if err := os.WriteFile(filepath.Join(rdir, "base.json"), bf, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := guard.SaveFile(after, filepath.Join(rdir, "tree.json")); err != nil {
		t.Fatal(err)
	}
	if err := e.db.SetAttemptProcess(ctx, e.attempts(id, "a")[1].ID, 1, "", ""); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "a.go"))

	res, err := e.verifyEngine(agent).Resume(ctx, id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if readIn(t, dir, "a.go") != "package a // attempt 1\n" {
		t.Error("a.go not restored")
	}
	a := e.attempts(id, "a")[1]
	if a.ErrorClass != executor.ClassViolation || a.Review == nil || len(a.Review.Violations) != 1 ||
		a.Review.Violations[0].Path != "a.go" || !a.Review.Violations[0].Restored {
		t.Fatalf("attempt = %+v, review = %+v", a, a.Review)
	}
	if r := a.Review; r.BaseAttempt != 1 || r.BaseTreeSHA256 != base.Hash() || r.ChangedPaths != 1 || r.AttemptChangedPaths != 0 ||
		r.BetweenChangedPaths == nil || *r.BetweenChangedPaths != 0 {
		t.Errorf("review = %+v", r)
	}
}

// Each attempt of a reviewed task that ran its work records the tree it
// left, whatever its end; a task without a review records none.
func TestEndManifests(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		writeIn(t, dir, r.TaskID+".txt", fmt.Sprintf("%s %d\n", r.TaskID, r.Attempt))
		switch r.TaskID {
		case "failed":
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"fail","reason":"no"}`}}
		case "human":
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: humanReply}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	for task, want := range map[string]runmodel.TaskState{"failed": runmodel.Failed, "human": runmodel.NeedsHuman, "ok": runmodel.Succeeded, "plain": runmodel.Succeeded} {
		extra := reviewSpec
		if task == "plain" {
			extra = `protected_files: ["*_test.go"]`
		}
		id, _ := e.runIn(t, agent, `
  - {id: `+task+`, `+agentTask+`, `+extra+`}
`, dir)
		e.wantStates(id, map[string]runmodel.TaskState{task: want})
		end, err := guard.LoadFile(filepath.Join(e.stateDir, "runs", id, "guard", task+".1", "end.json"))
		if task == "plain" {
			if err == nil {
				t.Error("a task without a review recorded end.json")
			}
			continue
		}
		cur, serr := guard.Scan(context.Background(), dir, e.stateDir)
		if err != nil || serr != nil || end.Hash() != cur.Hash() {
			t.Errorf("%s: end.json is not the tree the attempt left: %v %v", task, err, serr)
		}
		if _, ok := end.Files[task+".txt"]; !ok {
			t.Errorf("%s: end.json lacks the attempt's file", task)
		}
	}
}

// When the judgement cannot be stored, the failure record keeps the base.
func TestReviewBaseKeptOnPersistFailure(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := baseRepo(t, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		writeIn(t, dir, "a.go", "package a // w\n")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	e.store.failJudgement.Store(true)
	id, res := e.runIn(t, agent, `
  - {id: a, `+agentTask+`, `+reviewSpec+`}
`, dir)
	e.store.failJudgement.Store(false)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	a := e.lastAttempt(id, "a")
	if r := a.Review; r == nil || r.BaseAttempt != 1 || r.BaseTreeSHA256 == "" || r.ChangedPaths != 1 || r.AttemptChangedPaths != 1 {
		t.Fatalf("attempt = %+v, review = %+v", a, a.Review)
	}
}
