//go:build unix

package cli_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

type jsonStatus struct {
	SchemaVersion      int    `json:"schema_version"`
	RunID              string `json:"run_id"`
	Workflow           string `json:"workflow"`
	Status             string `json:"status"`
	Replayed           bool   `json:"replayed"`
	OrchestratorActive *bool  `json:"orchestrator_active"`
	Journal            struct {
		Events int    `json:"events"`
		Head   string `json:"head"`
	} `json:"journal"`
	Tasks []jsonStatusTask `json:"tasks"`
}

type jsonStatusTask struct {
	ID        string   `json:"id"`
	State     string   `json:"state"`
	Attempts  int      `json:"attempts"`
	BlockedBy []string `json:"blocked_by"`
	Refusal   *struct {
		Kind      string  `json:"kind"`
		LimitUSD  float64 `json:"limit_usd"`
		SpentUSD  float64 `json:"spent_usd"`
		NeededUSD float64 `json:"needed_usd"`
	} `json:"refusal"`
	Probe *struct {
		Attempt int    `json:"attempt"`
		Result  string `json:"result"`
		Reason  string `json:"reason"`
	} `json:"probe"`
	Adopted     bool `json:"adopted"`
	LastAttempt *struct {
		Number     int        `json:"number"`
		Outcome    string     `json:"outcome"`
		FinishedAt *time.Time `json:"finished_at"`
		Checks     []struct {
			Name     string `json:"name"`
			Outcome  string `json:"outcome"`
			ExitCode *int   `json:"exit_code"`
		} `json:"checks"`
	} `json:"last_attempt"`
	Decision *struct {
		Cause       string   `json:"cause"`
		Reason      string   `json:"reason"`
		Actions     []string `json:"actions"`
		Assumptions []struct {
			ID       string `json:"id"`
			Decision string `json:"decision"`
		} `json:"assumptions"`
	} `json:"decision"`
}

func readJSONStatus(t *testing.T, dir, state, id string) jsonStatus {
	t.Helper()
	out, stderr, code := gogol(t, dir, "status", id, "--json", "--state-dir", state)
	if code != 0 || stderr != "" {
		t.Fatalf("status exit %d: %s\n%s", code, out, stderr)
	}
	var report jsonStatus
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("status did not emit a single JSON document: %v\n%s", err, out)
	}
	return report
}

func TestStatusJSONFailedRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: checked
tasks:
  - id: build
    executor: shell
    command: "true"
    checks:
      - {name: test, command: "exit 7"}
  - {id: deploy, executor: shell, depends_on: [build], command: "true"}
`)
	out, stderr, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("run exit %d: %s\n%s", code, out, stderr)
	}
	id := runID(t, out)
	if out, stderr, code := gogol(t, dir, "resume", id, "--retry", "build", "--state-dir", state); code != 1 {
		t.Fatalf("resume exit %d: %s\n%s", code, out, stderr)
	}
	report := readJSONStatus(t, dir, state, id)
	if report.SchemaVersion != 1 || report.RunID != id || report.Workflow != "checked" || report.Status != "failed" {
		t.Fatalf("run status: %+v", report)
	}
	if report.Journal.Events == 0 || len(report.Journal.Head) != 64 {
		t.Fatalf("journal status: %+v", report.Journal)
	}
	if out, stderr, code := gogol(t, dir, "journal", id, "--expect-head", report.Journal.Head, "--state-dir", state); code != 0 {
		t.Fatalf("journal exit %d: %s\n%s", code, out, stderr)
	}
	if len(report.Tasks) != 2 {
		t.Fatalf("tasks: %+v", report.Tasks)
	}
	build, deploy := report.Tasks[0], report.Tasks[1]
	if build.ID != "build" || build.State != "failed" || build.Attempts != 2 || build.LastAttempt == nil || build.LastAttempt.Number != 2 {
		t.Fatalf("build: %+v", build)
	}
	checks := build.LastAttempt.Checks
	if len(checks) != 1 || checks[0].Name != "test" || checks[0].Outcome != "failed" || checks[0].ExitCode == nil || *checks[0].ExitCode != 7 {
		t.Fatalf("checks: %+v", checks)
	}
	if deploy.ID != "deploy" || deploy.State != "blocked" || deploy.LastAttempt != nil || !slices.Equal(deploy.BlockedBy, []string{"build"}) {
		t.Fatalf("deploy: %+v", deploy)
	}
	out, stderr, code = gogol(t, dir, "status", "unknown", "--json", "--state-dir", state)
	if code != 1 || out != "" || !strings.Contains(stderr, "not found") {
		t.Fatalf("unknown run exit %d: stdout %q, stderr %q", code, out, stderr)
	}
}

func TestStatusJSONDecisions(t *testing.T) {
	t.Parallel()
	dir, wf, state := assumedProject(t, assumedWF)
	out, stderr, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("run exit %d: %s\n%s", code, out, stderr)
	}
	report := readJSONStatus(t, dir, state, runID(t, out))
	if report.Status != "needs_human" || len(report.Tasks) != 2 {
		t.Fatalf("run status: %+v", report)
	}
	api, judge := report.Tasks[0], report.Tasks[1]
	if api.ID != "api" || api.State != "needs_human" || api.Decision == nil || api.Decision.Cause != "assumptions" {
		t.Fatalf("api: %+v", api)
	}
	if !slices.Equal(api.Decision.Actions, []string{"retry", "reject", "assumption-decisions"}) {
		t.Fatalf("assumption actions: %v", api.Decision.Actions)
	}
	items := api.Decision.Assumptions
	if len(items) != 2 || items[0].ID != "a1.1" || items[0].Decision != "Store timestamps in UTC" {
		t.Fatalf("assumptions: %+v", items)
	}
	if judge.ID != "judge" || judge.Decision == nil || judge.Decision.Cause != "review" || !strings.Contains(judge.Decision.Reason, "unsure") ||
		!slices.Equal(judge.Decision.Actions, []string{"retry", "reject"}) {
		t.Fatalf("review decision: %+v", judge.Decision)
	}
}

func TestStatusJSONBudgetRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		execution string
		limit     float64
		spent     float64
		attempts  int
	}{
		{name: "before first attempt", execution: "max_spend_usd: 2", limit: 2, spent: 0.5},
		{name: "before next attempt", execution: "max_spend_usd: 4", limit: 4, spent: 2.5, attempts: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, wf, state := budgetProject(t, tc.execution)
			if tc.attempts == 0 {
				// The first task spends part of a valid budget, leaving too
				// little to reserve the next task's per-attempt cap.
				wf = writeWF(t, dir, `
