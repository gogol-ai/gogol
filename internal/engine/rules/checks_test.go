//go:build unix

package rules_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func checksIn(t *testing.T, ctx context.Context, checks []workflow.Check) []runmodel.CheckRecord {
	t.Helper()
	dir := t.TempDir()
	req := executor.Request{RunID: "r", TaskID: "t", Attempt: 1, WorkDir: dir, KillGrace: 100 * time.Millisecond}
	return rules.RunChecksIn(ctx, &shell.Executor{}, checks, req, func(c workflow.Check) (string, string) {
		return filepath.Join(dir, c.Name+".out"), filepath.Join(dir, c.Name+".err")
	})
}

// RunChecksIn runs every check, also after one fails.
func TestRunChecksInRunsAll(t *testing.T) {
	t.Parallel()
	recs := checksIn(t, context.Background(), []workflow.Check{
		{Name: "a", Command: "true", Timeout: time.Minute},
		{Name: "b", Command: "exit 3", Timeout: time.Minute},
		{Name: "c", Command: "true", Timeout: time.Minute},
	})
	if len(recs) != 3 || !recs[0].Passed() || recs[1].Outcome != executor.OutcomeFailed || *recs[1].ExitCode != 3 || !recs[2].Passed() {
		t.Fatalf("recs = %+v", recs)
	}
	if recs[2].StdoutPath == "" || filepath.Base(recs[2].StdoutPath) != "c.out" {
		t.Errorf("log path: %q", recs[2].StdoutPath)
	}
}

func TestRunChecksInTimeoutAndCancel(t *testing.T) {
	t.Parallel()
	recs := checksIn(t, context.Background(), []workflow.Check{{Name: "slow", Command: "sleep 30", Timeout: 200 * time.Millisecond}})
	if len(recs) != 1 || recs[0].Outcome != executor.OutcomeTimeout {
		t.Fatalf("timeout: %+v", recs)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	recs = checksIn(t, ctx, []workflow.Check{{Name: "slow", Command: "sleep 30", Timeout: time.Minute}})
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("cancel took %v", d)
	}
	if len(recs) != 1 || recs[0].Outcome != executor.OutcomeCancelled {
		t.Fatalf("cancel: %+v", fmt.Sprint(recs))
	}
}
