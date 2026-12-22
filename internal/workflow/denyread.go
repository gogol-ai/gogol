package workflow

import (
	"fmt"
	"slices"
	"strings"
)

// BuiltinDenyRead are the paths a sandboxed agent cannot read unless the
// workflow allows them: places whose purpose is to hold credentials. Files
// that programs also read for ordinary settings (~/.npmrc,
// ~/.docker/config.json) and what the agents themselves sign in with are
// left out.
var BuiltinDenyRead = []string{
	"~/.ssh",
	"~/.aws",
	"~/.azure",
	"~/.config/gcloud",
	"~/.config/gh",
	"~/.config/glab-cli",
	"~/.kube",
	"~/.gnupg",
	"~/.netrc",
	"~/.git-credentials",
	"~/.config/git/credentials",
}

// DeniedRead returns the paths a sandboxed agent of w may neither read nor
// write, as written: absolute or starting with "~/". The built-in list is
// this build's, also for a run an older one started.
func (w *Workflow) DeniedRead() []string {
	var out []string
	for _, p := range BuiltinDenyRead {
		if !slices.Contains(w.SandboxAllowRead, p) {
			out = append(out, p)
		}
	}
	for _, p := range w.SandboxDenyRead {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// readProblems checks sandbox_deny_read and sandbox_allow_read.
func (w *Workflow) readProblems() []string {
	var p []string
	for i, path := range w.SandboxDenyRead {
		if err := ValidSandboxPath(path); err != nil {
			p = append(p, fmt.Sprintf("execution.sandbox_deny_read[%d]: %q %v", i, path, err))
		} else if slices.Contains(w.SandboxDenyRead[:i], path) {
			p = append(p, fmt.Sprintf("execution.sandbox_deny_read[%d]: duplicate path %q", i, path))
		}
	}
	for i, path := range w.SandboxAllowRead {
		switch {
		case !slices.Contains(BuiltinDenyRead, path):
			p = append(p, fmt.Sprintf("execution.sandbox_allow_read[%d]: %q is not an entry of the built-in list; it may list %s", i, path, strings.Join(BuiltinDenyRead, ", ")))
		case slices.Contains(w.SandboxAllowRead[:i], path):
			p = append(p, fmt.Sprintf("execution.sandbox_allow_read[%d]: duplicate path %q", i, path))
		case slices.Contains(w.SandboxDenyRead, path):
			p = append(p, fmt.Sprintf("execution.sandbox_allow_read[%d]: %q is also in execution.sandbox_deny_read", i, path))
		}
	}
	return p
}
