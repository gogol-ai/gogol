package local

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Sandbox returns the engine's SandboxCheck on this machine: CheckSandbox.
func Sandbox() engine.SandboxCheck { return osSandbox{} }

type osSandbox struct{}

func (osSandbox) CheckSandbox(ctx context.Context, w *workflow.Workflow, stateDir, workDir string) ([]string, error) {
	return CheckSandbox(ctx, w, stateDir, workDir)
}

// SandboxTasks splits the agents of w into those the run's sandbox wraps and
// those whose runner confines itself, and collects the paths the wrapped
// ones may write besides the working directory. A task stands for its worker
// and its reviewer; a reviewer on the other side of the split than its
// worker is named apart, as "<task> (review)".
func SandboxTasks(w *workflow.Workflow) (wrapped, own []string, write []string) {
	write = append(write, w.SandboxWrite...)
	// confines tells whether the runner in cfg confines itself. One that
	// cannot be read is reported when the task runs, and counts as wrapped.
	confines := func(cfg map[string]string) bool {
		spec, err := runner.SpecFromConfig(cfg)
		if err != nil {
			return false
		}
		if !spec.OwnSandbox {
			write = append(write, spec.SandboxWrite...)
		}
		return spec.OwnSandbox
	}
	add := func(confined bool, name string) {
		if confined {
			own = append(own, name)
		} else {
			wrapped = append(wrapped, name)
		}
	}
	for _, t := range w.Tasks {
		if !t.Caps().Sandboxed {
			continue
		}
		worker := confines(t.Config)
		add(worker, t.ID)
		if t.Review == nil {
			continue
		}
		if reviewer := confines(t.Review.Config); reviewer != worker {
			add(reviewer, t.ID+" (review)")
		}
	}
	return wrapped, own, write
}

// Unconfined is the warning for a run of w whose agents nothing confines
// although no one chose that, "" when there is nothing to say.
func Unconfined(w *workflow.Workflow) string {
	if w.Sandbox || w.SandboxChosen {
		return ""
	}
	wrapped, _, _ := SandboxTasks(w)
	if len(wrapped) == 0 {
		return ""
	}
	return fmt.Sprintf("no sandbox: the agents of %s run with your privileges and can read and write whatever you can; "+
		"--sandbox (or execution.sandbox: true) confines them, --no-sandbox (or execution.sandbox: false) accepts this", strings.Join(wrapped, ", "))
}

// CheckSandbox refuses a run whose sandbox cannot work, before anything is
// created: no OS sandbox on this machine for an agent that needs it, a
// writable path inside the state directory, or a denied path that hides
// what an agent needs. It returns warnings for what stays unconfined.
func CheckSandbox(ctx context.Context, w *workflow.Workflow, stateDir, workDir string) (warnings []string, err error) {
	if !w.Sandbox {
		return nil, nil
	}
	wrapped, own, write := SandboxTasks(w)
	if len(wrapped)+len(own) == 0 {
		return []string{"the sandbox has no effect: the workflow has no agent tasks (shell tasks are not sandboxed)"}, nil
	}
	if len(own) > 0 && len(w.SandboxDenyRead) > 0 {
		warnings = append(warnings, fmt.Sprintf("execution.sandbox_deny_read does not apply to %s: the runner's own sandbox confines it, not gogol's", strings.Join(own, ", ")))
	}
	if len(wrapped) > 0 {
		if err := sandbox.Check(); err != nil {
			return nil, fmt.Errorf("the run asks for a sandbox for task(s) %s: %v; run without --sandbox (or execution.sandbox) to run unconfined", strings.Join(wrapped, ", "), err)
		}
	}
	state := sandbox.Resolve(stateDir)
	needed := []need{{"the working directory", workDir}, {"the state directory", stateDir}}
	if g := sandbox.FindGit(ctx, workDir); g != nil {
		needed = append(needed, need{"the repository's git directory", g.Dir}, need{"the repository's git directory", g.Common})
	}
	for _, p := range write {
		exp, err := sandbox.ExpandHome(p)
		if err != nil {
			return nil, err
		}
		if sandbox.Within(state, sandbox.Resolve(exp)) {
			return nil, fmt.Errorf("sandbox_write path %s is inside the state directory %s, which agents must not write", p, stateDir)
		}
		needed = append(needed, need{"the sandbox_write path", exp})
	}
	if len(wrapped) == 0 {
		return warnings, nil
	}
	return warnings, checkDenied(w, state, needed)
}

// need is a path a sandboxed agent cannot do without.
type need struct{ what, path string }

// checkDenied refuses a denied path that covers one of needed or lies in
// the state directory, which agents read their inputs from.
func checkDenied(w *workflow.Workflow, state string, needed []need) error {
	for _, d := range w.DeniedRead() {
		exp, err := sandbox.ExpandHome(d)
		if err != nil {
			return err
		}
		r := sandbox.Resolve(exp)
		remedy := "take it out of execution.sandbox_deny_read"
		if slices.Contains(workflow.BuiltinDenyRead, d) {
			remedy = "it is on the built-in list: list it in execution.sandbox_allow_read"
		}
		for _, n := range needed {
			if sandbox.Within(r, sandbox.Resolve(n.path)) {
				return fmt.Errorf("sandboxed agents may not read %s, which covers %s %s that they need (%s)", d, n.what, n.path, remedy)
			}
		}
		if sandbox.Within(state, r) {
			return fmt.Errorf("sandboxed agents may not read %s, which is inside the state directory %s, where they read their inputs (%s)", d, state, remedy)
		}
	}
	return nil
}
