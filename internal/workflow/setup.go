package workflow

import (
	"fmt"
	"strings"
	"time"
)

// Limits of a setup: preparing a checkout (installing dependencies) is
// longer than a notification and shorter than work.
const (
	DefaultSetupTimeout = 10 * time.Minute
	MinSetupTimeout     = time.Second
	MaxSetupTimeout     = 24 * time.Hour
)

// Kinds of checkout a setup prepares, as GOGOL_SETUP_FOR names them.
const (
	SetupForRun       = "run"
	SetupForLane      = "lane"
	SetupForCandidate = "candidate"
	SetupForVerify    = "verify"
	SetupForReplay    = "replay"
)

// Setup is the command that prepares every checkout gogol makes
// (execution.setup): it runs with sh -c in the checkout's working
// directory before anything else runs there, and must leave the files git
// sees as they are.
type Setup struct {
	Command string        `json:"command"`
	Timeout time.Duration `json:"timeout"`
	// Env is an allowlist of environment variable names, as a task's: nil
	// inherits gogol's environment, an empty list passes none.
	Env []string `json:"env"`
}

// Same reports whether s and o prepare a checkout the same way: the same
// command, timeout and environment allowlist.
func (s *Setup) Same(o *Setup) bool {
	if s == nil || o == nil {
		return s == nil && o == nil
	}
	if s.Command != o.Command || s.Timeout != o.Timeout || (s.Env == nil) != (o.Env == nil) || len(s.Env) != len(o.Env) {
		return false
	}
	for i := range s.Env {
		if s.Env[i] != o.Env[i] {
			return false
		}
	}
	return true
}

// Problems checks a parsed or stored setup setting.
func (s *Setup) Problems() []string {
	if s == nil {
		return nil
	}
	var p []string
	if strings.TrimSpace(s.Command) == "" {
		p = append(p, "execution.setup.command is required and must not be empty")
	}
	if s.Timeout < MinSetupTimeout || s.Timeout > MaxSetupTimeout {
		p = append(p, fmt.Sprintf("execution.setup.timeout must be a duration from %s to %s, got %s", MinSetupTimeout, "24h", s.Timeout))
	}
	seen := map[string]bool{}
	for _, name := range s.Env {
		switch {
		case !envNamePattern.MatchString(name):
			p = append(p, fmt.Sprintf("execution.setup.env: invalid env name %q (allowed: %s)", name, envNamePattern))
		case strings.HasPrefix(name, ReservedEnvPrefix):
			p = append(p, fmt.Sprintf("execution.setup.env: env name %q is reserved (%s* is set by gogol)", name, ReservedEnvPrefix))
		case seen[name]:
			p = append(p, fmt.Sprintf("execution.setup.env: env name %q listed more than once", name))
		}
		seen[name] = true
	}
	return p
}
