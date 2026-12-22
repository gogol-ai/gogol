package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// sandboxTasks is local.SandboxTasks.
func sandboxTasks(w *workflow.Workflow) (wrapped, own []string, write []string) {
	return local.SandboxTasks(w)
}

// checkSandbox is local.CheckSandbox: the engine's sandbox condition, which
// the command checks first to show its warnings.
func checkSandbox(ctx context.Context, w *workflow.Workflow, stateDir, workDir string) (warnings []string, err error) {
	return local.CheckSandbox(ctx, w, stateDir, workDir)
}

// sandboxLine describes a run's sandbox for the start of a run and for
// status, "" if it has none.
func sandboxLine(w *workflow.Workflow) string {
	if !w.Sandbox {
		return ""
	}
	wrapped, own, _ := sandboxTasks(w)
	var parts []string
	if len(wrapped) > 0 {
		parts = append(parts, fmt.Sprintf("%s confines %s", sandbox.Mechanism(), strings.Join(sorted(wrapped), ", ")))
	}
	if len(own) > 0 {
		parts = append(parts, fmt.Sprintf("%s: the runner's own sandbox", strings.Join(sorted(own), ", ")))
	}
	if len(parts) == 0 {
		return ""
	}
	return "Sandbox:  " + strings.Join(parts, "; ")
}

func sorted(s []string) []string {
	out := append([]string{}, s...)
	sort.Strings(out)
	return out
}
