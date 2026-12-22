package workflowfile

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// A review block is parsed into the task, its timeout defaults to the
// task's, and the snapshot keeps it; a task without one has none.
func TestParseReview(t *testing.T) {
	w, err := parseTasks(t, `  - id: a
    executor: agent
    runner: claude
    prompt: p.md
    timeout: 20m
    checks: [{name: t, command: "true"}]
    review:
      runner: codex
      prompt: prompts/review.md
      model: gpt-5
      permission_mode: read-only
      max_budget_usd: 1.5
  - {id: b, executor: agent, runner: claude, prompt: p.md, review: {runner: codex, prompt: r.md, timeout: 5m, allowed_tools: [Read, Grep]}}
  - {id: c, executor: agent, runner: claude, prompt: p.md}
`)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := w.Task("a")
	r := a.Review
	if r == nil || r.Timeout != 20*time.Minute || r.Config[workflow.ConfigRunner] != "codex" || r.Config[workflow.ConfigPromptFile] != "prompts/review.md" ||
		r.Config[workflow.ConfigModel] != "gpt-5" || r.Config[workflow.ConfigPermissionMode] != "read-only" || r.CapUSD() != 1.5 {
		t.Fatalf("review = %+v", r)
	}
	if !a.Exclusive() || a.Guarded() {
		t.Error("a reviewed task runs alone but is not guarded")
	}
	b, _ := w.Task("b")
	if b.Review.Timeout != 5*time.Minute || b.Review.Config[workflow.ConfigAllowedTools] != "Read,Grep" {
		t.Errorf("b review = %+v", b.Review)
	}
	c, _ := w.Task("c")
	if c.Review != nil || c.Exclusive() || c.Review.CapUSD() != 0 {
		t.Errorf("c review = %+v", c.Review)
	}
	data, _ := json.Marshal(w)
	var back workflow.Workflow
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	ba, _ := back.Task("a")
	if ba.Review == nil || ba.Review.Timeout != r.Timeout || ba.Review.Config[workflow.ConfigModel] != "gpt-5" {
		t.Errorf("snapshot round trip: %+v", ba.Review)
	}
	// A snapshot from before reviews existed has none.
	var old workflow.Workflow
	if err := json.Unmarshal([]byte(`{"version":"v1","name":"x","tasks":[{"id":"a","executor":"agent"}]}`), &old); err != nil || old.Tasks[0].Review != nil {
		t.Errorf("old snapshot: %+v %v", old.Tasks, err)
	}
}

func TestReviewRules(t *testing.T) {
	const agent = "executor: agent, runner: claude, prompt: p.md"
	for name, c := range map[string]struct{ exec, task, want string }{
		"shell task":     {"", "{id: s, executor: shell, command: ls, review: {runner: codex, prompt: r.md}}", "review is only allowed on agent tasks"},
		"no runner":      {"", "{id: a, " + agent + ", review: {prompt: r.md}}", "review requires a runner"},
		"no prompt":      {"", "{id: a, " + agent + ", review: {runner: codex}}", "review requires a prompt file"},
		"empty":          {"", "{id: a, " + agent + ", review: {}}", "review requires a runner"},
		"unknown key":    {"", "{id: a, " + agent + ", review: {runner: codex, prompt: r.md, bogus: 1}}", "bogus"},
		"dash model":     {"", "{id: a, " + agent + ", review: {runner: codex, prompt: r.md, model: --yolo}}", `review.model "--yolo" must not start with "-"`},
		"bad timeout":    {"", "{id: a, " + agent + ", review: {runner: codex, prompt: r.md, timeout: soon}}", "invalid review.timeout"},
		"long timeout":   {"", "{id: a, " + agent + ", review: {runner: codex, prompt: r.md, timeout: 999h}}", "review.timeout must be positive"},
		"no tools":       {"", "{id: a, " + agent + ", review: {runner: codex, prompt: r.md, allowed_tools: []}}", "review.allowed_tools must list at least one tool"},
		"zero cap":       {"", "{id: a, " + agent + ", review: {runner: codex, prompt: r.md, max_budget_usd: 0}}", "review.max_budget_usd must be a positive number"},
		"uncapped":       {"execution: {max_spend_usd: 10}\n", "{id: a, " + agent + ", max_budget_usd: 2, review: {runner: codex, prompt: r.md}}", "execution.max_spend_usd needs review.max_budget_usd"},
		"caps too large": {"execution: {max_spend_usd: 10}\n", "{id: a, " + agent + ", max_budget_usd: 8, review: {runner: codex, prompt: r.md, max_budget_usd: 3}}", "one attempt could need 11.00"},
	} {
		_, err := Parse(strings.NewReader("version: v1\nname: x\n" + c.exec + "tasks:\n  - " + c.task + "\n"))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	if _, err := Parse(strings.NewReader("version: v1\nname: x\nexecution: {max_spend_usd: 10}\ntasks:\n  - {id: a, " + agent +
		", max_budget_usd: 7, review: {runner: codex, prompt: r.md, max_budget_usd: 3}}\n")); err != nil {
		t.Errorf("caps that fit: %v", err)
	}
}

func TestReviewWarnings(t *testing.T) {
	w, err := parseTasks(t, `  - {id: same, executor: agent, runner: claude, prompt: p.md, review: {runner: claude, prompt: r.md}}
  - {id: samemodel, executor: agent, runner: claude, prompt: p.md, model: opus, checks: [{name: t, command: "true"}], review: {runner: claude, prompt: r.md, model: opus}}
  - {id: other, executor: agent, runner: claude, prompt: p.md, checks: [{name: t, command: "true"}], review: {runner: claude, prompt: r.md, model: haiku}}
`)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(workflow.Warnings(w), "\n")
	for _, want := range []string{
		`task "same": the reviewer is the same model as the worker (runner "claude", its default model)`,
		`task "same": reviewed task has no checks`,
		`task "samemodel": the reviewer is the same model as the worker (runner "claude", model "opus")`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("warnings lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `task "other": the reviewer`) || strings.Contains(got, `task "samemodel": reviewed task has no checks`) {
		t.Errorf("unexpected warning:\n%s", got)
	}
}