version: v1
name: budget
execution: {max_spend_usd: 2}
tasks:
  - {id: prep, executor: agent, runner: fake, prompt: prompts/do.md, max_budget_usd: 2}
  - {id: implement, executor: agent, runner: fake, prompt: prompts/do.md, max_budget_usd: 2, depends_on: [prep]}
`)
			}
			out, stderr, code := gogol(t, dir, "run", wf, "--state-dir", state)
			if code != 1 {
				t.Fatalf("run exit %d: %s\n%s", code, out, stderr)
			}
			tasks := readJSONStatus(t, dir, state, runID(t, out)).Tasks
			index := slices.IndexFunc(tasks, func(task jsonStatusTask) bool { return task.ID == "implement" })
			if index < 0 {
				t.Fatalf("implement missing from status: %+v", tasks)
			}
			task := tasks[index]
			if task.ID != "implement" || task.State != "failed" || task.Attempts != tc.attempts {
				t.Fatalf("budget-refused task: %+v", task)
			}
			if tc.attempts == 0 && task.LastAttempt != nil || tc.attempts != 0 && (task.LastAttempt == nil || task.LastAttempt.Number != tc.attempts) {
				t.Fatalf("last attempt = %+v, count %d", task.LastAttempt, tc.attempts)
			}
			refusal := task.Refusal
			if refusal == nil || refusal.Kind != "spend" || refusal.LimitUSD != tc.limit || refusal.SpentUSD != tc.spent || refusal.NeededUSD != 2 {
				t.Fatalf("refusal: %+v", refusal)
			}
		})
	}
}

func TestStatusJSONRunningAndReplayed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, state := t.TempDir(), t.TempDir()
	s, err := sqlite.Open(ctx, filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id := engine.NewRunID(time.Now())
	now := time.Now()
	err = s.CreateRun(ctx, runmodel.NewRun{
		ID: id, Name: "replayed", WorkDir: dir, Snapshot: []byte(`{"tasks":[{"id":"a","executor":"agent"}]}`),
		SHA256: "status-fixture", TaskIDs: []string{"a"}, At: now,
		Replay: &runmodel.ReplayMarker{Cassette: strings.Repeat("a", 64), SourceRun: id},
	})
	if err != nil {
		t.Fatal(err)
	}
	release, err := rundir.Lock(state, id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := s.Transition(ctx, runmodel.Transition{
		RunID: id, TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: now, StartAttempt: &runmodel.AttemptStart{},
	}); err != nil {
		t.Fatal(err)
	}
	report := readJSONStatus(t, dir, state, id)
	task := report.Tasks[0]
	a := task.LastAttempt
	if !report.Replayed || report.Status != "running" || report.OrchestratorActive == nil || !*report.OrchestratorActive ||
		task.State != "running" || a == nil || a.Number != 1 || a.Outcome != "" || a.FinishedAt != nil || a.Checks == nil || len(a.Checks) != 0 {
		t.Fatalf("running replay: %+v, task: %+v, attempt: %+v", report, task, a)
	}

	if _, err := s.Transition(ctx, runmodel.Transition{
		RunID: id, TaskID: "a", From: runmodel.Running, To: runmodel.NeedsHuman, Event: "task.needs_human", At: now,
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictHuman, WaitCause: runmodel.WaitAgent},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunStatus(ctx, id, runmodel.RunNeedsHuman, now); err != nil {
		t.Fatal(err)
	}
	report = readJSONStatus(t, dir, state, id)
	decision := report.Tasks[0].Decision
	if !report.Replayed || report.Status != "needs_human" || report.OrchestratorActive != nil ||
		decision == nil || decision.Cause != "agent" || decision.Actions == nil || len(decision.Actions) != 0 {
		t.Fatalf("replayed decision: %+v, run: %+v", decision, report)
	}
}
